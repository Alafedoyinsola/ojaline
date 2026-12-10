package main

// The browser line: a web page that calls OjaLine through the Twilio Voice
// JavaScript SDK, so anyone can try it without a phone number. The call goes
// through a TwiML App whose voice URL is the same /twiml webhook a phone
// number uses, so it reaches the same ConversationRelay agent.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

//go:embed web/call.html web/twilio.min.js
var webFiles embed.FS

var callPage = template.Must(template.ParseFS(webFiles, "web/call.html"))

// browserLine holds what the page needs to mint a Twilio access token.
type browserLine struct {
	AccountSID string // AC...
	APIKey     string // SK...
	APISecret  string
	AppSID     string // AP..., TwiML App pointing at /twiml
}

func (b browserLine) ready() bool {
	return b.AccountSID != "" && b.APIKey != "" && b.APISecret != "" && b.AppSID != ""
}

const tokenTTL = 10 * time.Minute

// accessToken returns a Twilio access token (an HS256 JWT) that lets the
// browser place outgoing calls through the TwiML App and nothing else.
func (b browserLine) accessToken(identity string, now time.Time) string {
	enc := func(v any) string {
		j, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(j)
	}
	head := enc(map[string]string{"typ": "JWT", "alg": "HS256", "cty": "twilio-fpa;v=1"})
	body := enc(map[string]any{
		"jti": b.APIKey + "-" + randHex(8),
		"iss": b.APIKey,
		"sub": b.AccountSID,
		"iat": now.Unix(),
		"exp": now.Add(tokenTTL).Unix(),
		"grants": map[string]any{
			"identity": identity,
			"voice": map[string]any{
				"incoming": map[string]bool{"allow": false},
				"outgoing": map[string]string{"application_sid": b.AppSID},
			},
		},
	})
	mac := hmac.New(sha256.New, []byte(b.APISecret))
	mac.Write([]byte(head + "." + body))
	return head + "." + body + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// limiter caps browser calls, since each one spends Twilio credit: a few per
// visitor per hour and a ceiling per day for everyone together.
type limiter struct {
	mu       sync.Mutex
	perIP    int
	perDay   int
	ips      map[string][]time.Time
	day      string
	dayCount int
}

func newLimiter(perIP, perDay int) *limiter {
	return &limiter{perIP: perIP, perDay: perDay, ips: map[string][]time.Time{}}
}

func (l *limiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if d := now.UTC().Format("2006-01-02"); d != l.day {
		l.day, l.dayCount = d, 0
		clear(l.ips)
	}
	if l.dayCount >= l.perDay {
		return false
	}
	var recent []time.Time
	for _, t := range l.ips[ip] {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	if len(recent) >= l.perIP {
		l.ips[ip] = recent
		return false
	}
	l.ips[ip] = append(recent, now)
	l.dayCount++
	return true
}

func clientIP(r *http.Request) string {
	if ip := r.Header.Get("Fly-Client-IP"); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// extraRoutes lets optional files add handlers (see demoaudio.go).
var extraRoutes []func(*http.ServeMux)

func addWebRoutes(mux *http.ServeMux, cfg config, ledger Ledger) {
	for _, add := range extraRoutes {
		add(mux)
	}
	lim := newLimiter(6, 150)

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/call", http.StatusFound)
	})
	mux.HandleFunc("GET /call", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self' https: wss:; media-src 'self' https: blob:; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'")
		callPage.Execute(w, map[string]any{
			"Ready":   cfg.Browser.ready(),
			"DemoPIN": cfg.DemoPIN,
		})
	})
	mux.HandleFunc("GET /twilio.min.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFileFS(w, r, webFiles, "web/twilio.min.js")
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if !cfg.Browser.ready() {
			http.Error(w, "browser calling is not set up", http.StatusServiceUnavailable)
			return
		}
		// Only our own page asks for tokens.
		if o := r.Header.Get("Origin"); o != "" && o != baseURL(cfg, r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !lim.allow(clientIP(r), time.Now()) {
			http.Error(w, "Too many calls from here for now. Please try again later.", http.StatusTooManyRequests)
			return
		}
		id := "web-" + randHex(6)
		slog.Info("browser token", "identity", id)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]string{"token": cfg.Browser.accessToken(id, time.Now()), "identity": id})
	})
	// The demo shop's book, so viewers can watch an entry land on chain.
	mux.HandleFunc("GET /book", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if cfg.DemoShop == "" {
			json.NewEncoder(w).Encode(map[string]any{})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		out := map[string]any{"shop": cfg.DemoShop}
		if name, cur, err := ledger.ShopInfo(ctx, cfg.DemoShop); err == nil {
			out["name"], out["currency"] = name, cur
		}
		if cs, err := ledger.Customers(ctx, cfg.DemoShop); err == nil {
			type c struct {
				Name    string `json:"name"`
				Owed    int64  `json:"owed"`
				Pending int    `json:"pending"`
			}
			list := []c{}
			for _, x := range cs {
				list = append(list, c{x.Name, x.Owed, x.Pending})
			}
			out["customers"] = list
		}
		if es, err := ledger.Recent(ctx, cfg.DemoShop, 6); err == nil {
			type e struct {
				ID       uint64 `json:"id"`
				Customer string `json:"customer"`
				Kind     string `json:"kind"`
				Amount   int64  `json:"amount"`
				Status   string `json:"status"`
			}
			list := []e{}
			for _, x := range es {
				list = append(list, e{x.ID, x.Customer, x.Kind, x.Amount, x.Status})
			}
			out["recent"] = list
		}
		if strings.HasPrefix(cfg.LedgerPkg, "gno.land/") {
			out["explorer"] = cfg.GnoWeb + "/" + strings.TrimPrefix(cfg.LedgerPkg, "gno.land/") + ":shop/" + cfg.DemoShop
		}
		json.NewEncoder(w).Encode(out)
	})
}

// OjaLine is a phone line market traders call to keep their credit book in
// Ledgerline on Gno.land. Twilio ConversationRelay handles speech; Claude
// handles the conversation; the server signs ledger writes as the shop's
// authorized clerk.
package main

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"google.golang.org/genai"
)

type config struct {
	Port        string
	PublicURL   string // e.g. https://ojaline.fly.dev
	Provider    string // claude or gemini
	Model       string // Claude model
	GeminiModel string
	TwilioToken string // Twilio auth token, for X-Twilio-Signature
	RelaySecret string // signs the per-call relay token
	Language    string
	TTSProvider string
	Voice       string

	LedgerMode string // gno or mem
	GnoRPC     string
	GnoChainID string
	LedgerPkg  string
	Mnemonic   string

	Traders  []trader
	DemoShop string
	DemoPIN  string

	Browser browserLine // call-from-the-web page
}

type trader struct {
	Phone string `json:"phone"`
	Shop  string `json:"shop"`
	PIN   string `json:"pin"`
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func loadConfig() (config, error) {
	c := config{
		Port:        env("PORT", "8080"),
		PublicURL:   strings.TrimRight(os.Getenv("PUBLIC_URL"), "/"),
		Provider:    env("AI_PROVIDER", defaultProvider()),
		Model:       env("CLAUDE_MODEL", "claude-opus-5-5"),
		GeminiModel: os.Getenv("GEMINI_MODEL"), // empty: pick automatically
		TwilioToken: os.Getenv("TWILIO_AUTH_TOKEN"),
		RelaySecret: os.Getenv("RELAY_SECRET"),
		Language:    env("VOICE_LANGUAGE", "en-GB"),
		TTSProvider: env("TTS_PROVIDER", "ElevenLabs"),
		Voice:       os.Getenv("TTS_VOICE"),
		LedgerMode:  env("LEDGER", "gno"),
		GnoRPC:      env("GNO_RPC", "https://rpc.latest.testnets.gno.land:443"),
		GnoChainID:  env("GNO_CHAIN_ID", "onyx-1"),
		LedgerPkg:   env("LEDGER_PKG", "gno.land/r/g1purdlspz8uz6k9pmrqxwpdjgmxalfcuqfye6f9/ledgerline"),
		Mnemonic:    os.Getenv("CLERK_MNEMONIC"),
		DemoShop:    os.Getenv("DEMO_SHOP"),
		DemoPIN:     os.Getenv("DEMO_PIN"),
		Browser: browserLine{
			AccountSID: os.Getenv("TWILIO_ACCOUNT_SID"),
			APIKey:     os.Getenv("TWILIO_API_KEY"),
			APISecret:  os.Getenv("TWILIO_API_SECRET"),
			AppSID:     os.Getenv("TWILIO_TWIML_APP_SID"),
		},
	}
	if s := os.Getenv("TRADERS"); s != "" {
		if err := json.Unmarshal([]byte(s), &c.Traders); err != nil {
			return c, fmt.Errorf("TRADERS: %w", err)
		}
	}
	if c.RelaySecret == "" {
		c.RelaySecret = c.TwilioToken
	}
	return c, nil
}

func main() {
	listModels := flag.Bool("models", false, "list the Gemini models this key can use, best first, then exit")
	console := flag.Bool("console", false, "talk to the agent in this terminal instead of serving calls (uses the in-memory demo book)")
	flag.Parse()

	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	if *smokeKey != "" || *smokeRead {
		if err := runSmoke(cfg); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *simCall != "" {
		script, err := loadCallScript(*simCall)
		if err != nil {
			log.Fatal(err)
		}
		if err := runSimCall(cfg, script); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *listModels {
		client, err := genai.NewClient(context.Background(), &genai.ClientConfig{Backend: genai.BackendGeminiAPI})
		if err != nil {
			log.Fatal(err)
		}
		ms, err := geminiModels(context.Background(), client)
		if err != nil {
			log.Fatal(err)
		}
		for _, m := range ms {
			fmt.Println(m)
		}
		return
	}
	if *console {
		if err := runConsole(cfg); err != nil {
			log.Fatal(err)
		}
		return
	}

	var ledger Ledger
	switch cfg.LedgerMode {
	case "mem":
		m := demoLedger()
		ledger = m
		if cfg.DemoShop == "" {
			cfg.DemoShop = demoShopAddr
		}
	default:
		if cfg.Mnemonic == "" {
			log.Fatal("CLERK_MNEMONIC is required with LEDGER=gno")
		}
		g, err := newGnoLedger(cfg.GnoRPC, cfg.GnoChainID, cfg.LedgerPkg, cfg.Mnemonic)
		if err != nil {
			log.Fatal(err)
		}
		slog.Info("clerk address (authorize it from each shop)", "addr", g.clerk)
		ledger = g
	}
	if cfg.PublicURL == "" {
		log.Fatal("PUBLIC_URL is required")
	}
	if cfg.TwilioToken == "" {
		slog.Warn("TWILIO_AUTH_TOKEN not set: webhook signatures are NOT checked")
	}

	newTalker, err := talkerFactory(cfg, ledger)
	if err != nil {
		log.Fatal(err)
	}
	srv := newServer(cfg, ledger, newTalker)
	slog.Info("listening", "port", cfg.Port, "ai", cfg.Provider)
	log.Fatal(http.ListenAndServe(":"+cfg.Port, srv))
}

func newServer(cfg config, ledger Ledger, newTalker func(Shop) Talker) http.Handler {
	login := &pinLogin{cfg: cfg, ledger: ledger}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("POST /twiml", func(w http.ResponseWriter, r *http.Request) { twimlHandler(cfg, ledger, login, w, r) })
	mux.Handle("GET /relay", &relay{
		login:     login,
		newTalker: newTalker,
		verify:    func(sid, tok string) bool { return validRelayToken(cfg.RelaySecret, sid, tok) },
		maxCall:   10 * time.Minute,
	})
	addWebRoutes(mux, cfg, ledger)
	return mux
}

// ---------------------------------------------------------------------------
// Login

type pinLogin struct {
	cfg    config
	ledger Ledger
}

func (p *pinLogin) trader(from string) (trader, bool) {
	for _, t := range p.cfg.Traders {
		if t.Phone == from {
			return t, true
		}
	}
	return trader{}, false
}

func (p *pinLogin) Known(from string) bool { _, ok := p.trader(from); return ok }

func (p *pinLogin) Unlock(ctx context.Context, from, pin string) (Shop, bool) {
	addr := ""
	demo := false
	if t, ok := p.trader(from); ok && eq(t.PIN, pin) {
		addr = t.Shop
	} else if p.cfg.DemoPIN != "" && p.cfg.DemoShop != "" && eq(p.cfg.DemoPIN, pin) {
		addr, demo = p.cfg.DemoShop, true
	} else {
		return Shop{}, false
	}
	name, cur, err := p.ledger.ShopInfo(ctx, addr)
	if err != nil {
		slog.Error("shop info", "shop", addr, "err", err)
		return Shop{}, false
	}
	return Shop{Addr: addr, Name: name, Currency: cur, Demo: demo}, true
}

func eq(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// ---------------------------------------------------------------------------
// TwiML

type twimlResponse struct {
	XMLName xml.Name `xml:"Response"`
	Connect struct {
		Relay conversationRelay `xml:"ConversationRelay"`
	} `xml:"Connect"`
}

type conversationRelay struct {
	URL           string      `xml:"url,attr"`
	Language      string      `xml:"language,attr,omitempty"`
	TTSProvider   string      `xml:"ttsProvider,attr,omitempty"`
	Voice         string      `xml:"voice,attr,omitempty"`
	Interruptible string      `xml:"interruptible,attr"`
	DTMFDetection bool        `xml:"dtmfDetection,attr"`
	Hints         string      `xml:"hints,attr,omitempty"`
	Parameters    []parameter `xml:"Parameter"`
}

type parameter struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

func twimlHandler(cfg config, ledger Ledger, login *pinLogin, w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if cfg.TwilioToken != "" {
		u := cfg.PublicURL + r.URL.RequestURI()
		if !validTwilioSignature(cfg.TwilioToken, u, r.PostForm, r.Header.Get("X-Twilio-Signature")) {
			http.Error(w, "bad signature", http.StatusForbidden)
			return
		}
	}
	callSid := r.PostForm.Get("CallSid")

	// Speech hints: the caller's customer names, plus money words.
	hints := []string{"naira", "5k", "credit", "paid", "owes", "don pay", "collect", "abeg", "wetin", "OjaLine"}
	shop := cfg.DemoShop
	if t, ok := login.trader(r.PostForm.Get("From")); ok {
		shop = t.Shop
	}
	if shop != "" {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		if cs, err := ledger.Customers(ctx, shop); err == nil {
			for _, c := range cs {
				hints = append(hints, c.Name)
			}
		}
		cancel()
	}

	var resp twimlResponse
	wsURL := "wss://" + strings.TrimPrefix(strings.TrimPrefix(cfg.PublicURL, "https://"), "http://") + "/relay"
	resp.Connect.Relay = conversationRelay{
		URL:           wsURL,
		Language:      cfg.Language,
		TTSProvider:   cfg.TTSProvider,
		Voice:         cfg.Voice,
		Interruptible: "any",
		DTMFDetection: true,
		Hints:         strings.Join(hints, ","),
		Parameters:    []parameter{{Name: "token", Value: relayToken(cfg.RelaySecret, callSid)}},
	}
	w.Header().Set("Content-Type", "text/xml")
	fmt.Fprint(w, xml.Header)
	xml.NewEncoder(w).Encode(resp)
}

// validTwilioSignature checks X-Twilio-Signature: base64 HMAC-SHA1 over the
// full URL followed by each POST parameter name and value, sorted by name.
func validTwilioSignature(token, fullURL string, form url.Values, sig string) bool {
	return eq(twilioSignature(token, fullURL, form), sig)
}

func twilioSignature(token, fullURL string, form url.Values) string {
	keys := make([]string, 0, len(form))
	for k := range form {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(fullURL)
	for _, k := range keys {
		for _, v := range form[k] {
			b.WriteString(k)
			b.WriteString(v)
		}
	}
	mac := hmac.New(sha1.New, []byte(token))
	mac.Write([]byte(b.String()))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// relayToken binds the websocket to a call we answered, so nobody else can
// open /relay and reach the agent.
func relayToken(secret, callSid string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(callSid))
	return hex.EncodeToString(mac.Sum(nil))
}

func validRelayToken(secret, callSid, tok string) bool {
	if secret == "" {
		return true // local development only; main warns about this
	}
	return callSid != "" && eq(relayToken(secret, callSid), tok)
}

// ---------------------------------------------------------------------------
// Console mode and demo data

const demoShopAddr = "g1demoshop"

func demoLedger() *memLedger {
	m := newMemLedger()
	m.addShop(demoShopAddr, "Ada Provisions, Oyingbo Market", "NGN")
	ctx := context.Background()
	m.AddCustomer(ctx, demoShopAddr, "mama-ngozi", "Mama Ngozi")
	m.AddCustomer(ctx, demoShopAddr, "baba-tunde", "Baba Tunde")
	m.RecordCredit(ctx, demoShopAddr, "mama-ngozi", 25000, "rice")
	m.RecordCredit(ctx, demoShopAddr, "baba-tunde", 8000, "palm oil")
	return m
}

// defaultProvider picks Gemini when only a Gemini key is configured.
func defaultProvider() string {
	if os.Getenv("ANTHROPIC_API_KEY") == "" && (os.Getenv("GEMINI_API_KEY") != "" || os.Getenv("GOOGLE_API_KEY") != "") {
		return "gemini"
	}
	return "claude"
}

// talkerFactory returns the per-call agent constructor for the chosen model.
func talkerFactory(cfg config, ledger Ledger) (func(Shop) Talker, error) {
	switch cfg.Provider {
	case "claude":
		client := anthropic.NewClient()
		return func(shop Shop) Talker { return newAgent(client, cfg.Model, ledger, shop) }, nil
	case "gemini":
		if os.Getenv("GEMINI_API_KEY") == "" && os.Getenv("GOOGLE_API_KEY") == "" {
			return nil, fmt.Errorf("AI_PROVIDER=gemini needs GEMINI_API_KEY (free key: https://aistudio.google.com/apikey)")
		}
		client, err := genai.NewClient(context.Background(), &genai.ClientConfig{Backend: genai.BackendGeminiAPI})
		if err != nil {
			return nil, fmt.Errorf("gemini: %w", err)
		}
		models, err := geminiModels(context.Background(), client)
		if err != nil {
			return nil, fmt.Errorf("gemini: listing models: %w", err)
		}
		if cfg.GeminiModel != "" {
			models = append([]string{cfg.GeminiModel}, slices.DeleteFunc(models, func(m string) bool { return m == cfg.GeminiModel })...)
		}
		if len(models) == 0 {
			return nil, fmt.Errorf("gemini: this key has no chat models; set GEMINI_MODEL")
		}
		if len(models) > 4 {
			models = models[:4]
		}
		slog.Info("gemini models", "order", strings.Join(models, ", "))
		return func(shop Shop) Talker { return newGeminiAgent(client, models, ledger, shop) }, nil
	}
	return nil, fmt.Errorf("AI_PROVIDER must be claude or gemini, not %q", cfg.Provider)
}

func runConsole(cfg config) error {
	ledger := demoLedger()
	name, cur, _ := ledger.ShopInfo(context.Background(), demoShopAddr)
	newTalker, err := talkerFactory(cfg, ledger)
	if err != nil {
		return err
	}
	agent := newTalker(Shop{Addr: demoShopAddr, Name: name, Currency: cur, Demo: true})
	fmt.Printf("OjaLine console (%s). Type what a trader would say; Ctrl+C to quit.\n", cfg.Provider)
	in := bufio.NewScanner(os.Stdin)
	for fmt.Print("\nyou> "); in.Scan(); fmt.Print("\nyou> ") {
		text := strings.TrimSpace(in.Text())
		if text == "" {
			continue
		}
		fmt.Print("oja> ")
		start := time.Now()
		first := time.Duration(0)
		end, err := agent.Turn(context.Background(), text, func(tok string) {
			if first == 0 {
				first = time.Since(start)
			}
			fmt.Print(tok)
		})
		fmt.Printf("\n     [first token %v, total %v]\n", first.Round(time.Millisecond), time.Since(start).Round(time.Millisecond))
		if err != nil {
			fmt.Println("error:", err)
		}
		if end {
			return nil
		}
	}
	return in.Err()
}

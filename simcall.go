package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/coder/websocket"
)

var simCall = flag.String("simcall", "", "simulate a whole phone call through the real server: a script file of caller lines, or - for the built-in script")

// The built-in call. Lines starting with "#" are DTMF keys; "!" sends the
// line, then interrupts it mid-reply as a caller talking over the agent.
const defaultCallScript = `#1234
Wetin Mama Ngozi owe me?
Mama Gozi don pay 5k
yes
!Baba Tunde collect two bags of rice on credit, fifteen thousand
Baba Tundey carry two bags of rice on credit, fifteen thousand naira
yes
Ngozi paid two thousand
Add a new customer, Iya Bose
yes
That's all for today, bye`

// runSimCall plays a call against the real HTTP server (TwiML, signature,
// relay websocket, PIN, agent turns and barge-in), with an in-memory book
// and Twilio replaced by this function.
func runSimCall(cfg config, script string) error {
	ledger := demoLedger()
	ctx := context.Background()
	cfg.DemoShop, cfg.DemoPIN = demoShopAddr, "1234"
	cfg.TwilioToken, cfg.RelaySecret = "sim-twilio-token", "sim-relay-secret"
	newTalker, err := talkerFactory(cfg, ledger)
	if err != nil {
		return err
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		newServer(cfg, ledger, newTalker).ServeHTTP(w, r)
	}))
	defer srv.Close()
	cfg.PublicURL = srv.URL

	// 1. Twilio fetches TwiML for the incoming call, signed.
	form := url.Values{"CallSid": {"CAsim0001"}, "From": {"+2348000000001"}, "To": {"+15550001111"}}
	req, _ := http.NewRequest("POST", srv.URL+"/twiml", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Twilio-Signature", twilioSignature(cfg.TwilioToken, srv.URL+"/twiml", form))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("twiml: %s %s", resp.Status, body)
	}
	tok := regexp.MustCompile(`name="token" value="([0-9a-f]+)"`).FindSubmatch(body)
	if tok == nil {
		return fmt.Errorf("no relay token in TwiML: %s", body)
	}
	fmt.Println("TwiML ok: ConversationRelay with signed relay token")

	// 2. Twilio opens the relay websocket and sends setup.
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/relay", nil)
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	send := func(v map[string]any) {
		b, _ := json.Marshal(v)
		conn.Write(ctx, websocket.MessageText, b)
	}
	// hear reads one spoken reply (until last:true), or reports the hang-up.
	hear := func(timeout time.Duration) (string, bool, time.Duration) {
		start := time.Now()
		first := time.Duration(0)
		rctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		var text strings.Builder
		for {
			_, b, err := conn.Read(rctx)
			if err != nil {
				return text.String() + " [no reply: " + err.Error() + "]", false, first
			}
			var m struct {
				Type  string `json:"type"`
				Token string `json:"token"`
				Last  bool   `json:"last"`
			}
			json.Unmarshal(b, &m)
			if m.Type == "end" {
				return text.String(), true, first
			}
			if first == 0 && m.Token != "" {
				first = time.Since(start)
			}
			text.WriteString(m.Token)
			if m.Last {
				return text.String(), false, first
			}
		}
	}

	send(map[string]any{"type": "setup", "callSid": "CAsim0001", "from": "+2348000000001",
		"customParameters": map[string]string{"token": string(tok[1])}})
	s, _, _ := hear(10 * time.Second)
	fmt.Printf("OjaLine: %s\n", s)

	hungUp := false
	sc := bufio.NewScanner(strings.NewReader(script))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "#"):
			fmt.Printf("\n[keys %s]\n", line[1:])
			for _, d := range line[1:] {
				send(map[string]any{"type": "dtmf", "digit": string(d)})
			}
		case strings.HasPrefix(line, "!"):
			fmt.Printf("\nCaller: %s\n", line[1:])
			send(map[string]any{"type": "prompt", "voicePrompt": line[1:], "last": true})
			time.Sleep(300 * time.Millisecond)
			send(map[string]any{"type": "interrupt", "utteranceUntilInterrupt": ""})
			fmt.Println("[caller talks over the reply]")
			continue
		default:
			fmt.Printf("\nCaller: %s\n", line)
			send(map[string]any{"type": "prompt", "voicePrompt": line, "last": true})
		}
		s, ended, first := hear(60 * time.Second)
		fmt.Printf("OjaLine: %s\n         [first words after %v]\n", s, first.Round(10*time.Millisecond))
		if ended {
			hungUp = true
			break
		}
	}
	// The hang-up follows the last words, so give it a moment to arrive.
	if !hungUp {
		s, ended, _ := hear(3 * time.Second)
		hungUp = ended
		if !ended && strings.TrimSpace(s) != "" && !strings.Contains(s, "[no reply") {
			fmt.Printf("OjaLine: %s\n", s)
		}
	}
	if hungUp {
		fmt.Println("[OjaLine hung up]")
	} else {
		fmt.Println("[line still open]")
	}

	fmt.Println("\nBook after the call:")
	cs, _ := ledger.Customers(ctx, demoShopAddr)
	for _, c := range cs {
		fmt.Printf("  %-12s owes %s\n", c.Handle, spokenMoney("NGN", c.Owed))
	}
	es, _ := ledger.Recent(ctx, demoShopAddr, 10)
	for _, e := range es {
		fmt.Printf("  #%d %s %s %s %q\n", e.ID, e.Kind, e.Customer, spokenMoney("NGN", e.Amount), e.Note)
	}
	return nil
}

func loadCallScript(arg string) (string, error) {
	if arg == "-" {
		return defaultCallScript, nil
	}
	b, err := os.ReadFile(arg)
	return string(b), err
}

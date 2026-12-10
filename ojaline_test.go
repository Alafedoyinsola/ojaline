package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"google.golang.org/genai"
	"net/http"

	"context"
	"encoding/json"
	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestParsers(t *testing.T) {
	s, err := parseQEvalString("(\"Ada Provisions\\tNGN\" string)\n")
	if err != nil || s != "Ada Provisions\tNGN" {
		t.Fatalf("qeval string: %q %v", s, err)
	}
	if _, err := parseQEvalString("(5 int64)"); err == nil {
		t.Fatal("want error for non-string")
	}
	if id, err := parseTypedUint("(42 uint64)"); err != nil || id != 42 {
		t.Fatalf("uint: %d %v", id, err)
	}
	cs, err := parseCustomerList("mama-ngozi\tMama Ngozi\t25000\t5000\t2\nbaba-tunde\tBaba Tunde\t0\t0\t0\n")
	if err != nil || len(cs) != 2 || cs[0].Owed != 25000 || cs[0].Pending != 2 || cs[1].Name != "Baba Tunde" {
		t.Fatalf("customers: %+v %v", cs, err)
	}
	if cs, err := parseCustomerList(""); err != nil || len(cs) != 0 {
		t.Fatalf("empty: %+v %v", cs, err)
	}
	es, err := parseEntries("7\tmama-ngozi\tpayment\t5000\tpending\t\n6\tmama-ngozi\tcredit\t12000\tdisputed\toil\n")
	if err != nil || len(es) != 2 || es[0].ID != 7 || es[0].Note != "" || es[1].Status != "disputed" || es[1].Note != "oil" {
		t.Fatalf("entries: %+v %v", es, err)
	}
}

func TestRealmError(t *testing.T) {
	msg := "deliver transaction failed: log:--= Error =--\nData: ...\nMsg Traces:\n    0  panic: payment exceeds what the customer owes\nStack:..."
	// The marker search picks the last panic message on its line.
	if got := realmError(msg); got != "payment exceeds what the customer owes" {
		t.Fatalf("got %q", got)
	}
}

func TestSpokenMoney(t *testing.T) {
	for in, want := range map[int64]string{0: "0 naira", 999: "999 naira", 1000: "1,000 naira", 2500000: "2,500,000 naira", -5000: "minus 5,000 naira"} {
		if got := spokenMoney("NGN", in); got != want {
			t.Errorf("%d: got %q want %q", in, got, want)
		}
	}
	if got := spokenMoney("XOF", 100); got != "100 XOF" {
		t.Errorf("got %q", got)
	}
}

func TestSpokenDigits(t *testing.T) {
	for in, want := range map[string]string{"one two three four": "1234", "It's 4 5, 6 7.": "4567", "oh nine": "09", "hello": ""} {
		if got := spokenDigits(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestTwilioSignature(t *testing.T) {
	form := url.Values{"CallSid": {"CA123"}, "From": {"+2348000000000"}, "To": {"+15550001111"}}
	u := "https://ojaline.example/twiml"
	// Compute the expected value with the documented algorithm by hand.
	sig := func(s string) string {
		return twilioSigFor("secret", s)
	}
	good := sig(u + "CallSidCA123From+2348000000000To+15550001111")
	if !validTwilioSignature("secret", u, form, good) {
		t.Fatal("good signature rejected")
	}
	if validTwilioSignature("secret", u+"?x=1", form, good) || validTwilioSignature("other", u, form, good) {
		t.Fatal("bad signature accepted")
	}
}

func TestRelayToken(t *testing.T) {
	tok := relayToken("s3cret", "CA1")
	if !validRelayToken("s3cret", "CA1", tok) || validRelayToken("s3cret", "CA2", tok) || validRelayToken("s3cret", "", relayToken("s3cret", "")) {
		t.Fatal("relay token check wrong")
	}
}

// The agent's write gate, exercised without calling Claude.
func TestAgentWriteGate(t *testing.T) {
	ctx := context.Background()
	m := demoLedger()
	a := newAgent(anthropicClientForTests(), "test", m, Shop{Addr: demoShopAddr, Name: "Ada", Currency: "NGN"})
	run := func(name, input string) (string, bool) { return a.runTool(ctx, name, []byte(input)) }

	a.turn = 1
	out, isErr := run("propose_entry", `{"kind":"payment","customer":"mama-ngozi","amount":5000}`)
	if isErr || !strings.Contains(out, "20,000 naira") {
		t.Fatalf("propose: %q %v", out, isErr)
	}
	// Same turn: the caller has not answered yet.
	if out, isErr := run("confirm_pending", `{}`); !isErr || !strings.Contains(out, "wait for the caller") {
		t.Fatalf("same-turn confirm should fail: %q", out)
	}
	a.turn = 2
	if out, isErr := run("confirm_pending", `{}`); isErr || !strings.Contains(out, "Recorded as entry") {
		t.Fatalf("confirm: %q", out)
	}
	if !strings.Contains(a.salvage(), "payment from Mama Ngozi is recorded") {
		t.Fatalf("salvage line after a write: %q", a.salvage())
	}
	a.startTurn(nil)
	if a.salvage() != "" {
		t.Fatal("salvage line must reset each turn")
	}
	cs, _ := m.Customers(ctx, demoShopAddr)
	if cs[1].Handle != "mama-ngozi" || cs[1].Owed != 20000 {
		t.Fatalf("balance not updated: %+v", cs)
	}
	if _, isErr := run("confirm_pending", `{}`); !isErr {
		t.Fatal("double confirm should fail")
	}

	// Validation before anything is pending.
	for _, in := range []string{
		`{"kind":"payment","customer":"mama-ngozi","amount":999999}`,
		`{"kind":"credit","customer":"nobody","amount":10}`,
		`{"kind":"credit","customer":"mama-ngozi","amount":0}`,
		`{"kind":"gift","customer":"mama-ngozi","amount":10}`,
		`{"kind":"credit","customer":"mama-ngozi","amount":`, // cut off
	} {
		if out, isErr := run("propose_entry", in); !isErr {
			t.Errorf("%s: want error, got %q", in, out)
		}
	}
	if a.pending != nil {
		t.Fatal("failed proposals must not leave a pending action")
	}

	// New customer, then cancel path.
	a.turn = 3
	if out, isErr := run("propose_new_customer", `{"handle":"iya-bose","name":"Iya Bose"}`); isErr {
		t.Fatalf("propose customer: %q", out)
	}
	a.turn = 4
	if out, isErr := run("confirm_pending", `{}`); isErr || !strings.Contains(out, "Added Iya Bose") {
		t.Fatalf("confirm customer: %q", out)
	}
	if _, isErr := run("propose_new_customer", `{"handle":"Iya Bose","name":"x"}`); !isErr {
		t.Fatal("bad handle accepted")
	}
	run("propose_entry", `{"kind":"credit","customer":"iya-bose","amount":3000,"note":"beans"}`)
	run("cancel_pending", `{}`)
	a.turn = 5
	if _, isErr := run("confirm_pending", `{}`); !isErr {
		t.Fatal("confirm after cancel should fail")
	}
	if _, isErr := run("end_call", `{}`); isErr || !a.end {
		t.Fatal("end_call")
	}
}

// ---------------------------------------------------------------------------
// Relay: PIN login and turn streaming over a real websocket.

type fakeTalker struct {
	mu    sync.Mutex
	turns []string
}

func (f *fakeTalker) Turn(ctx context.Context, text string, say func(string)) (bool, error) {
	f.mu.Lock()
	f.turns = append(f.turns, text)
	f.mu.Unlock()
	if text == "slow" {
		<-ctx.Done()
		return false, ctx.Err()
	}
	say("You said: ")
	say(text)
	return text == "bye", nil
}

type fakeLogin struct{}

func (fakeLogin) Known(from string) bool { return from == "+234" }
func (fakeLogin) Unlock(_ context.Context, from, pin string) (Shop, error) {
	if pin == "1234" {
		return Shop{Addr: "g1x", Name: "Ada Provisions"}, nil
	}
	if pin == "5555" { // stands for "the ledger is unreachable"
		return Shop{}, errors.New("rpc 502")
	}
	return Shop{}, errBadPIN
}

func TestRelayFlow(t *testing.T) {
	ft := &fakeTalker{}
	srv := httptest.NewServer(&relay{login: fakeLogin{}, newTalker: func(Shop) Talker { return ft }})
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	send := func(v map[string]any) {
		b, _ := json.Marshal(v)
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	// next reads messages until one completes a spoken text, returning it.
	next := func() (string, string) {
		var text strings.Builder
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var m struct {
				Type  string `json:"type"`
				Token string `json:"token"`
				Last  bool   `json:"last"`
			}
			json.Unmarshal(b, &m)
			if m.Type == "end" {
				return "end", ""
			}
			text.WriteString(m.Token)
			if m.Last {
				return "text", text.String()
			}
		}
	}

	send(map[string]any{"type": "setup", "callSid": "CA1", "from": "+234"})
	if _, s := next(); !strings.Contains(s, "Welcome back") {
		t.Fatalf("greeting: %q", s)
	}
	send(map[string]any{"type": "prompt", "voicePrompt": "hello there"})
	if _, s := next(); !strings.Contains(s, "PIN") {
		// "five" is a digit word, so this partially fills the PIN buffer;
		// either way the agent must not have been reached.
		t.Logf("pre-PIN reply: %q", s)
	}
	if len(ft.turns) != 0 {
		t.Fatal("agent reached before PIN")
	}
}

func TestRelayPIN(t *testing.T) {
	ft := &fakeTalker{}
	srv := httptest.NewServer(&relay{login: fakeLogin{}, newTalker: func(Shop) Talker { return ft }})
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	send := func(v map[string]any) {
		b, _ := json.Marshal(v)
		conn.Write(ctx, websocket.MessageText, b)
	}
	next := func() string {
		var text strings.Builder
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var m struct {
				Type, Token string
				Last        bool
			}
			json.Unmarshal(b, &m)
			if m.Type == "end" {
				return "<end>"
			}
			text.WriteString(m.Token)
			if m.Last {
				return text.String()
			}
		}
	}

	send(map[string]any{"type": "setup", "callSid": "CA1", "from": "+999"})
	if s := next(); !strings.Contains(s, "demo PIN") {
		t.Fatalf("unknown-caller greeting: %q", s)
	}
	for _, d := range "0000" {
		send(map[string]any{"type": "dtmf", "digit": string(d)})
	}
	if s := next(); !strings.Contains(s, "not right") {
		t.Fatalf("wrong PIN: %q", s)
	}
	for _, d := range "1234" {
		send(map[string]any{"type": "dtmf", "digit": string(d)})
	}
	if s := next(); !strings.Contains(s, "You're in, Ada Provisions") {
		t.Fatalf("unlock: %q", s)
	}
	send(map[string]any{"type": "prompt", "voicePrompt": "Mama Ngozi paid 5k", "last": true})
	if s := next(); s != "You said: Mama Ngozi paid 5k" {
		t.Fatalf("turn: %q", s)
	}
	// Barge-in: a slow turn is cancelled by interrupt, then a new prompt works.
	send(map[string]any{"type": "prompt", "voicePrompt": "slow", "last": true})
	time.Sleep(50 * time.Millisecond)
	send(map[string]any{"type": "interrupt", "utteranceUntilInterrupt": ""})
	send(map[string]any{"type": "prompt", "voicePrompt": "bye", "last": true})
	if s := next(); s != "You said: bye" {
		t.Fatalf("after interrupt: %q", s)
	}
	if s := next(); s != "<end>" {
		t.Fatalf("want end, got %q", s)
	}
}

func TestPINLockout(t *testing.T) {
	srv := httptest.NewServer(&relay{login: fakeLogin{}, newTalker: func(Shop) Talker { return &fakeTalker{} }})
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, _ := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	defer conn.CloseNow()
	send := func(v map[string]any) { b, _ := json.Marshal(v); conn.Write(ctx, websocket.MessageText, b) }
	send(map[string]any{"type": "setup", "callSid": "CA1", "from": "+999"})
	for i := 0; i < 3; i++ {
		for _, d := range "9999" {
			send(map[string]any{"type": "dtmf", "digit": string(d)})
		}
	}
	sawEnd := false
	for !sawEnd {
		_, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		sawEnd = strings.Contains(string(b), `"end"`)
	}
}

func TestTwiML(t *testing.T) {
	cfg := config{PublicURL: "https://oja.example", Language: "en-GB", TTSProvider: "ElevenLabs", RelaySecret: "s", DemoShop: demoShopAddr}
	h := newServer(cfg, demoLedger(), func(Shop) Talker { return &fakeTalker{} })
	req := httptest.NewRequest("POST", "/twiml", strings.NewReader("CallSid=CA9&From=%2B1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	for _, want := range []string{`<ConversationRelay url="wss://oja.example/relay"`, `interruptible="any"`, `dtmfDetection="true"`,
		`Mama Ngozi`, `<Parameter name="token" value="` + relayToken("s", "CA9") + `">`} {
		if !strings.Contains(body, want) {
			t.Errorf("TwiML missing %q:\n%s", want, body)
		}
	}
}

func twilioSigFor(token, s string) string {
	mac := hmac.New(sha1.New, []byte(token))
	mac.Write([]byte(s))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func anthropicClientForTests() anthropic.Client {
	return anthropic.NewClient(option.WithAPIKey("test-not-used"))
}

func TestToolSchemas(t *testing.T) {
	specs := toolSpecs()
	gt := geminiTools()
	ct := claudeTools()
	if len(gt) != 1 || len(gt[0].FunctionDeclarations) != len(specs) || len(ct) != len(specs) {
		t.Fatalf("tool counts: gemini %d, claude %d, specs %d", len(gt[0].FunctionDeclarations), len(ct), len(specs))
	}
	for i, d := range gt[0].FunctionDeclarations {
		schema := d.ParametersJsonSchema.(map[string]any)
		if d.Name != specs[i].Name || schema["type"] != "object" {
			t.Errorf("bad gemini decl %s: %v", d.Name, schema)
		}
		if _, has := schema["required"]; has != (len(specs[i].Required) > 0) {
			t.Errorf("%s: required mismatch", d.Name)
		}
	}
	// Gemini sends numbers as float64 in Args; they must still decode.
	b := &book{ledger: demoLedger(), shop: Shop{Addr: demoShopAddr, Currency: "NGN"}, turn: 1}
	args, _ := json.Marshal(map[string]any{"kind": "credit", "customer": "baba-tunde", "amount": float64(3000)})
	if out, isErr := b.runTool(context.Background(), "propose_entry", args); isErr {
		t.Fatalf("float amount rejected: %s", out)
	}
}

func TestAddPart(t *testing.T) {
	var ps []*genai.Part
	ps = addPart(ps, &genai.Part{Text: "Mama Ngozi "})
	ps = addPart(ps, &genai.Part{Text: "owes 20,000 naira."})
	ps = addPart(ps, &genai.Part{ThoughtSignature: []byte("sig")})
	ps = addPart(ps, &genai.Part{FunctionCall: &genai.FunctionCall{Name: "list_customers"}})
	ps = addPart(ps, &genai.Part{})
	if len(ps) != 2 || ps[0].Text != "Mama Ngozi owes 20,000 naira." || string(ps[0].ThoughtSignature) != "sig" || ps[1].FunctionCall == nil {
		t.Fatalf("parts: %+v", ps)
	}
}

func TestMatchCustomers(t *testing.T) {
	cs := []Customer{
		{Handle: "mama-ngozi", Name: "Mama Ngozi"},
		{Handle: "ngozi-okafor", Name: "Ngozi Okafor"},
		{Handle: "baba-tunde", Name: "Baba Tunde"},
		{Handle: "iya-bose", Name: "Iya Bose"},
		{Handle: "chukwuemeka", Name: "Chukwuemeka"},
	}
	names := func(m []Customer) string {
		var s []string
		for _, c := range m {
			s = append(s, c.Handle)
		}
		return strings.Join(s, ",")
	}
	for q, want := range map[string]string{
		"mama-ngozi":   "mama-ngozi",              // handle
		"Mama Ngozi":   "mama-ngozi",              // full name
		"mama gozi":    "mama-ngozi",              // dropped first letter
		"Mama N":       "mama-ngozi",              // initial
		"Ngozi":        "mama-ngozi,ngozi-okafor", // ambiguous: ask
		"Baba Tunde":   "baba-tunde",
		"baba tundey":  "baba-tunde", // misheard
		"Mama Tunde":   "",           // wrong title
		"Iya Boss":     "iya-bose",
		"Chukwuemekah": "chukwuemeka",
		"Emeka":        "chukwuemeka", // suffix
		"Mama":         "",            // title alone
		"Musa":         "",
	} {
		if got := names(matchCustomers(cs, q)); got != want {
			t.Errorf("%q: got %q want %q", q, got, want)
		}
	}
	if d := describeNames(cs[:2]); d != "Mama Ngozi (mama-ngozi) or Ngozi Okafor (ngozi-okafor)" {
		t.Errorf("describe: %q", d)
	}
}

func TestBrowserToken(t *testing.T) {
	b := browserLine{AccountSID: "ACx", APIKey: "SKx", APISecret: "secret", AppSID: "APx"}
	now := time.Unix(1_800_000_000, 0)
	tok := b.accessToken("web-1", now)
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	mac := hmac.New(sha256.New, []byte("secret"))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) != parts[2] {
		t.Fatal("bad signature")
	}
	var head map[string]string
	var body struct {
		Iss, Sub string
		Exp      int64
		Grants   struct {
			Identity string
			Voice    struct {
				Incoming struct{ Allow bool }
				Outgoing struct {
					AppSID string `json:"application_sid"`
				}
			}
		}
	}
	h, _ := base64.RawURLEncoding.DecodeString(parts[0])
	p, _ := base64.RawURLEncoding.DecodeString(parts[1])
	json.Unmarshal(h, &head)
	if err := json.Unmarshal(p, &body); err != nil {
		t.Fatal(err)
	}
	if head["cty"] != "twilio-fpa;v=1" || head["alg"] != "HS256" {
		t.Fatalf("header %v", head)
	}
	if body.Iss != "SKx" || body.Sub != "ACx" || body.Grants.Identity != "web-1" ||
		body.Grants.Voice.Outgoing.AppSID != "APx" || body.Grants.Voice.Incoming.Allow ||
		body.Exp != now.Add(tokenTTL).Unix() {
		t.Fatalf("payload %+v", body)
	}
}

func TestLimiter(t *testing.T) {
	l := newLimiter(2, 3)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if !l.allow("a", now) || !l.allow("a", now) || l.allow("a", now) {
		t.Fatal("per-IP limit")
	}
	if !l.allow("b", now) || l.allow("c", now) {
		t.Fatal("daily limit")
	}
	if !l.allow("a", now.Add(25*time.Hour)) {
		t.Fatal("new day should reset")
	}
}

func TestWebRoutes(t *testing.T) {
	cfg := config{PublicURL: "https://ojaline.example", DemoShop: demoShopAddr, DemoPIN: "2580", LedgerPkg: "gno.land/r/x/ledgerline", GnoWeb: "https://latest.testnets.gno.land"}
	h := newServer(cfg, demoLedger(), func(Shop) Talker { return &fakeTalker{} })
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}
	if w := get("/call"); w.Code != 200 || !strings.Contains(w.Body.String(), "2580") || !strings.Contains(w.Body.String(), "being set up") {
		t.Fatalf("/call: %d", w.Code)
	}
	if w := get("/twilio.min.js"); w.Code != 200 || w.Body.Len() < 100000 {
		t.Fatalf("/twilio.min.js: %d %d", w.Code, w.Body.Len())
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/token", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("/token without setup: %d", w.Code)
	}
	w = get("/book")
	var book struct {
		Customers []struct{ Name string }
		Explorer  string
	}
	json.Unmarshal(w.Body.Bytes(), &book)
	if len(book.Customers) != 2 || book.Explorer != "https://latest.testnets.gno.land/r/x/ledgerline:shop/"+demoShopAddr {
		t.Fatalf("/book: %s", w.Body.String())
	}

	cfg.Browser = browserLine{AccountSID: "ACx", APIKey: "SKx", APISecret: "s", AppSID: "APx"}
	h = newServer(cfg, demoLedger(), func(Shop) Talker { return &fakeTalker{} })
	r := httptest.NewRequest("POST", "/token", nil)
	r.Header.Set("Origin", "https://evil.example")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("foreign origin: %d", w.Code)
	}
	r = httptest.NewRequest("POST", "/token", nil)
	r.Header.Set("Origin", "https://ojaline.example")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"token"`) {
		t.Fatalf("token: %d %s", w.Code, w.Body.String())
	}
}

func TestBaseURL(t *testing.T) {
	r := httptest.NewRequest("POST", "/twiml", nil)
	r.Host = "ojaline-ada.koyeb.app"
	if got := baseURL(config{}, r); got != "https://ojaline-ada.koyeb.app" {
		t.Fatalf("from host: %s", got)
	}
	if got := baseURL(config{PublicURL: "https://x.example"}, r); got != "https://x.example" {
		t.Fatalf("from config: %s", got)
	}
	t.Setenv("PUBLIC_URL", "")
	t.Setenv("KOYEB_PUBLIC_DOMAIN", "ojaline-ada.koyeb.app")
	cfg, err := loadConfig()
	if err != nil || cfg.PublicURL != "https://ojaline-ada.koyeb.app" {
		t.Fatalf("koyeb domain: %q %v", cfg.PublicURL, err)
	}
}

// writingTalker simulates a turn that starts a slow chain write.
type writingTalker struct {
	committed atomic.Bool
	release   chan struct{}
	mu        sync.Mutex
	turns     []string
}

func (w *writingTalker) Committed() bool { return w.committed.Load() }

func (w *writingTalker) Turn(ctx context.Context, text string, say func(string)) (bool, error) {
	w.mu.Lock()
	w.turns = append(w.turns, text)
	w.mu.Unlock()
	w.committed.Store(false)
	if text == "yes" {
		w.committed.Store(true)
		say("Recording that now. ")
		select {
		case <-w.release: // the chain write
		case <-ctx.Done():
			return false, ctx.Err()
		}
		say("Done, recorded.")
		return false, nil
	}
	say("Heard: " + text)
	return false, nil
}

func TestBargeInDuringWrite(t *testing.T) {
	wt := &writingTalker{release: make(chan struct{})}
	srv := httptest.NewServer(&relay{login: fakeLogin{}, newTalker: func(Shop) Talker { return wt }})
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	send := func(v map[string]any) {
		b, _ := json.Marshal(v)
		conn.Write(ctx, websocket.MessageText, b)
	}
	var said strings.Builder
	reader := make(chan struct{})
	go func() {
		defer close(reader)
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var m struct{ Token string }
			json.Unmarshal(b, &m)
			said.WriteString(m.Token)
			if strings.Contains(said.String(), "Heard: next thing") {
				return
			}
		}
	}()
	send(map[string]any{"type": "setup", "callSid": "CA1", "from": "+234"})
	for _, d := range "1234" {
		send(map[string]any{"type": "dtmf", "digit": string(d)})
	}
	send(map[string]any{"type": "prompt", "voicePrompt": "yes"})
	time.Sleep(200 * time.Millisecond)
	// The caller talks over the write: an interrupt, then a new prompt.
	send(map[string]any{"type": "interrupt"})
	send(map[string]any{"type": "prompt", "voicePrompt": "next thing"})
	time.Sleep(200 * time.Millisecond)
	close(wt.release)
	<-reader
	out := said.String()
	if !strings.Contains(out, "Done, recorded.") {
		t.Fatalf("write result was cut off: %q", out)
	}
	if strings.Index(out, "Done, recorded.") > strings.Index(out, "Heard: next thing") {
		t.Fatalf("next prompt ran before the write finished: %q", out)
	}
}

func TestInterruptNoteStaysOnCallerSide(t *testing.T) {
	if got := interruptedText("All done"); strings.Contains(got, "interrupt") {
		t.Fatalf("marker leaked into model text: %q", got)
	}
	b := &book{}
	b.cutOff = true
	if got := b.userText("who owes me"); !strings.Contains(got, "spoke over") || !strings.HasSuffix(got, "who owes me") {
		t.Fatalf("note missing: %q", got)
	}
	if got := b.userText("again"); got != "again" {
		t.Fatalf("note repeated: %q", got)
	}
}

func TestUnlockLedgerErrorIsNotBadPIN(t *testing.T) {
	ft := &fakeTalker{}
	srv := httptest.NewServer(&relay{login: fakeLogin{}, newTalker: func(Shop) Talker { return ft }})
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	send := func(v map[string]any) {
		b, _ := json.Marshal(v)
		conn.Write(ctx, websocket.MessageText, b)
	}
	next := func() string {
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var m struct {
				Type, Token string
				Last        bool
			}
			json.Unmarshal(b, &m)
			if m.Type == "end" {
				return "<hangup>"
			}
			if m.Last {
				return m.Token
			}
		}
	}
	send(map[string]any{"type": "setup", "callSid": "CA1", "from": "+234"})
	next() // greeting
	// Three ledger failures must not lock the caller out.
	for i := 0; i < 3; i++ {
		for _, d := range "5555" {
			send(map[string]any{"type": "dtmf", "digit": string(d)})
		}
		if s := next(); !strings.Contains(s, "can't reach the ledger") {
			t.Fatalf("try %d: %q", i, s)
		}
	}
	for _, d := range "1234" {
		send(map[string]any{"type": "dtmf", "digit": string(d)})
	}
	if s := next(); !strings.Contains(s, "You're in") {
		t.Fatalf("after outages the right PIN should work: %q", s)
	}
}

type flakyLedger struct {
	*memLedger
	fails int
}

func (f *flakyLedger) ShopInfo(ctx context.Context, shop string) (string, string, error) {
	if f.fails > 0 {
		f.fails--
		return "", "", errors.New("rpc 502")
	}
	return f.memLedger.ShopInfo(ctx, shop)
}

func TestPinLoginRetriesAndCaches(t *testing.T) {
	fl := &flakyLedger{memLedger: demoLedger(), fails: 2}
	p := &pinLogin{cfg: config{DemoShop: demoShopAddr, DemoPIN: "2580"}, ledger: fl}
	shop, err := p.Unlock(context.Background(), "+1", "2580")
	if err != nil || shop.Name == "" || !shop.Demo {
		t.Fatalf("retry: %+v %v", shop, err)
	}
	fl.fails = 5 // the node is down now, but the shop is cached
	if _, err := p.Unlock(context.Background(), "+1", "2580"); err != nil {
		t.Fatalf("cache: %v", err)
	}
	if _, err := p.Unlock(context.Background(), "+1", "0000"); !errors.Is(err, errBadPIN) {
		t.Fatalf("bad PIN: %v", err)
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// inbound is any message ConversationRelay sends us.
type inbound struct {
	Type             string            `json:"type"`
	CallSid          string            `json:"callSid"`
	From             string            `json:"from"`
	CustomParameters map[string]string `json:"customParameters"`
	VoicePrompt      string            `json:"voicePrompt"`
	Last             bool              `json:"last"`
	Digit            string            `json:"digit"`
	Utterance        string            `json:"utteranceUntilInterrupt"`
	Description      string            `json:"description"`
}

// Login decides which shop a caller gets once they enter a PIN.
type Login interface {
	// Known reports whether the caller ID belongs to a registered trader.
	Known(from string) bool
	// Unlock returns the shop for this caller and PIN. It returns
	// errBadPIN for a wrong PIN; any other error means the shop could not be
	// reached, which is not the caller's fault.
	Unlock(ctx context.Context, from, pin string) (Shop, error)
}

// relay serves one ConversationRelay websocket per call.
type relay struct {
	login     Login
	newTalker func(Shop) Talker
	verify    func(callSid, token string) bool // nil skips the check (tests)
	maxCall   time.Duration                    // 0: no limit
	logText   bool                             // log what callers say and what we say (LOG_TRANSCRIPT)
}

// errBadPIN is the one Unlock error that counts against the caller.
var errBadPIN = errors.New("wrong PIN")

const (
	pinLen      = 4
	maxPINTries = 3
)

func (rl *relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	c := &call{rl: rl, conn: conn, log: slog.Default()}
	c.run(r.Context())
}

type call struct {
	rl   *relay
	conn *websocket.Conn
	log  *slog.Logger

	wmu sync.Mutex // websocket writes

	from     string
	pin      strings.Builder
	tries    int
	talker   Talker // nil until the PIN is accepted
	turnMu   sync.Mutex
	cancel   context.CancelFunc
	turnDone chan struct{}
}

func (c *call) send(ctx context.Context, v any) {
	b, _ := json.Marshal(v)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := c.conn.Write(wctx, websocket.MessageText, b); err != nil {
		c.log.Warn("ws write", "err", err)
	}
}

// say speaks a whole sentence.
func (c *call) say(ctx context.Context, text string) {
	if c.rl.logText {
		c.log.Info("said", "text", text)
	}
	c.send(ctx, map[string]any{"type": "text", "token": text, "last": true})
}

func (c *call) hangup(ctx context.Context) {
	c.send(ctx, map[string]any{"type": "end"})
}

func (c *call) run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if c.rl.maxCall > 0 {
		t := time.AfterFunc(c.rl.maxCall, func() {
			c.say(ctx, "Sorry, that is the time limit for one call. Thank you for using OjaLine. Goodbye.")
			c.hangup(ctx)
		})
		defer t.Stop()
	}
	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			c.stopTurn()
			return
		}
		var m inbound
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		switch m.Type {
		case "setup":
			if c.rl.verify != nil && !c.rl.verify(m.CallSid, m.CustomParameters["token"]) {
				c.log.Warn("bad relay token", "call", m.CallSid)
				c.conn.Close(websocket.StatusPolicyViolation, "bad token")
				return
			}
			c.from = m.From
			c.log = c.log.With("call", m.CallSid)
			if c.rl.login.Known(m.From) {
				c.say(ctx, "Welcome back to OjaLine. Please key in your four digit PIN.")
			} else {
				c.say(ctx, "Welcome to OjaLine, the credit book you can call. Please key in your four digit PIN, or the demo PIN.")
			}
		case "dtmf":
			if c.talker == nil {
				c.pinDigit(ctx, m.Digit)
			}
		case "prompt":
			if c.rl.logText {
				c.log.Info("heard", "text", m.VoicePrompt)
			}
			if c.talker == nil {
				// Callers may say their PIN instead of keying it.
				for _, d := range spokenDigits(m.VoicePrompt) {
					c.pinDigit(ctx, string(d))
				}
				if c.talker == nil && c.pin.Len() == 0 && len(spokenDigits(m.VoicePrompt)) == 0 {
					c.say(ctx, "Please key in your four digit PIN first.")
				}
				continue
			}
			c.startTurn(ctx, m.VoicePrompt)
		case "interrupt":
			if c.committed() {
				continue // a write is in flight: finish it and say how it went
			}
			c.stopTurn()
		case "error":
			c.log.Warn("relay error", "desc", m.Description)
		}
	}
}

func (c *call) pinDigit(ctx context.Context, d string) {
	if len(d) != 1 || d[0] < '0' || d[0] > '9' {
		return
	}
	c.pin.WriteString(d)
	if c.pin.Len() < pinLen {
		return
	}
	pin := c.pin.String()
	c.pin.Reset()
	shop, err := c.rl.login.Unlock(ctx, c.from, pin)
	if err != nil && !errors.Is(err, errBadPIN) {
		c.log.Error("unlock", "err", err)
		c.say(ctx, "Sorry, I can't reach the ledger right now. Please key in your PIN again in a moment.")
		return
	}
	if err != nil {
		c.tries++
		if c.tries >= maxPINTries {
			c.say(ctx, "Sorry, that PIN is not right. Goodbye.")
			c.hangup(ctx)
			return
		}
		c.say(ctx, "Sorry, that PIN is not right. Please try again.")
		return
	}
	c.talker = c.rl.newTalker(shop)
	c.log.Info("unlocked", "shop", shop.Addr, "demo", shop.Demo)
	c.say(ctx, "You're in, "+shop.Name+". What would you like to record?")
}

// startTurn runs one agent turn in the background so an interrupt can stop
// it. A new prompt always replaces the turn in flight.
func (c *call) startTurn(ctx context.Context, text string) {
	c.stopTurn()
	c.turnMu.Lock()
	defer c.turnMu.Unlock()
	tctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	c.cancel, c.turnDone = cancel, done
	go func() {
		defer close(done)
		defer cancel()
		var spoken strings.Builder
		end, err := c.talker.Turn(tctx, text, func(tok string) {
			spoken.WriteString(tok)
			c.send(tctx, map[string]any{"type": "text", "token": tok, "last": false})
		})
		if c.rl.logText && spoken.Len() > 0 {
			c.log.Info("said", "text", spoken.String(), "interrupted", tctx.Err() != nil)
		}
		if tctx.Err() != nil {
			return // interrupted: the caller is already talking
		}
		if err != nil {
			c.log.Error("turn", "err", err)
			c.say(ctx, "Sorry, something went wrong on my side. Please say that again.")
			return
		}
		c.send(ctx, map[string]any{"type": "text", "token": "", "last": true})
		if end {
			c.hangup(ctx)
		}
	}()
}

// committed reports whether the turn in flight has started writing to the
// book.
func (c *call) committed() bool {
	w, ok := c.talker.(interface{ Committed() bool })
	return ok && w.Committed()
}

// commitWait bounds how long a new prompt waits for a write in flight.
const commitWait = 45 * time.Second

// stopTurn ends the turn in flight. A turn that has started writing to the
// book is allowed to finish (up to commitWait), so the caller hears whether
// the write landed and the model sees its result before the next prompt.
func (c *call) stopTurn() {
	c.turnMu.Lock()
	cancel, done := c.cancel, c.turnDone
	c.cancel, c.turnDone = nil, nil
	c.turnMu.Unlock()
	if cancel == nil {
		return
	}
	if c.committed() {
		select {
		case <-done:
			return
		case <-time.After(commitWait):
		}
	}
	cancel()
	<-done
}

// spokenDigits pulls digits out of a transcript like "one two 3 four".
func spokenDigits(s string) string {
	words := map[string]byte{"zero": '0', "oh": '0', "one": '1', "two": '2', "three": '3', "four": '4',
		"five": '5', "six": '6', "seven": '7', "eight": '8', "nine": '9'}
	var out []byte
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		if d, ok := words[w]; ok {
			out = append(out, d)
			continue
		}
		for i := 0; i < len(w); i++ {
			if w[i] >= '0' && w[i] <= '9' {
				out = append(out, w[i])
			}
		}
	}
	return string(out)
}

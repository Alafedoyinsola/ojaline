package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// This file holds everything about the conversation that doesn't depend on
// which AI model runs it: the system prompt, the tools, and the write gate.
// claude.go and gemini.go each drive a model over this shared book.

// Talker answers one caller turn, streaming spoken text through say. It
// reports whether the call should end after this turn.
type Talker interface {
	Turn(ctx context.Context, text string, say func(string)) (end bool, err error)
}

// Shop is the shop a caller has unlocked with their PIN.
type Shop struct {
	Addr     string
	Name     string
	Currency string
	Demo     bool
}

// Action is a write the agent has read back and is waiting for the caller to
// confirm. The server holds it, not the model, so a write needs a real "yes"
// in a later caller turn.
type Action struct {
	Kind   string // credit, payment, customer
	Handle string
	Name   string
	Amount int64
	Note   string
	turn   int
}

func (a *Action) describe(cur string) string {
	switch a.Kind {
	case "customer":
		return fmt.Sprintf("add new customer %s (handle %s)", a.Name, a.Handle)
	case "payment":
		return fmt.Sprintf("record a payment of %s from %s", spokenMoney(cur, a.Amount), a.Handle)
	default:
		s := fmt.Sprintf("record a credit of %s to %s", spokenMoney(cur, a.Amount), a.Handle)
		if a.Note != "" {
			s += " for " + a.Note
		}
		return s
	}
}

// book is one call's state: the shop, the pending write and the turn count.
type book struct {
	ledger  Ledger
	shop    Shop
	pending *Action
	turn    int
	end     bool
	say     func(string) // speaks to the caller mid-turn; set by each Turn
}

const maxToolRounds = 6

const interruptedNote = " (interrupted)"

func (b *book) system(ctx context.Context) (string, error) {
	customers, err := b.ledger.Customers(ctx, b.shop.Addr)
	if err != nil {
		return "", err
	}
	var s strings.Builder
	fmt.Fprintf(&s, systemPrompt, b.shop.Name, currencyWord(b.shop.Currency))
	if b.shop.Demo {
		s.WriteString("\nThis is the public demo shop on a test network; callers may be hackathon judges trying it out. Be welcoming and offer a quick example if they seem unsure.\n")
	}
	s.WriteString("\nCustomers right now (handle | name | owes):\n")
	if len(customers) == 0 {
		s.WriteString("(none yet)\n")
	}
	for _, c := range customers {
		fmt.Fprintf(&s, "%s | %s | %s\n", c.Handle, c.Name, spokenMoney(b.shop.Currency, c.Owed))
	}
	if b.pending != nil {
		fmt.Fprintf(&s, "\nWaiting for the caller to confirm: %s.\n", b.pending.describe(b.shop.Currency))
	}
	return s.String(), nil
}

const systemPrompt = `You are OjaLine, the phone line that keeps the credit book for %s, a market shop. The trader is on a phone call with you. Everything you write is spoken aloud by text-to-speech.

How to speak:
- Short, warm, plain sentences. One or two sentences per reply unless asked for a list.
- No markdown, lists, symbols or emoji. Say amounts in words-friendly form, like "5,000 %s".
- Callers may use Nigerian English or Pidgin and say amounts like "5k", "two and a half", "ten thousand". Speech recognition makes mistakes; if a name or amount is unclear, ask.

How the book works:
- A credit means the customer took goods now and owes for them. A payment means the customer paid some of what they owe.
- To record anything, first call propose_entry (or propose_new_customer), then read the result back in one sentence and ask "Shall I record it?". Only call confirm_pending after the caller clearly says yes in their next turn. If they say no or change something, call cancel_pending or propose again.
- Match spoken names to customer handles from the list below ("Ngozi" or "Mama N" may be mama-ngozi). If two customers could match, ask which one. If no one matches, offer to add a new customer.
- When you call confirm_pending, the line itself says "Recording that now" while the write runs. Don't say it yourself; afterwards just confirm briefly that it's done.
- If a tool returns an error, explain it simply and suggest what to do.
- When the caller is done, say a short goodbye and call end_call.
`

// ---------------------------------------------------------------------------
// Tools, described once and converted for each model's API.

type toolSpec struct {
	Name        string
	Description string
	Properties  map[string]any
	Required    []string
}

func toolSpecs() []toolSpec {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	return []toolSpec{
		{"list_customers", "List every customer with what they owe, how much they have repaid and how many entries await their confirmation. Use for 'who owes me', 'how much does X owe'.", map[string]any{}, nil},
		{"recent_entries", "The shop's most recent credits and payments, newest first.", map[string]any{
			"limit": map[string]any{"type": "integer", "description": "How many entries, 1-20. Default 5."},
		}, nil},
		{"propose_entry", "Prepare a credit or payment for the caller to confirm. Nothing is written until confirm_pending.", map[string]any{
			"kind":     map[string]any{"type": "string", "enum": []string{"credit", "payment"}},
			"customer": str("The customer's handle, e.g. mama-ngozi"),
			"amount":   map[string]any{"type": "integer", "description": "Whole amount in the shop's currency, e.g. 5000"},
			"note":     str("For credits: what was taken, e.g. '2 bags of rice'. Optional."),
		}, []string{"kind", "customer", "amount"}},
		{"propose_new_customer", "Prepare adding a new customer for the caller to confirm.", map[string]any{
			"handle": str("Lowercase id of a-z, 0-9 and dashes, e.g. iya-bose"),
			"name":   str("Name as the trader says it, e.g. Iya Bose"),
		}, []string{"handle", "name"}},
		{"confirm_pending", "Write the prepared action to the book. Only after the caller said yes in a turn after you read it back.", map[string]any{}, nil},
		{"cancel_pending", "Drop the prepared action.", map[string]any{}, nil},
		{"end_call", "Hang up after your goodbye.", map[string]any{}, nil},
	}
}

// runTool executes one tool call and returns its result text.
func (b *book) runTool(ctx context.Context, name string, input []byte) (string, bool) {
	out, err := b.tool(ctx, name, input)
	if err != nil {
		return "Error: " + err.Error(), true
	}
	return out, false
}

func (b *book) tool(ctx context.Context, name string, input []byte) (string, error) {
	cur := b.shop.Currency
	switch name {
	case "list_customers":
		cs, err := b.ledger.Customers(ctx, b.shop.Addr)
		if err != nil {
			return "", err
		}
		if len(cs) == 0 {
			return "No customers yet.", nil
		}
		var s strings.Builder
		for _, c := range cs {
			fmt.Fprintf(&s, "%s (%s): owes %s, repaid %s, %d unconfirmed\n", c.Name, c.Handle,
				spokenMoney(cur, c.Owed), spokenMoney(cur, c.Repaid), c.Pending)
		}
		return s.String(), nil

	case "recent_entries":
		var in struct {
			Limit int `json:"limit"`
		}
		if err := decode(input, &in); err != nil {
			return "", err
		}
		if in.Limit <= 0 || in.Limit > 20 {
			in.Limit = 5
		}
		es, err := b.ledger.Recent(ctx, b.shop.Addr, in.Limit)
		if err != nil {
			return "", err
		}
		if len(es) == 0 {
			return "No entries yet.", nil
		}
		var s strings.Builder
		for _, e := range es {
			fmt.Fprintf(&s, "#%d %s %s %s, %s", e.ID, e.Kind, e.Customer, spokenMoney(cur, e.Amount), e.Status)
			if e.Note != "" {
				s.WriteString(", " + e.Note)
			}
			s.WriteString("\n")
		}
		return s.String(), nil

	case "propose_entry":
		var in struct {
			Kind     string `json:"kind"`
			Customer string `json:"customer"`
			Amount   int64  `json:"amount"`
			Note     string `json:"note"`
		}
		if err := decode(input, &in); err != nil {
			return "", err
		}
		if in.Kind != "credit" && in.Kind != "payment" {
			return "", errors.New("kind must be credit or payment")
		}
		if in.Amount <= 0 {
			return "", errors.New("amount must be more than zero")
		}
		c, err := b.findCustomer(ctx, in.Customer)
		if err != nil {
			return "", err
		}
		if in.Kind == "payment" && in.Amount > c.Owed {
			return "", fmt.Errorf("%s only owes %s, so a payment of %s is too much", c.Name, spokenMoney(cur, c.Owed), spokenMoney(cur, in.Amount))
		}
		b.pending = &Action{Kind: in.Kind, Handle: c.Handle, Name: c.Name, Amount: in.Amount, Note: strings.TrimSpace(in.Note), turn: b.turn}
		after := c.Owed + in.Amount
		if in.Kind == "payment" {
			after = c.Owed - in.Amount
		}
		return fmt.Sprintf("Prepared: %s. %s would then owe %s. Read this back and ask the caller to confirm.",
			b.pending.describe(cur), c.Name, spokenMoney(cur, after)), nil

	case "propose_new_customer":
		var in struct {
			Handle string `json:"handle"`
			Name   string `json:"name"`
		}
		if err := decode(input, &in); err != nil {
			return "", err
		}
		in.Name = strings.TrimSpace(in.Name)
		if in.Name == "" {
			return "", errors.New("name is required")
		}
		if err := checkHandle(in.Handle); err != nil {
			return "", err
		}
		if _, err := b.findCustomer(ctx, in.Handle); err == nil {
			return "", errors.New("a customer with that handle already exists")
		}
		b.pending = &Action{Kind: "customer", Handle: in.Handle, Name: in.Name, turn: b.turn}
		return "Prepared: " + b.pending.describe(cur) + ". Ask the caller to confirm.", nil

	case "confirm_pending":
		p := b.pending
		if p == nil {
			return "", errors.New("nothing is waiting to be confirmed")
		}
		if p.turn == b.turn {
			return "", errors.New("read the action back and wait for the caller to say yes before confirming")
		}
		b.pending = nil
		// Chain writes take a few seconds; fill the silence right away.
		if b.say != nil {
			b.say("Recording that now. ")
		}
		switch p.Kind {
		case "customer":
			if err := b.ledger.AddCustomer(ctx, b.shop.Addr, p.Handle, p.Name); err != nil {
				return "", err
			}
			return fmt.Sprintf("Added %s.", p.Name), nil
		case "payment":
			id, err := b.ledger.RecordPayment(ctx, b.shop.Addr, p.Handle, p.Amount, p.Note)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Recorded as entry %d. It now waits for %s to confirm from their wallet.", id, p.Name), nil
		default:
			id, err := b.ledger.RecordCredit(ctx, b.shop.Addr, p.Handle, p.Amount, p.Note)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Recorded as entry %d. It now waits for %s to confirm from their wallet.", id, p.Name), nil
		}

	case "cancel_pending":
		b.pending = nil
		return "Cancelled. Nothing was recorded.", nil

	case "end_call":
		b.end = true
		return "The call will end after this reply.", nil
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

func (b *book) findCustomer(ctx context.Context, handle string) (Customer, error) {
	cs, err := b.ledger.Customers(ctx, b.shop.Addr)
	if err != nil {
		return Customer{}, err
	}
	handle = strings.ToLower(strings.TrimSpace(handle))
	for _, c := range cs {
		if c.Handle == handle {
			return c, nil
		}
	}
	return Customer{}, fmt.Errorf("no customer with handle %q", handle)
}

// decode parses a tool input strictly. A cut-off or malformed input is an
// error the model sees, never a half-filled action.
func decode(input []byte, v any) error {
	if len(input) == 0 {
		input = []byte("{}")
	}
	if err := json.Unmarshal(input, v); err != nil {
		return fmt.Errorf("INVALID_JSON: %v", err)
	}
	return nil
}

func currencyWord(code string) string {
	switch code {
	case "NGN":
		return "naira"
	case "GHS":
		return "cedis"
	case "KES":
		return "shillings"
	}
	return code
}

// spokenMoney formats 25000 as "25,000 naira".
func spokenMoney(code string, n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	d := strconv.FormatInt(n, 10)
	var s strings.Builder
	for i := range len(d) {
		if i > 0 && (len(d)-i)%3 == 0 {
			s.WriteByte(',')
		}
		s.WriteByte(d[i])
	}
	out := s.String() + " " + currencyWord(code)
	if neg {
		out = "minus " + out
	}
	return out
}

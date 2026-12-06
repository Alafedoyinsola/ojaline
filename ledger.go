package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/gnolang/gno/gno.land/pkg/gnoclient"
	"github.com/gnolang/gno/gno.land/pkg/sdk/vm"
	rpcclient "github.com/gnolang/gno/tm2/pkg/bft/rpc/client"
)

// Customer is one line of a shop's book.
type Customer struct {
	Handle  string
	Name    string
	Owed    int64 // outstanding balance (credits minus payments, excluding disputed and cancelled)
	Repaid  int64
	Pending int // entries the customer has not yet confirmed
}

// Entry is one credit or payment.
type Entry struct {
	ID       uint64
	Customer string
	Kind     string // "credit" or "payment"
	Amount   int64
	Status   string // pending, confirmed, disputed, cancelled
	Note     string
}

// Ledger is what OjaLine needs from Ledgerline. The gno implementation talks
// to the realm; the memory one backs tests and local console runs.
type Ledger interface {
	ShopInfo(ctx context.Context, shop string) (name, currency string, err error)
	Customers(ctx context.Context, shop string) ([]Customer, error)
	Recent(ctx context.Context, shop string, n int) ([]Entry, error)
	AddCustomer(ctx context.Context, shop, handle, name string) error
	RecordCredit(ctx context.Context, shop, handle string, amount int64, note string) (uint64, error)
	RecordPayment(ctx context.Context, shop, handle string, amount int64, note string) (uint64, error)
}

// ---------------------------------------------------------------------------
// Gno implementation

type gnoLedger struct {
	client  *gnoclient.Client
	pkgPath string
	clerk   string // OjaLine's own address, authorized as a clerk by each shop

	mu sync.Mutex // one transaction at a time, so sequence numbers don't collide
}

// newGnoLedger signs with the clerk's mnemonic (the hosted server's way).
func newGnoLedger(rpcURL, chainID, pkgPath, mnemonic string) (*gnoLedger, error) {
	signer, err := gnoclient.SignerFromBip39(mnemonic, chainID, "", 0, 0)
	if err != nil {
		return nil, fmt.Errorf("clerk key: %w", err)
	}
	return newGnoLedgerWithSigner(rpcURL, pkgPath, signer)
}

// newGnoLedgerWithSigner takes any signer, such as a local gnokey keybase.
// A nil signer gives a read-only ledger.
func newGnoLedgerWithSigner(rpcURL, pkgPath string, signer gnoclient.Signer) (*gnoLedger, error) {
	rpc, err := rpcclient.NewHTTPClient(rpcURL)
	if err != nil {
		return nil, fmt.Errorf("gno rpc: %w", err)
	}
	g := &gnoLedger{client: &gnoclient.Client{Signer: signer, RPCClient: rpc}, pkgPath: pkgPath}
	if signer != nil {
		info, err := signer.Info()
		if err != nil {
			return nil, err
		}
		g.clerk = info.GetAddress().String()
	}
	return g, nil
}

func (g *gnoLedger) qeval(expr string) (string, error) {
	raw, _, err := g.client.QEval(g.pkgPath, expr)
	if err != nil {
		return "", err
	}
	return parseQEvalString(raw)
}

func (g *gnoLedger) ShopInfo(_ context.Context, shop string) (string, string, error) {
	s, err := g.qeval(fmt.Sprintf("ShopInfo(%q)", shop))
	if err != nil {
		return "", "", err
	}
	name, cur, ok := strings.Cut(s, "\t")
	if !ok {
		return "", "", errors.New("shop not found")
	}
	return name, cur, nil
}

func (g *gnoLedger) Customers(_ context.Context, shop string) ([]Customer, error) {
	s, err := g.qeval(fmt.Sprintf("CustomerList(%q)", shop))
	if err != nil {
		return nil, err
	}
	return parseCustomerList(s)
}

func (g *gnoLedger) Recent(_ context.Context, shop string, n int) ([]Entry, error) {
	s, err := g.qeval(fmt.Sprintf("RecentEntries(%q, %d)", shop, n))
	if err != nil {
		return nil, err
	}
	return parseEntries(s)
}

func (g *gnoLedger) call(fn string, args ...string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	info, err := g.client.Signer.Info()
	if err != nil {
		return "", err
	}
	res, err := g.client.Call(gnoclient.BaseTxCfg{
		GasFee:    "1000000ugnot",
		GasWanted: 20_000_000,
		Memo:      "OjaLine",
	}, vm.MsgCall{
		Caller:  info.GetAddress(),
		PkgPath: g.pkgPath,
		Func:    fn,
		Args:    args,
	})
	if err != nil {
		return "", errors.New(realmError(err.Error()))
	}
	return string(res.DeliverTx.Data), nil
}

func (g *gnoLedger) AddCustomer(_ context.Context, shop, handle, name string) error {
	_, err := g.call("ClerkAddCustomer", shop, handle, name)
	return err
}

func (g *gnoLedger) RecordCredit(_ context.Context, shop, handle string, amount int64, note string) (uint64, error) {
	out, err := g.call("ClerkRecordCredit", shop, handle, strconv.FormatInt(amount, 10), note)
	if err != nil {
		return 0, err
	}
	return parseTypedUint(out)
}

func (g *gnoLedger) RecordPayment(_ context.Context, shop, handle string, amount int64, note string) (uint64, error) {
	out, err := g.call("ClerkRecordPayment", shop, handle, strconv.FormatInt(amount, 10), note)
	if err != nil {
		return 0, err
	}
	return parseTypedUint(out)
}

// parseQEvalString turns a qeval result like `("a\tb" string)` into a b.
func parseQEvalString(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "(") || !strings.HasSuffix(s, " string)") {
		return "", fmt.Errorf("unexpected qeval result %q", raw)
	}
	return strconv.Unquote(s[1 : len(s)-len(" string)")])
}

// parseTypedUint parses a call result like "(7 uint64)".
func parseTypedUint(raw string) (uint64, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "(")
	num, _, _ := strings.Cut(s, " ")
	return strconv.ParseUint(num, 10, 64)
}

func parseCustomerList(s string) ([]Customer, error) {
	var out []Customer
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 5 {
			return nil, fmt.Errorf("bad customer line %q", line)
		}
		owed, err1 := strconv.ParseInt(f[2], 10, 64)
		repaid, err2 := strconv.ParseInt(f[3], 10, 64)
		pending, err3 := strconv.Atoi(f[4])
		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, fmt.Errorf("bad customer line %q: %w", line, err)
		}
		out = append(out, Customer{Handle: f[0], Name: f[1], Owed: owed, Repaid: repaid, Pending: pending})
	}
	return out, nil
}

func parseEntries(s string) ([]Entry, error) {
	var out []Entry
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\t", 6)
		if len(f) != 6 {
			return nil, fmt.Errorf("bad entry line %q", line)
		}
		id, err1 := strconv.ParseUint(f[0], 10, 64)
		amt, err2 := strconv.ParseInt(f[3], 10, 64)
		if err := errors.Join(err1, err2); err != nil {
			return nil, fmt.Errorf("bad entry line %q: %w", line, err)
		}
		out = append(out, Entry{ID: id, Customer: f[1], Kind: f[2], Amount: amt, Status: f[4], Note: f[5]})
	}
	return out, nil
}

// realmError pulls the realm's panic message out of a failed transaction's
// log, so the agent can say it in plain words.
func realmError(msg string) string {
	for _, marker := range []string{"panic: ", "panic msg: "} {
		if i := strings.LastIndex(msg, marker); i >= 0 {
			msg = msg[i+len(marker):]
			break
		}
	}
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	msg = strings.Trim(strings.TrimSpace(msg), `"`)
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return msg
}

// ---------------------------------------------------------------------------
// In-memory implementation (tests and console mode). It applies the same
// rules as the realm for the cases a caller can hit.

type memShop struct {
	name, currency string
	customers      map[string]*Customer
	entries        []Entry
}

type memLedger struct {
	mu     sync.Mutex
	shops  map[string]*memShop
	nextID uint64
}

func newMemLedger() *memLedger { return &memLedger{shops: map[string]*memShop{}, nextID: 1} }

func (m *memLedger) addShop(addr, name, currency string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.shops[addr] = &memShop{name: name, currency: currency, customers: map[string]*Customer{}}
}

func (m *memLedger) shop(addr string) (*memShop, error) {
	s, ok := m.shops[addr]
	if !ok {
		return nil, errors.New("shop not found")
	}
	return s, nil
}

func (m *memLedger) ShopInfo(_ context.Context, addr string) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.shop(addr)
	if err != nil {
		return "", "", err
	}
	return s.name, s.currency, nil
}

func (m *memLedger) Customers(_ context.Context, addr string) ([]Customer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.shop(addr)
	if err != nil {
		return nil, err
	}
	out := make([]Customer, 0, len(s.customers))
	for _, c := range s.customers {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Handle < out[j].Handle })
	return out, nil
}

func (m *memLedger) Recent(_ context.Context, addr string, n int) ([]Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.shop(addr)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for i := len(s.entries) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, s.entries[i])
	}
	return out, nil
}

func (m *memLedger) AddCustomer(_ context.Context, addr, handle, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.shop(addr)
	if err != nil {
		return err
	}
	if err := checkHandle(handle); err != nil {
		return err
	}
	if _, ok := s.customers[handle]; ok {
		return errors.New("customer already exists")
	}
	s.customers[handle] = &Customer{Handle: handle, Name: name}
	return nil
}

func (m *memLedger) record(addr, handle, kind string, amount int64, note string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.shop(addr)
	if err != nil {
		return 0, err
	}
	c, ok := s.customers[handle]
	if !ok {
		return 0, errors.New("customer not found")
	}
	if amount <= 0 {
		return 0, errors.New("amount must be positive")
	}
	if kind == "payment" {
		if amount > c.Owed {
			return 0, errors.New("payment is more than the customer owes")
		}
		c.Owed -= amount
		c.Repaid += amount
	} else {
		c.Owed += amount
	}
	c.Pending++
	id := m.nextID
	m.nextID++
	s.entries = append(s.entries, Entry{ID: id, Customer: handle, Kind: kind, Amount: amount, Status: "pending", Note: note})
	return id, nil
}

func (m *memLedger) RecordCredit(_ context.Context, addr, handle string, amount int64, note string) (uint64, error) {
	return m.record(addr, handle, "credit", amount, note)
}

func (m *memLedger) RecordPayment(_ context.Context, addr, handle string, amount int64, note string) (uint64, error) {
	return m.record(addr, handle, "payment", amount, note)
}

// checkHandle mirrors the realm's handle rule: 1-32 of a-z, 0-9 and -.
func checkHandle(h string) error {
	if h == "" || len(h) > 32 {
		return errors.New("handle must be 1-32 characters")
	}
	for i := 0; i < len(h); i++ {
		ch := h[i]
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
			return errors.New("handle may only use a-z, 0-9 and -")
		}
	}
	return nil
}

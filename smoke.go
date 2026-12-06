package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gnolang/gno/gno.land/pkg/gnoclient"
	"github.com/gnolang/gno/tm2/pkg/crypto/keys"
	"golang.org/x/term"
)

var (
	smokeKey  = flag.String("smoke", "", "gnokey key name: run a live check against the chain as that clerk, then exit")
	smokeShop = flag.String("shop", "", "shop address for -smoke")
	smokeRead = flag.Bool("read", false, "with -shop: only read the shop, no key or password needed")
)

// runSmoke exercises the real ledger path: reads, then (with a key) clerk
// writes that also seed the demo shop. The password is typed hidden in the
// terminal; the key never leaves the local gnokey keybase.
func runSmoke(cfg config) error {
	ctx := context.Background()
	if *smokeShop == "" {
		return fmt.Errorf("-shop is required")
	}
	var signer gnoclient.Signer
	if !*smokeRead {
		home := os.Getenv("GNOHOME")
		if home == "" {
			dir, err := os.UserConfigDir()
			if err != nil {
				return err
			}
			home = filepath.Join(dir, "gno")
		}
		kb, err := keys.NewKeyBaseFromDir(home)
		if err != nil {
			return err
		}
		fmt.Printf("Password for %s: ", *smokeKey)
		pw, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return err
		}
		s := gnoclient.SignerFromKeybase{Keybase: kb, Account: *smokeKey, Password: string(pw), ChainID: cfg.GnoChainID}
		if err := s.Validate(); err != nil {
			return fmt.Errorf("key check failed (wrong password?): %w", err)
		}
		signer = s
	}
	g, err := newGnoLedgerWithSigner(cfg.GnoRPC, cfg.LedgerPkg, signer)
	if err != nil {
		return err
	}
	show := func() error {
		name, cur, err := g.ShopInfo(ctx, *smokeShop)
		if err != nil {
			return err
		}
		fmt.Printf("Shop: %s (%s)\n", name, cur)
		cs, err := g.Customers(ctx, *smokeShop)
		if err != nil {
			return err
		}
		for _, c := range cs {
			fmt.Printf("  %-12s %-12s owes %s, %d unconfirmed\n", c.Handle, c.Name, spokenMoney(cur, c.Owed), c.Pending)
		}
		es, err := g.Recent(ctx, *smokeShop, 5)
		if err != nil {
			return err
		}
		for _, e := range es {
			fmt.Printf("  #%d %s %s %s %s %q\n", e.ID, e.Kind, e.Customer, spokenMoney(cur, e.Amount), e.Status, e.Note)
		}
		return nil
	}
	if err := show(); err != nil {
		return err
	}
	if signer == nil {
		return nil
	}

	fmt.Println("Signing as clerk", g.clerk)
	step := func(what string, err error) error {
		if err != nil {
			fmt.Printf("  %s: FAILED: %v\n", what, err)
			return err
		}
		fmt.Printf("  %s: ok\n", what)
		return nil
	}
	cs, _ := g.Customers(ctx, *smokeShop)
	have := map[string]bool{}
	for _, c := range cs {
		have[c.Handle] = true
	}
	for _, c := range [][2]string{{"mama-ngozi", "Mama Ngozi"}, {"baba-tunde", "Baba Tunde"}, {"iya-bose", "Iya Bose"}} {
		if !have[c[0]] {
			if err := step("add "+c[1], g.AddCustomer(ctx, *smokeShop, c[0], c[1])); err != nil {
				return err
			}
		}
	}
	id, err := g.RecordCredit(ctx, *smokeShop, "mama-ngozi", 25000, "2 bags of rice")
	if err := step(fmt.Sprintf("credit 25,000 to mama-ngozi (entry %d)", id), err); err != nil {
		return err
	}
	id, err = g.RecordPayment(ctx, *smokeShop, "mama-ngozi", 5000, "")
	if err := step(fmt.Sprintf("payment 5,000 from mama-ngozi (entry %d)", id), err); err != nil {
		return err
	}
	// The realm must refuse an overpayment, and we must turn its panic into
	// a plain sentence the agent can say.
	_, err = g.RecordPayment(ctx, *smokeShop, "baba-tunde", 999999, "")
	if err == nil {
		return fmt.Errorf("overpayment was accepted")
	}
	fmt.Printf("  overpayment refused as expected: %q\n", err.Error())
	if strings.Contains(err.Error(), "\n") {
		return fmt.Errorf("error message not cleaned up")
	}
	return show()
}

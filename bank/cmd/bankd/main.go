// Command bankd runs one sample bank. The same binary is every bank; the
// environment picks its id, accounts and failure profile.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/api/connectsign"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/bank/ledger"
	"github.com/ayushks1ngh/npci/core/graceful"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	id := env("BANK_ID", "bank-a")
	addr := env("BANK_ADDR", ":8081")

	l := ledger.New(strings.ToUpper(id))
	svc := bank.New(id, l, bank.StaticPIN(env("BANK_DEMO_PIN", "1234")), profile(log, env("BANK_PROFILE", "healthy")))
	// BANK_JOURNAL keeps balances, holds, mandates and reserves across restarts (ADR-105).
	// Without it the bank is in memory only, which suits tests and demos.
	if path := os.Getenv("BANK_JOURNAL"); path != "" {
		n, err := svc.OpenJournal(path)
		if err != nil {
			fatal(log, "BANK_JOURNAL", err)
		}
		log.Info("bank state restored", "path", path, "operations", n)
	}
	// BANK_ACCOUNTS=acct-alice:Alice:100000,acct-carol:Carol:5000 (minor units)
	for _, kv := range split(os.Getenv("BANK_ACCOUNTS")) {
		parts := strings.SplitN(kv, ":", 3)
		bal, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
		if len(parts) != 3 || err != nil {
			fatal(log, "BANK_ACCOUNTS", err)
		}
		if err := svc.OpenAccount(parts[0], parts[1], bal); err != nil {
			fatal(log, "BANK_ACCOUNTS", err)
		}
	}

	signing, err := connectsign.FromEnv(ctx, log, id)
	if err != nil {
		fatal(log, "SIGN_*", err)
	}

	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewBankServiceHandler(bank.Handler(svc), signing.HandlerOptions()...))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })

	log.Info("bank listening", "id", id, "addr", addr, "profile", env("BANK_PROFILE", "healthy"))
	srv := &http.Server{Addr: addr, Handler: signing.Wrap(mux), ReadHeaderTimeout: 5 * time.Second}
	err = graceful.Serve(srv, signing.Serve)
	signing.Close() // flush spans before fatal exits
	if err != nil {
		fatal(log, "serve", err)
	}
}

// profile maps a name to a failure behaviour.
//
//	healthy   no faults
//	slow      every reply takes 3s, past the switch's leg timeout
//	lossy     credit replies are lost after the credit is posted
//	rejecting every credit is refused
func profile(log *slog.Logger, name string) bank.Profile {
	switch name {
	case "healthy":
		return bank.Profile{Name: name}
	case "slow":
		return bank.Profile{Name: name, Delay: 3 * time.Second}
	case "lossy":
		return bank.Profile{Name: name, Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropAfter}}
	case "no-capture":
		// The paying bank holds the money but never answers a capture: a payment
		// stays CAPTURED until the bank is fixed (ADR-020).
		return bank.Profile{Name: name, Drop: map[string]bank.DropMode{bank.OpCapture: bank.DropBefore}}
	case "rejecting":
		return bank.Profile{Name: name, RejectCredit: openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED}
	}
	fatal(log, "BANK_PROFILE", nil)
	return bank.Profile{}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func split(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func fatal(log *slog.Logger, what string, err error) {
	log.Error("fatal", "what", what, "err", err)
	os.Exit(1)
}

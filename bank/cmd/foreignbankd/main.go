// Command foreignbankd serves a stand-in for a real bank's own HTTP/JSON API
// (bank/foreignbank), for trying out bank onboarding in Compose: it is a sample
// bank behind an API with a different shape, protected by one API key.
package main

import (
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/bank/foreignbank"
	"github.com/ayushks1ngh/npci/bank/ledger"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	l := ledger.New("FOREIGN")
	// FOREIGN_ACCOUNTS=acct-rich:Rich:1000000,acct-poor:Poor:10 (minor units)
	for _, kv := range strings.Split(env("FOREIGN_ACCOUNTS", "acct-rich:Rich:1000000,acct-poor:Poor:10,acct-pin:Pin:1000000,acct-payee:Payee:0"), ",") {
		p := strings.SplitN(kv, ":", 3)
		bal, err := strconv.ParseInt(p[len(p)-1], 10, 64)
		if len(p) != 3 || err != nil {
			log.Error("cannot start", "setting", "FOREIGN_ACCOUNTS")
			os.Exit(1)
		}
		l.Open(p[0], p[1], bal)
	}
	h := foreignbank.Handler(bank.New("foreign", l, bank.StaticPIN(env("FOREIGN_PIN", "1234")), bank.Profile{}))
	mux := http.NewServeMux()
	mux.Handle("/v2/", h)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	addr := env("FOREIGN_ADDR", ":8181")
	log.Info("foreign bank listening", "addr", addr)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Error("serve", "err", srv.ListenAndServe())
	os.Exit(1)
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

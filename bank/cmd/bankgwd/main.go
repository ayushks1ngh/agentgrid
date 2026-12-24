// Command bankgwd serves the bank side of the protocol for a bank that has its
// own HTTP/JSON API, from a reviewed adapter spec (ADR-028). It is the process
// the switch calls instead of a bank's own implementation: GATEWAY_SPEC_PATH is
// the spec that passed the conformance suite, GATEWAY_BASE_URL is where the
// bank's API lives (set by whoever deploys it, never by the spec), and the
// API credential comes from the environment variable the spec names.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/api/connectsign"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/bank/httpbank"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	raw, err := os.ReadFile(need(log, "GATEWAY_SPEC_PATH", "the adapter spec"))
	if err != nil {
		fatal(log, "GATEWAY_SPEC_PATH", err.Error())
	}
	spec, err := httpbank.Parse(raw)
	if err != nil {
		fatal(log, "GATEWAY_SPEC_PATH", err.Error())
	}
	allow := func(string) bool { return true }
	if hosts := os.Getenv("GATEWAY_ALLOW_HOSTS"); hosts != "" {
		set := map[string]bool{}
		for _, h := range strings.Split(hosts, ",") {
			set[strings.TrimSpace(h)] = true
		}
		allow = func(h string) bool { return set[h] }
	}
	gw, err := httpbank.New(httpbank.Config{Spec: spec, BaseURL: need(log, "GATEWAY_BASE_URL", "the bank's API address"),
		Secret: func(ref string) (string, bool) { v := os.Getenv(ref); return v, v != "" }, AllowHost: allow})
	if err != nil {
		fatal(log, "gateway", err.Error())
	}
	signing, err := connectsign.FromEnv(ctx, log, spec.BankID)
	if err != nil {
		fatal(log, "SIGN_*", err.Error())
	}

	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewBankServiceHandler(httpbank.Handler(gw), signing.HandlerOptions()...))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	addr := env("GATEWAY_ADDR", ":8081")
	srv := &http.Server{Addr: addr, Handler: signing.Wrap(mux), ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); srv.Shutdown(context.Background()) }()
	log.Info("bank gateway listening", "bank", spec.BankID, "addr", addr)
	err = signing.Serve(srv)
	signing.Close()
	if err != http.ErrServerClosed {
		fatal(log, "serve", err.Error())
	}
}

func need(log *slog.Logger, key, what string) string {
	v := os.Getenv(key)
	if v == "" {
		fatal(log, key, "must be set: "+what)
	}
	return v
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func fatal(log *slog.Logger, what, why string) {
	log.Error("cannot start", "setting", what, "problem", why)
	os.Exit(1)
}

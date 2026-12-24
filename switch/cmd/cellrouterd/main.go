// Command cellrouterd runs the cell router: one address in front of many cells.
//
//	CELLS=1=http://switch-1:8080,2=http://switch-2:8080 cellrouterd
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/core/tlsx"
	"github.com/ayushks1ngh/npci/core/trace"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/switch/cellrouter"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	urls := map[txnid.Cell]string{}
	for _, kv := range strings.Split(os.Getenv("CELLS"), ",") { // 1=http://switch-1:8080,2=http://switch-2:8080
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		n, url, ok := strings.Cut(kv, "=")
		id, err := strconv.ParseUint(n, 10, 16)
		if !ok || err != nil || url == "" {
			fatal(log, "CELLS", "want cell=url pairs, for example 1=http://switch-1:8080")
		}
		urls[txnid.Cell(id)] = url
	}
	if len(urls) == 0 {
		fatal(log, "CELLS", "must name at least one cell")
	}
	// The router forwards bytes and headers untouched, so it needs no key: a cell verifies the PSP's own signature (ADR-023).
	tlsSetup, err := tlsx.FromEnv(os.Getenv) // TLS_*: terminate mutual TLS for PSPs and use it towards the cells
	if err != nil {
		fatal(log, "TLS_*", err.Error())
	}
	if !tlsSetup.On() {
		log.Warn("mutual TLS is OFF: calls through the router travel in clear text (set TLS_CERT_FILE, TLS_KEY_FILE and TLS_CA_FILE)")
	}
	tracer, closeTrace, err := trace.FromEnv(os.Getenv, env("ROUTER_ID", "cell-router"), log) // TRACE_*: the trace continues through the router into the cell
	if err != nil {
		fatal(log, "TRACE_*", err.Error())
	}
	router, err := cellrouter.New(urls, tracer.Transport(tlsSetup.Transport()), log)
	if err != nil {
		fatal(log, "CELLS", err.Error())
	}

	mux := http.NewServeMux()
	mux.Handle(cellrouter.SwitchPrefix, router)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	// /readyz reports each cell's own health, so a PSP or an operator can see
	// which cell is down. The router stays up when one cell is down: calls for
	// the other cells keep working.
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		out, allUp := map[string]string{}, true
		for _, c := range router.Cells() {
			cctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			req, _ := http.NewRequestWithContext(cctx, http.MethodGet, urls[c]+"/healthz", nil)
			resp, err := (&http.Client{Transport: tlsSetup.Transport()}).Do(req)
			cancel()
			state := "up"
			if err != nil || resp.StatusCode != 200 {
				state, allUp = "down", false
			}
			if resp != nil {
				resp.Body.Close()
			}
			out[strconv.Itoa(int(c))] = state
		}
		w.Header().Set("Content-Type", "application/json")
		if !allUp {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		json.NewEncoder(w).Encode(out)
	})

	srv := &http.Server{Addr: env("ROUTER_ADDR", ":8080"), Handler: tracer.Handler(mux), ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); srv.Shutdown(context.Background()) }()
	log.Info("cell router listening", "addr", srv.Addr, "cells", len(urls))
	err = tlsSetup.Serve(srv)
	closeTrace()
	if err != http.ErrServerClosed {
		fatal(log, "serve", err.Error())
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func fatal(log *slog.Logger, what, why string) {
	log.Error("bad configuration", "what", what, "why", why)
	os.Exit(1)
}

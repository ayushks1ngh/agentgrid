// Command agentd serves the agent plane's tools over MCP (ADR-021, ADR-026):
// read tools, and, when ADMIN_PROPOSE_TOKEN is set, tools that record a
// suggestion for a person to approve. It can also run the triage worker.
// HTTP by default (POST /mcp with the agent's bearer credential, and POST /ask
// when ANTHROPIC_API_KEY is set); with -stdio
// it serves one agent on stdin and stdout, taking the credential from
// AGENT_TOKEN. It reads the back office with a read-only token and has no
// other access to the system.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/ayushks1ngh/npci/core/secretenv"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"time"

	"github.com/ayushks1ngh/npci/adapters/anthropic"
	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/eval"
	"github.com/ayushks1ngh/npci/agent/mcp"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/runtime"
	"github.com/ayushks1ngh/npci/agent/tools"
	"github.com/ayushks1ngh/npci/agent/triage"
)

func main() {
	stdio := flag.Bool("stdio", false, "serve one agent on stdin and stdout")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	// A secret can come from NAME_FILE, as vaults and Kubernetes deliver them (ADR-078).
	if err := secretenv.Load("AGENT_TOKEN", "AGENT_SRE_TOKEN", "AGENT_ONBOARD_TOKEN", "ADMIN_PROPOSE_TOKEN", "ANTHROPIC_API_KEY"); err != nil {
		log.Error("bad configuration", "what", "secrets", "why", err.Error())
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	pol, err := policy.Load(need(log, "AGENT_POLICY_PATH", "the policy file listing agents and their tools"))
	if err != nil {
		fatal(log, "AGENT_POLICY_PATH", err.Error())
	}
	pol.KillFile = os.Getenv("AGENT_KILL_FILE")

	sink := audit.Sink(audit.NewLines(os.Stderr))
	if p := os.Getenv("AGENT_AUDIT_PATH"); p != "" {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			fatal(log, "AGENT_AUDIT_PATH", err.Error())
		}
		defer f.Close()
		sink = audit.NewLines(f)
	}

	console := tools.HTTPConsole{BaseURL: need(log, "CONSOLE_URL", "the back office address"), Token: need(log, "ADMIN_READ_TOKEN", "the console's read-only token")}
	reg := tools.NewRegistry()
	all := append(append(append(tools.Standard(console), tools.Incidents(console)...), tools.Onboarding(console)...), tools.ListProposals(console))
	if pt := os.Getenv("ADMIN_PROPOSE_TOKEN"); pt != "" {
		all = append(all, tools.Risk(console, tools.HTTPRiskTester{BaseURL: console.BaseURL, Token: pt})...)
	}
	if pt := os.Getenv("ADMIN_PROPOSE_TOKEN"); pt != "" {
		// The proposal token can submit a proposal and nothing else (ADR-026).
		all = append(all, tools.Proposing(tools.HTTPProposer{BaseURL: console.BaseURL, Token: pt})...)
		all = append(all, tools.SubmitSpecTool(tools.HTTPSpecSubmitter{BaseURL: console.BaseURL, Token: pt}))
	}
	for _, t := range all {
		if err := reg.Register(t); err != nil {
			fatal(log, "tools", err.Error())
		}
	}
	// Each proposal an agent makes is stamped with the configuration that made it
	// (model, standing instruction for its profile, the tools its policy lists),
	// so autonomy can rest on an evaluation of exactly that configuration
	// (ADR-030). The stamp comes from here, never from the model.
	modelID := "none"
	if os.Getenv("ANTHROPIC_API_KEY") != "" {
		modelID = env("ANTHROPIC_MODEL", anthropic.DefaultModel)
	}
	fingerprint := func(id policy.Identity) string {
		return eval.AgentFingerprint(modelID, id.Profile, pol.ToolsFor(id.ID), reg.List())
	}
	srv := &mcp.Server{Tools: reg, Policy: pol, Audit: sink, Instructions: triage.Instructions(), Fingerprinter: fingerprint}

	if *stdio {
		if err := srv.ServeStdio(ctx, os.Getenv("AGENT_TOKEN"), os.Stdin, os.Stdout); err != nil {
			fatal(log, "stdio", err.Error())
		}
		return
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", srv)
	if os.Getenv("ANTHROPIC_API_KEY") == "" {
		mux.HandleFunc("/ask", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "no model configured: set ANTHROPIC_API_KEY", http.StatusNotImplemented)
		})
	} else {
		m, err := anthropic.FromEnv()
		if err != nil {
			fatal(log, "ANTHROPIC_*", err.Error())
		}
		mux.Handle("/ask", &mcp.AskHandler{Server: srv, Model: m, MaxConcurrent: atoi(log, "AGENT_ASK_CONCURRENCY", 4)})
		log.Info("ask enabled", "model", env("ANTHROPIC_MODEL", anthropic.DefaultModel))
		if every := os.Getenv("AGENT_TRIAGE_INTERVAL"); every != "" {
			d, err := time.ParseDuration(every)
			if err != nil || d < time.Minute {
				fatal(log, "AGENT_TRIAGE_INTERVAL", "must be a duration of at least a minute, for example 10m")
			}
			if os.Getenv("ADMIN_PROPOSE_TOKEN") == "" {
				fatal(log, "AGENT_TRIAGE_INTERVAL", "triage needs ADMIN_PROPOSE_TOKEN, the credential that lets it submit proposals")
			}
			cred := need(log, "AGENT_TRIAGE_TOKEN", "the triage agent's own credential from the policy file")
			w := &triage.Worker{Console: console, Model: m, Cfg: triage.Config{MaxPerPass: atoi(log, "AGENT_TRIAGE_MAX_PER_PASS", 5)},
				NewCaller: func(ctx context.Context) (runtime.Caller, error) {
					id, err := pol.Authenticate(ctx, cred) // the kill switch applies here too
					if err != nil {
						return nil, err
					}
					return mcp.Session{S: srv, ID: id}, nil
				}}
			report := func(items []triage.Item, err error) {
				if err != nil {
					log.Warn("triage pass failed", "error", err.Error())
					return
				}
				for _, it := range items {
					log.Info("triaged", "kind", it.Kind, "id", it.ID, "proposed", it.Proposed, "error", fmt.Sprint(it.Err))
				}
			}
			go w.Loop(ctx, d, report)
			log.Info("triage on", "every", d.String())
			// The SRE worker (A3) is the same machinery for incidents, running as
			// its own agent with its own credential and tool list.
			if sre := os.Getenv("AGENT_SRE_TOKEN"); sre != "" {
				sw := &triage.Worker{Console: console, Model: m, Cfg: triage.Config{Only: []string{triage.KindIncident}, MaxPerPass: atoi(log, "AGENT_TRIAGE_MAX_PER_PASS", 5)},
					NewCaller: func(ctx context.Context) (runtime.Caller, error) {
						id, err := pol.Authenticate(ctx, sre)
						if err != nil {
							return nil, err
						}
						return mcp.Session{S: srv, ID: id}, nil
					}}
				go sw.Loop(ctx, d, report)
				log.Info("incident worker on", "every", d.String())
			}
			// The onboarding worker (A4): its own agent, its own credential.
			if onb := os.Getenv("AGENT_ONBOARD_TOKEN"); onb != "" {
				ow := &triage.Worker{Console: console, Model: m, Cfg: triage.Config{Only: []string{triage.KindOnboarding}, MaxPerPass: 2},
					NewCaller: func(ctx context.Context) (runtime.Caller, error) {
						id, err := pol.Authenticate(ctx, onb)
						if err != nil {
							return nil, err
						}
						return mcp.Session{S: srv, ID: id}, nil
					}}
				go ow.Loop(ctx, d, report)
				log.Info("onboarding worker on", "every", d.String())
			}
		}
	}
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	// /fingerprints says which configuration each agent is running, so an operator
	// can check that an evaluation report was run on the same one.
	mux.HandleFunc("/fingerprints", func(w http.ResponseWriter, _ *http.Request) {
		out := map[string]string{}
		for _, a := range pol.AgentIDs() {
			id, _ := pol.Identify(a)
			out[a] = fingerprint(id)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"model": modelID, "agents": out})
	})
	hs := &http.Server{Addr: env("AGENT_ADDR", ":8095"), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); hs.Shutdown(context.Background()) }()
	log.Info("agent tools listening", "addr", hs.Addr, "tools", len(reg.List()))
	if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fatal(log, "listen", err.Error())
	}
}

func need(log *slog.Logger, key, what string) string {
	v := os.Getenv(key)
	if v == "" {
		fatal(log, key, "must be set: "+what)
	}
	return v
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func atoi(log *slog.Logger, key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		fatal(log, key, "must be a positive number")
	}
	return n
}

func fatal(log *slog.Logger, key, msg string) {
	log.Error("cannot start", "setting", key, "problem", msg)
	os.Exit(1)
}

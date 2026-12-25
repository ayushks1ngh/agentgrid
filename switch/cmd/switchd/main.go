// Command switchd runs the switch for one cell: gateway, orchestrator,
// vpa-mapper, routing and risk-limits in one process with module boundaries
// (ADR-003). Storage is in memory unless POSTGRES_URL is set; events reach the
// bus through the outbox relay; the audit ledger is on when AUDIT_PATH is set.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/ayushks1ngh/npci/adapters/kafka"
	"github.com/ayushks1ngh/npci/adapters/temporal"
	"github.com/ayushks1ngh/npci/api/connectsign"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/core/audit"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/graceful"
	"github.com/ayushks1ngh/npci/core/idle"
	"github.com/ayushks1ngh/npci/core/metrics"
	"github.com/ayushks1ngh/npci/core/risk"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/workflow"
	"github.com/ayushks1ngh/npci/switch/collect"
	"github.com/ayushks1ngh/npci/switch/connectx"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/lite"
	"github.com/ayushks1ngh/npci/switch/mandate"
	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"github.com/ayushks1ngh/npci/switch/pgstore"
	"github.com/ayushks1ngh/npci/switch/replay"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	addr := env("SWITCH_ADDR", ":8080")
	cell, err := strconv.ParseUint(env("SWITCH_CELL", "1"), 10, 16)
	if err != nil {
		fatal(log, "SWITCH_CELL", err)
	}
	legTimeout, err := time.ParseDuration(env("SWITCH_LEG_TIMEOUT", "2s"))
	if err != nil {
		fatal(log, "SWITCH_LEG_TIMEOUT", err)
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()                           // background work goes on until the last request has finished
	reg := metrics.FromEnv(os.Getenv, log) // METRICS_ADDR; off when it is not set

	// How long a payment may stay unresolved before the switch tells a person,
	// and how many stuck payments one sweep resolves at once (ADR-020).
	giveUpAfter, err := time.ParseDuration(env("RECOVERY_GIVE_UP_AFTER", "15m"))
	if err != nil {
		fatal(log, "RECOVERY_GIVE_UP_AFTER", err)
	}
	resumeConcurrency, err := strconv.Atoi(env("SWITCH_RESUME_CONCURRENCY", "16"))
	if err != nil || resumeConcurrency <= 0 {
		fatal(log, "SWITCH_RESUME_CONCURRENCY", errors.New("must be a positive number"))
	}

	// POSTGRES_URL selects Postgres for payments, collects, mandates and, when
	// asked, the audit chain and the risk counters. It is connected first because
	// those can all live there.
	var pg *pgstore.Store
	if url := os.Getenv("POSTGRES_URL"); url != "" {
		// DB_CONNECT_TIMEOUT is how long to wait for the database to accept the
		// first connection. On a cold start it can take a while (image pulls, a
		// new volume); until it does the process waits instead of exiting.
		wait, err := time.ParseDuration(env("DB_CONNECT_TIMEOUT", "2m"))
		if err != nil {
			fatal(log, "DB_CONNECT_TIMEOUT", err)
		}
		pgstore.ConnectTimeout = wait
		if pg, err = pgstore.Connect(ctx, url); err != nil {
			fatal(log, "POSTGRES_URL", err)
		}
		defer pg.Close()
		pg.Metrics(reg)
	}

	// The hash-chained ledger records every message in and out, and payments are
	// refused while it cannot be written. AUDIT_PATH keeps the chain in a file on
	// this process's volume, which allows ONE replica. AUDIT_STORE=postgres keeps
	// it in the cell's database, so any number of replicas append to one chain.
	var ledger *audit.Ledger
	switch env("AUDIT_STORE", "file") {
	case "postgres":
		if pg == nil {
			fatal(log, "AUDIT_STORE", errors.New("postgres needs POSTGRES_URL"))
		}
		as := pg.Audit()
		defer as.Close()
		ledger = audit.New(as, nil)
	case "file":
		if path := os.Getenv("AUDIT_PATH"); path != "" {
			fs, err := audit.OpenFile(path)
			if err != nil {
				fatal(log, "AUDIT_PATH", err)
			}
			defer fs.Close()
			if fs.TornBytes > 0 {
				log.Warn("audit ledger: dropped a last record cut short by a crash (it was never acknowledged)", "bytes", fs.TornBytes)
			}
			ledger = audit.New(fs, nil)
		}
	default:
		fatal(log, "AUDIT_STORE", errors.New("must be file or postgres"))
	}

	// SIGN_* turns on message signing (ADR-023): calls from PSPs and the back
	// office are verified, and so is every reply from a bank or a PSP.
	signing, err := connectsign.FromEnv(ctx, log, env("SWITCH_ID", "switch-1"))
	if err != nil {
		fatal(log, "SIGN_*", err)
	}

	banks := directory.NewBanks()
	// SWITCH_BANKS=bank-a=http://bank-a:8081,bank-b=http://bank-b:8081
	for _, kv := range split(os.Getenv("SWITCH_BANKS")) {
		id, url, ok := strings.Cut(kv, "=")
		if !ok {
			fatal(log, "SWITCH_BANKS", nil)
		}
		var opts []connect.ClientOption
		if ledger != nil {
			opts = append(opts, connect.WithInterceptors(connectx.AuditClient(ledger, id)))
		}
		banks.Register(id, connectx.NewBankClient(signing.Client(id, ""), url, opts...))
	}
	vpas := directory.NewVPAs()
	// SWITCH_VPAS=alice@alpha=bank-a:acct-alice:Alice,bob@beta=bank-b:acct-bob:Bob
	for _, kv := range split(os.Getenv("SWITCH_VPAS")) {
		vpa, rest, ok := strings.Cut(kv, "=")
		parts := strings.SplitN(rest, ":", 3)
		if !ok || len(parts) != 3 {
			fatal(log, "SWITCH_VPAS", nil)
		}
		vpas.Register(vpa, orchestrator.Account{BankID: parts[0], AccountRef: parts[1], Name: parts[2]})
	}
	maxPer, _ := strconv.ParseInt(env("SWITCH_MAX_PER_TXN", "200000"), 10, 64)

	var (
		store  orchestrator.Store
		outbox orchestrator.Outbox
	)
	var (
		pgCollects *pgstore.CollectStore
		pgMandates *pgstore.MandateStore
	)
	if pg != nil {
		store, outbox = pg, pg
		pgCollects = pg.Collects()
		pgMandates = pg.Mandates()
	} else {
		ms := memstore.New()
		store, outbox = ms, ms
	}

	// SWITCH_ABANDON_AFTER: a transaction left mid-payment this long is one whose switch process died
	// (ADR-019). It must be well above the longest a payment can take, which is
	// several bank legs, or a slow but living payment would be taken over.
	abandonAfter, err := time.ParseDuration(env("SWITCH_ABANDON_AFTER", "30s"))
	if err != nil {
		fatal(log, "SWITCH_ABANDON_AFTER", err)
	}
	if abandonAfter < 6*legTimeout {
		fatal(log, "SWITCH_ABANDON_AFTER", fmt.Errorf("%s is too short for a leg timeout of %s: a slow payment would be taken over while it is still running; use at least %s", abandonAfter, legTimeout, 6*legTimeout))
	}
	resumeAge, err := time.ParseDuration(env("SWITCH_RESUME_MIN_AGE", "10s"))
	if err != nil {
		fatal(log, "SWITCH_RESUME_MIN_AGE", err)
	}
	// Once nothing has been written for some minutes and no payment is in doubt, background work
	// looks at the database only every SWITCH_IDLE_INTERVAL; the next write brings it back at once
	// (ADR-111). What a write by another replica leaves undone, if that replica dies, waits as long.
	restEvery, err := time.ParseDuration(env("SWITCH_IDLE_INTERVAL", "5s"))
	if err != nil || restEvery < 0 {
		fatal(log, "SWITCH_IDLE_INTERVAL", errors.New("want a duration such as 5s or 1h"))
	}
	var pace *idle.Pacer
	if pg != nil {
		// Longer than anything a sweep waits for before it acts, including a collect's approval (2 minutes).
		pace = idle.New(restEvery, max(3*time.Minute, 2*abandonAfter, 2*resumeAge))
		pg.Wrote = pace.Touch
	}

	// KAFKA_BROKERS selects Kafka; without it events stay on an in-process bus,
	// which is only useful for a single-process demo.
	var bus eventbus.Publisher = eventbus.NewMemory()
	if brokers := split(os.Getenv("KAFKA_BROKERS")); len(brokers) > 0 {
		kb, err := kafka.New(brokers)
		if err != nil {
			fatal(log, "KAFKA_BROKERS", err)
		}
		defer kb.Close()
		bus = kb
	}
	relayEvery, err := time.ParseDuration(env("SWITCH_RELAY_INTERVAL", "200ms"))
	if err != nil {
		fatal(log, "SWITCH_RELAY_INTERVAL", err)
	}
	// With Postgres, replicas share one outbox. A lock lets one relay at a time
	// publish, so each event goes out once instead of once per replica.
	relay := &orchestrator.Relay{Outbox: outbox, Bus: bus, Log: log, Pace: pace,
		Sent: reg.Counter("switch_events_relayed_total", "Events sent from the outbox to the bus.")}
	if pg != nil {
		relay.Lock = pg.RelayLock
	}
	go relay.Run(ctx, relayEvery)

	// RISK_RULES_PATH switches risk-limits to the versioned rule file, reloaded
	// while running. A bad file at startup is fatal; a bad file later is
	// rejected and the rules in force stay.
	var riskPort orchestrator.Risk = directory.Limits{MaxPerTxn: maxPer}
	if path := os.Getenv("RISK_RULES_PATH"); path != "" {
		rs, err := risk.LoadFile(path)
		if err != nil {
			fatal(log, "RISK_RULES_PATH", err)
		}
		engine := risk.NewEngine(rs, nil)
		// RISK_COUNTER=postgres counts a payer's attempts in the cell's database,
		// so every replica sees one count. The default keeps them in this process,
		// which is only right for one replica. If the count cannot be had in time,
		// RISK_COUNTER_ON_ERROR decides: decline (the default) or allow.
		switch env("RISK_COUNTER", "memory") {
		case "postgres":
			if pg == nil {
				fatal(log, "RISK_COUNTER", errors.New("postgres needs POSTGRES_URL"))
			}
			timeout, err := time.ParseDuration(env("RISK_COUNTER_TIMEOUT", "250ms"))
			if err != nil {
				fatal(log, "RISK_COUNTER_TIMEOUT", err)
			}
			policy := risk.DeclineOnCounterError
			switch env("RISK_COUNTER_ON_ERROR", "decline") {
			case "decline":
			case "allow":
				policy = risk.AllowOnCounterError
			default:
				fatal(log, "RISK_COUNTER_ON_ERROR", errors.New("must be decline or allow"))
			}
			counter := pg.RiskCounter()
			engine.WithCounter(counter, timeout, policy)
			go func() { // forget payers who stopped coming
				for pace.Wait(ctx, time.Minute) {
					keep := max(2*engine.MaxWindow(), time.Hour)
					if _, err := counter.Prune(ctx, time.Now().Add(-keep)); err != nil {
						log.Warn("prune risk attempts", "err", err.Error())
					}
				}
			}()
		case "memory":
		default:
			fatal(log, "RISK_COUNTER", errors.New("must be memory or postgres"))
		}
		reloadEvery, err := time.ParseDuration(env("RISK_RULES_RELOAD", "15s"))
		if err != nil {
			fatal(log, "RISK_RULES_RELOAD", err)
		}
		go engine.Watch(ctx, path, reloadEvery, func(version int, err error) {
			if err != nil {
				log.Warn("risk rules rejected; keeping current", "version", version, "err", err.Error())
				return
			}
			log.Info("risk rules loaded", "version", version)
		})
		log.Info("risk rules in force", "version", rs.Version)
		riskPort = directory.RuleRisk{Engine: engine}
	}

	// How much this process takes on before it refuses new payments (ADR-107).
	// 0 turns a limit off.
	limits := orchestrator.Limits{
		InFlight:     count(log, "SWITCH_MAX_IN_FLIGHT", 64),
		PerBank:      count(log, "SWITCH_MAX_IN_FLIGHT_PER_BANK", 0),
		BankFailures: count(log, "SWITCH_BANK_FAILURES", 20),
	}
	if limits.Wait, err = time.ParseDuration(env("SWITCH_BUSY_WAIT", "250ms")); err != nil || limits.Wait < 0 {
		fatal(log, "SWITCH_BUSY_WAIT", errors.New("want a duration such as 250ms, or 0s to refuse at once"))
	}
	if limits.BankCooldown, err = time.ParseDuration(env("SWITCH_BANK_COOLDOWN", "5s")); err != nil || limits.BankCooldown <= 0 {
		fatal(log, "SWITCH_BANK_COOLDOWN", errors.New("want a duration such as 5s"))
	}

	o := orchestrator.New(
		orchestrator.Config{ParticipantID: env("SWITCH_ID", "switch-1"), Cell: txnid.Cell(cell), LegTimeout: legTimeout,
			GiveUpAfter: giveUpAfter, ResumeConcurrency: resumeConcurrency, Limits: limits},
		vpas, banks, riskPort, store, nil)
	o.SetMetrics(reg)

	// Long-running recovery goes through the workflow engine (ADR-020).
	// WORKFLOW_ENGINE=local keeps each stuck payment's retry loop in this process;
	// =temporal keeps it in a Temporal server, so it survives a restart. Starting
	// one is best effort and the sweeper below keeps running in both modes, so the
	// engine being unavailable delays recovery and never loses a payment. Payments
	// nobody can resolve are reported on txn.attention for a person to look at.
	wfe, closeWF, err := temporal.FromEnv(ctx, os.Getenv, fmt.Sprintf("openupi-switch-%d", cell),
		workflow.RecoveryPolicy{GiveUpAfter: giveUpAfter})
	if err != nil {
		fatal(log, "WORKFLOW_ENGINE", err)
	}
	defer closeWF()
	o.SetRecovery(wfe)
	o.SetAttention(orchestrator.EventAttention{Bus: bus})
	go func() {
		err := wfe.Run(ctx, workflow.Handlers{
			ResumeTxn: o.ResolveOnce,
			GiveUpTxn: func(ctx context.Context, id, reason string) error {
				log.Warn("a payment could not be resolved; telling a person", "txn_id", id, "reason", reason)
				return o.RaiseAttention(ctx, id, reason)
			},
		})
		if err != nil && err != context.Canceled {
			log.Error("workflow worker stopped", "err", err.Error())
		}
	}()

	// Stuck transactions (DEEMED, failed capture, failed reversal) are retried
	// in the background. minAge keeps the sweeper off requests still in flight.
	resumeEvery, err := time.ParseDuration(env("SWITCH_RESUME_INTERVAL", "5s"))
	if err != nil {
		fatal(log, "SWITCH_RESUME_INTERVAL", err)
	}
	o.SetPace(pace)
	go o.RunResumer(ctx, resumeEvery, resumeAge, abandonAfter, 500, log)

	// Collect requests: SWITCH_PSPS maps a VPA handle to the PSP serving it
	// (alpha=psp-alpha,beta=psp-alpha) and SWITCH_PSP_URLS gives each PSP's
	// callback address (psp-alpha=http://psp-alpha:9000). Collects live in
	// Postgres when POSTGRES_URL is set, otherwise in memory.
	handles := collect.HandlePSPs{}
	for _, kv := range split(os.Getenv("SWITCH_PSPS")) {
		h, psp, ok := strings.Cut(kv, "=")
		if !ok {
			fatal(log, "SWITCH_PSPS", nil)
		}
		handles[h] = psp
	}
	pspURLs := map[string]string{}
	for _, kv := range split(os.Getenv("SWITCH_PSP_URLS")) {
		psp, url, ok := strings.Cut(kv, "=")
		if !ok {
			fatal(log, "SWITCH_PSP_URLS", nil)
		}
		pspURLs[psp] = url
	}
	var pspOpts []connect.ClientOption
	if ledger != nil {
		pspOpts = append(pspOpts, connect.WithInterceptors(connectx.AuditClient(ledger, "psp")))
	}
	var collectStore collect.Store = collect.NewMemory()
	if pgCollects != nil {
		collectStore = pgCollects
	}
	collectTTL, err := time.ParseDuration(env("SWITCH_COLLECT_TTL", "30m"))
	if err != nil {
		fatal(log, "SWITCH_COLLECT_TTL", err)
	}
	collects := collect.New(collect.Config{Cell: txnid.Cell(cell), ParticipantID: env("SWITCH_ID", "switch-1"), DefaultTTL: collectTTL},
		collectStore, vpas, o, connectx.NewPSPNotifier(signing.Client("", "psp"), pspURLs, pspOpts...), handles, nil, log)
	// Mandates share the PSP maps. The payer's bank holds and enforces each
	// mandate (ADR-016); the switch only moves requests along. Stored in
	// Postgres when POSTGRES_URL is set, otherwise in memory.
	var mandateStore mandate.Store = mandate.NewMemory()
	if pgMandates != nil {
		mandateStore = pgMandates
	}
	mandateRespond, err := time.ParseDuration(env("SWITCH_MANDATE_RESPOND_WITHIN", "24h"))
	if err != nil {
		fatal(log, "SWITCH_MANDATE_RESPOND_WITHIN", err)
	}
	mandates := mandate.New(mandate.Config{Cell: txnid.Cell(cell), ParticipantID: env("SWITCH_ID", "switch-1"), RespondWithin: mandateRespond},
		mandateStore, vpas, banks, o, connectx.NewPSPNotifier(signing.Client("", "psp"), pspURLs, pspOpts...), handles, nil, log)
	go func() {
		for pace.Wait(ctx, 5*time.Second) {
			if exp, again, err := collects.Sweep(ctx); err != nil {
				pace.Touch()
				log.Warn("collect sweep", "err", err.Error())
			} else if exp+again > 0 {
				pace.Touch() // a PSP still to be told is tried again soon
				log.Info("collect sweep", "expired", exp, "renotified", again)
			}
			if exp, again, err := mandates.Sweep(ctx); err != nil {
				pace.Touch()
				log.Warn("mandate sweep", "err", err.Error())
			} else if exp+again > 0 {
				pace.Touch()
				log.Info("mandate sweep", "expired", exp, "renotified", again)
			}
		}
	}()

	mux := http.NewServeMux()
	hopts := signing.HandlerOptions()
	if ledger != nil {
		hopts = append(hopts, connect.WithInterceptors(connectx.AuditServer(ledger)))
	}
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(connectx.SwitchHandlerWithLite(o, collects, mandates, lite.New(vpas, banks), log), hopts...))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	// REPLAY_TOKEN turns on /replay: past attempts with the addresses replaced
	// by keyed hashes (REPLAY_KEY), for testing proposed risk rules (ADR-029).
	// It reads the table the switch already keeps, behind its own token; the
	// payment path does not use it.
	if tok := os.Getenv("REPLAY_TOKEN"); tok != "" {
		src, ok := store.(replay.Source)
		key := os.Getenv("REPLAY_KEY")
		if !ok || len(key) < 16 {
			fatal(log, "REPLAY_KEY", errors.New("REPLAY_TOKEN needs a store that can replay and a REPLAY_KEY of at least 16 characters"))
		}
		mux.Handle("/replay", replay.Handler(src, tok, []byte(key)))
		log.Info("replay export on")
	}

	log.Info("switch listening", "addr", addr, "cell", cell)
	srv := &http.Server{Addr: addr, Handler: signing.Wrap(mux), ReadHeaderTimeout: 5 * time.Second}
	err = graceful.Serve(srv, signing.Serve)
	stop()
	signing.Close() // flush spans before fatal exits
	if err != nil {
		fatal(log, "serve", err)
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func count(log *slog.Logger, k string, def int) int {
	n, err := strconv.Atoi(env(k, strconv.Itoa(def)))
	if err != nil || n < 0 {
		fatal(log, k, errors.New("must be zero or a positive whole number"))
	}
	return n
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

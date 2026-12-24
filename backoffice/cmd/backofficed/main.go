// Command backofficed runs the back office: it follows the switch's events on
// Kafka and runs settlement, reconciliation, disputes, PSP notifications and
// the admin console. With POSTGRES_URL set, cycles, exceptions, disputes and
// the transaction events behind the projection are kept in Postgres; without it
// they are in memory and lost on restart, and so are notifications waiting for a
// retry: a PSP then learns those results by asking the switch.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"github.com/ayushks1ngh/npci/core/secretenv"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/adapters/kafka"
	"github.com/ayushks1ngh/npci/adapters/temporal"
	"github.com/ayushks1ngh/npci/api/connectsign"
	"github.com/ayushks1ngh/npci/backoffice/admin"
	"github.com/ayushks1ngh/npci/backoffice/autonomy"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/gatewayops"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"github.com/ayushks1ngh/npci/backoffice/onboarding"
	"github.com/ayushks1ngh/npci/backoffice/ops"
	"github.com/ayushks1ngh/npci/backoffice/pgstore"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/riskreview"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/backoffice/shoprecon"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/graceful"
	"github.com/ayushks1ngh/npci/core/metrics"
	"github.com/ayushks1ngh/npci/core/objectstore"
	"github.com/ayushks1ngh/npci/core/risk"
	"github.com/ayushks1ngh/npci/core/runbook"
	"github.com/ayushks1ngh/npci/core/workflow"
)

// logResumer stands in for a switch call that resumes one transaction. The
// switch already sweeps stuck transactions by itself, so this only records the
// request. There is no resume RPC yet.
type logResumer struct{ log *slog.Logger }

func (r logResumer) Resume(_ context.Context, id string) error {
	r.log.Info("resume requested; the switch's own sweeper will pick it up", "txn", id)
	return nil
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	// A secret can come from NAME_FILE, as vaults and Kubernetes deliver them (ADR-078).
	if err := secretenv.Load("POSTGRES_URL", "ADMIN_TOKEN", "ADMIN_READ_TOKEN", "ADMIN_PROPOSE_TOKEN", "BACKOFFICE_PSP_TOKEN", "GATEWAY_OPS_TOKEN", "REPLAY_TOKEN", "EVAL_SIGNING_KEY"); err != nil {
		log.Error("bad configuration", "what", "secrets", "why", err.Error())
		os.Exit(2)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	// ADMIN_USERS_FILE (ADR-031) gives each person a credential of their own and
	// turns the shared ADMIN_TOKEN off. Without it the console runs in the older
	// shared-token mode, where the acting name is only claimed.
	var users *admin.Users
	token := os.Getenv("ADMIN_TOKEN")
	if f := os.Getenv("ADMIN_USERS_FILE"); f != "" {
		u, err := admin.LoadUsers(f)
		if err != nil {
			fatal(log, "ADMIN_USERS_FILE", err.Error())
		}
		users, token = u, ""
	} else {
		if token == "" {
			fatal(log, "ADMIN_TOKEN", "must be set (or ADMIN_USERS_FILE); the console has no anonymous mode")
		}
		log.Warn("console in shared-token mode: acting names are claimed, not proved, so two-person rules are a convention; set ADMIN_USERS_FILE")
	}
	brokers := split(os.Getenv("KAFKA_BROKERS"))
	if len(brokers) == 0 {
		fatal(log, "KAFKA_BROKERS", "must be set; the back office reads the switch's events from Kafka")
	}
	bus, err := kafka.New(brokers)
	if err != nil {
		fatal(log, "KAFKA_BROKERS", err.Error())
	}
	defer bus.Close()
	// KAFKA_MAX_ATTEMPTS parks a message on its dead-letter topic after that many failed tries.
	// Unset, an ordinary error is retried for ever (only errors marked permanent are parked).
	bus.MaxAttempts = atoi(log, "KAFKA_MAX_ATTEMPTS", 0)

	banks := pairs(log, "BANK_URLS") // bank-a=http://bank-a:8081,...
	psps := pairs(log, "PSP_URLS")   // psp-alpha=http://psp-alpha:9000,...
	var bankIDs []string
	for id := range banks {
		bankIDs = append(bankIDs, id)
	}

	files := objectstore.Dir{Root: env("SETTLEMENT_DIR", "./settlement-files")}
	proj := reconciliation.NewProjection()
	var (
		exc     reconciliation.ExceptionStore = reconciliation.NewMemoryStore()
		cycles  settlement.Store              = settlement.NewMemory()
		dstore  dispute.Store                 = dispute.NewMemory()
		pstore  proposal.Store                = proposal.NewMemory()
		istore  incident.Store                = incident.NewMemory()
		ostore  onboarding.Store              = onboarding.NewMemory()
		astore  autonomy.Store                = autonomy.NewMemory()
		pgStore *pgstore.DB
	)
	if url := os.Getenv("POSTGRES_URL"); url != "" {
		// DB_CONNECT_TIMEOUT: how long to wait for the database on a cold start.
		wait, err := time.ParseDuration(env("DB_CONNECT_TIMEOUT", "2m"))
		if err != nil {
			fatal(log, "DB_CONNECT_TIMEOUT", err.Error())
		}
		pgstore.ConnectTimeout = wait
		if pgStore, err = pgstore.Connect(ctx, url); err != nil {
			fatal(log, "POSTGRES_URL", err.Error())
		}
		defer pgStore.Close()
		exc, cycles, dstore, pstore = pgStore.Exceptions(), pgStore.Settlement(), pgStore.Disputes(), pgStore.Proposals()
		istore, ostore = pgStore.Incidents(), pgStore.Onboarding()
		astore = pgStore.Autonomy()
		if err := proj.Restore(ctx, pgStore.TxnEvents()); err != nil {
			fatal(log, "POSTGRES_URL", "restoring transactions: "+err.Error())
		}
		log.Info("back office state in postgres")
	} else {
		log.Warn("POSTGRES_URL not set: cycles, exceptions and disputes are in memory and lost on restart")
	}
	engine := settlement.New(settlement.Config{CycleLength: duration(log, "SETTLEMENT_CYCLE", "4h")}, cycles, files, bus, nil)
	// SIGN_* turns on message signing (ADR-023): this service signs its
	// reconciliation requests to banks and its notifications to PSPs, and
	// verifies their replies.
	signing, err := connectsign.FromEnv(ctx, log, env("BACKOFFICE_ID", "backoffice"))
	if err != nil {
		fatal(log, "SIGN_*", err.Error())
	}
	defer signing.Close()
	hub := notify.New(notify.Config{ParticipantID: signing.ID("")}, notify.NewConnectDeliverer(signing.Client("", "psp"), psps), bus, nil)
	if pgStore != nil {
		if err := hub.Restore(ctx, pgStore.Notifications()); err != nil {
			fatal(log, "POSTGRES_URL", "restoring notifications: "+err.Error())
		}
		if n := hub.Pending(); n > 0 {
			log.Info("notifications waiting from before the restart", "n", n)
		}
	}
	instrument(metrics.FromEnv(os.Getenv, log), proj, hub, exc, dstore, istore, pstore, cycles) // METRICS_ADDR
	reporter := reconciliation.NewConnectReporter(signing.Client("", "bank"), banks)
	reporter.ParticipantID = signing.ID("")
	recon := reconciliation.New(reconciliation.Config{Banks: bankIDs, Grace: duration(log, "RECON_GRACE", "1h")},
		proj, reporter, exc, logResumer{log}, nil)
	disputes := dispute.New(dispute.Config{
		InvestigateWithin: duration(log, "DISPUTE_INVESTIGATE_WITHIN", "48h"),
		RefundWithin:      duration(log, "DISPUTE_REFUND_WITHIN", "120h"),
	}, dstore, proj, exc, bus, nil)

	// Consumers: each is its own group, so each reads every event. The projection's group with a
	// store is a new name (ADR-105): on the first start with one it reads all Kafka still has.
	projGroup := "reconciliation"
	if pgStore != nil {
		projGroup = "reconciliation-stored"
	}
	go run(log, "settlement", func() error { return engine.Subscribe(ctx, bus) })
	go run(log, "projection", func() error {
		return bus.Subscribe(ctx, eventbus.TopicTxnEvents, projGroup, eventbus.Traced(signing.Tracer, "txn.events reconciliation", proj.Handle))
	})
	go run(log, "notify", func() error {
		return bus.Subscribe(ctx, eventbus.TopicTxnEvents, "notify", eventbus.Traced(signing.Tracer, "txn.events notify", hub.HandleTxnEvent))
	})
	go hub.Run(ctx, time.Second)

	// Long-running work goes through the workflow engine (ADR-020): the periodic
	// jobs, and one timer per dispute. WORKFLOW_ENGINE=local keeps them in this
	// process; =temporal keeps them in a Temporal server, so they survive a
	// restart. Either way the jobs below are idempotent.
	wfe, closeWF, err := temporal.FromEnv(ctx, os.Getenv, "openupi-backoffice", workflow.RecoveryPolicy{})
	if err != nil {
		fatal(log, "WORKFLOW_ENGINE", err.Error())
	}
	defer closeWF()
	jobs := map[string]func(ctx context.Context) error{
		"close-cycles": func(ctx context.Context) error {
			closed, err := engine.CloseDue(ctx)
			if err == nil && len(closed) > 0 {
				log.Info("cycles closed", "n", len(closed))
			}
			return err
		},
		"reconcile": func(ctx context.Context) error {
			to := time.Now()
			s, err := recon.Run(ctx, to.Add(-24*time.Hour), to)
			if err == nil {
				log.Info("reconciled", "checked", s.Checked, "exceptions", s.Exceptions, "cleared", s.Cleared)
			}
			return err
		},
		"dispute-sla-sweep": func(ctx context.Context) error {
			esc, err := disputes.CheckSLAs(ctx)
			if err == nil && len(esc) > 0 {
				log.Warn("disputes escalated by the sweep", "n", len(esc))
			}
			return err
		},
	}
	go func() {
		err := wfe.Run(ctx, workflow.Handlers{
			EscalateDispute: func(ctx context.Context, id string) error {
				done, err := disputes.Escalate(ctx, id)
				if done {
					log.Warn("dispute escalated", "dispute", id)
				}
				return err
			},
			Job: func(ctx context.Context, name string) error {
				f, ok := jobs[name]
				if !ok {
					return fmt.Errorf("unknown job %q", name)
				}
				if err := f(ctx); err != nil {
					log.Warn("job failed", "job", name, "err", err.Error())
					return err
				}
				return nil
			},
		})
		if err != nil && err != context.Canceled {
			log.Error("workflow worker stopped", "err", err.Error())
		}
	}()
	disputes.SetWatcher(wfe, func(id string, err error) { log.Warn("dispute timer", "dispute", id, "err", err.Error()) })
	if n, err := disputes.Rearm(ctx); err != nil {
		log.Warn("re-arming dispute timers", "err", err.Error())
	} else if n > 0 {
		log.Info("dispute timers armed", "n", n)
	}
	for name, every := range map[string]time.Duration{
		"close-cycles":      duration(log, "SETTLEMENT_CHECK", "1m"),
		"reconcile":         duration(log, "RECON_INTERVAL", "10m"),
		"dispute-sla-sweep": duration(log, "DISPUTE_SWEEP", "5m"), // the safety net: timers do the work
	} {
		if err := wfe.Every(ctx, name, every); err != nil {
			fatal(log, "schedule "+name, err.Error())
		}
	}
	// Payments the switch could not resolve, as exceptions for a person.
	go run(log, "attention", func() error {
		return bus.Subscribe(ctx, eventbus.TopicTxnAttention, "attention", eventbus.Traced(signing.Tracer, "txn.attention", recon.HandleAttention))
	})

	// Incidents and runbooks (ADR-027). The monitor measures and opens incidents
	// by thresholds; a runbook is a reviewed file of steps from a closed set; an
	// agent may suggest one and a person approves it (two people if it restarts
	// anything). MONITOR_INTERVAL turns the monitor on; RUNBOOKS_PATH turns on
	// running runbooks. With neither, none of this exists.
	incidents := incident.NewService(istore, nil)
	var catalogue *runbook.Catalogue
	if p := os.Getenv("RUNBOOKS_PATH"); p != "" {
		var err error
		if catalogue, err = runbook.Load(p, incident.Kinds()); err != nil {
			fatal(log, "RUNBOOKS_PATH", err.Error())
		}
		log.Info("runbooks loaded", "runbooks", len(catalogue.Runbooks))
	}
	monitor := incident.NewMonitor(incident.Config{DeemedMin: atoi(log, "INCIDENT_DEEMED_MIN", 5), ExceptionsMin: atoi(log, "INCIDENT_EXCEPTIONS_MIN", 25)}, istore, nil)
	collector := &ops.Collector{Proj: proj, Exceptions: exc, NotifyDead: func() int { return len(hub.DeadLetters()) },
		DeemedAfter: duration(log, "INCIDENT_DEEMED_AFTER", "10m")}
	if h := os.Getenv("HEALTH_URLS"); h != "" { // name=url,name=url
		targets := map[string]string{}
		for _, kv := range strings.Split(h, ",") {
			if n, u, ok := strings.Cut(strings.TrimSpace(kv), "="); ok && n != "" && u != "" {
				targets[n] = u
			}
		}
		prober := ops.HTTPProber{Targets: targets}
		if ca := os.Getenv("TLS_CA_FILE"); ca != "" { // health checks of TLS services trust the internal CA
			pem, err := os.ReadFile(ca)
			pool := x509.NewCertPool()
			if err != nil || !pool.AppendCertsFromPEM(pem) {
				fatal(log, "TLS_CA_FILE", "cannot read the CA for health checks")
			}
			prober.Client = &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
		}
		collector.Prober = prober
	}
	if every := os.Getenv("MONITOR_INTERVAL"); every != "" {
		d, err := time.ParseDuration(every)
		if err != nil || d < time.Second {
			fatal(log, "MONITOR_INTERVAL", "must be a duration of at least a second, for example 30s")
		}
		go ops.Loop(ctx, d, collector, monitor, func(opened []incident.Incident, err error) {
			if err != nil {
				log.Warn("monitor pass failed", "error", err.Error())
			}
			for _, i := range opened {
				log.Warn("incident opened", "id", i.ID, "kind", string(i.Kind), "subject", i.Subject, "summary", i.Summary)
			}
		})
		log.Info("incident monitor on", "every", d.String())
	}
	// Risk rule review and publication (ADR-029): proposed rules are tested on
	// the switches' replayed history (pseudonymised), and an approved change is
	// written as the next version of the rules file with the old one archived.
	var (
		riskReviewer  *riskreview.Reviewer
		riskPublisher *riskreview.Publisher
	)
	if rules, urls := os.Getenv("RISK_RULES_PATH"), os.Getenv("RISK_REPLAY_URLS"); rules != "" && urls != "" {
		var list []string
		for _, u := range strings.Split(urls, ",") {
			if u = strings.TrimSpace(u); u != "" {
				list = append(list, u)
			}
		}
		g := risk.DefaultGuard()
		g.MinSamples = atoi(log, "RISK_GUARD_MIN_SAMPLES", g.MinSamples)
		if v := os.Getenv("RISK_GUARD_MAX_PCT"); v != "" {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || f < 0 || f > 100 {
				fatal(log, "RISK_GUARD_MAX_PCT", "must be a percentage from 0 to 100")
			}
			g.MaxNewlyDeclinedSucceededPct = f
		}
		riskReviewer = &riskreview.Reviewer{RulesPath: rules, Guard: g, Replay: riskreview.HTTPReplay{URLs: list, Token: os.Getenv("REPLAY_TOKEN"),
			Window: duration(log, "RISK_REPLAY_WINDOW", "24h")}}
		if hist := os.Getenv("RISK_HISTORY_DIR"); hist != "" {
			riskPublisher = &riskreview.Publisher{Path: rules, HistoryDir: hist}
		}
		log.Info("risk rule review on", "switches", len(list), "publishing", riskPublisher != nil)
	}

	proposals := proposal.New(proposal.Config{}, pstore, disputes, exc, nil)
	if riskReviewer != nil && riskPublisher != nil {
		proposals.WithRisk(riskreview.ForProposals{R: riskReviewer, P: riskPublisher})
	}
	if catalogue != nil {
		var restarter ops.Restarter
		switch {
		case os.Getenv("RESTART_KUBE_API") == "in-cluster":
			// The pod's own service account, limited by its Role to patching the named
			// deployments; no kubectl in the image.
			k, err := ops.InCluster(os.Getenv("RESTART_KUBE_NAMESPACE"))
			if err != nil {
				fatal(log, "RESTART_KUBE_API", err.Error())
			}
			restarter = k
			log.Info("restarts through the Kubernetes API", "namespace", k.Namespace)
		case os.Getenv("RESTART_KUBECTL_NAMESPACE") != "":
			restarter = ops.Kubectl{Namespace: os.Getenv("RESTART_KUBECTL_NAMESPACE"), Context: os.Getenv("RESTART_KUBECTL_CONTEXT")}
		}
		proposals.WithRunbooks(incidents, catalogue, &ops.Runner{Recon: recon, Incidents: incidents, Monitor: monitor,
			Collector: collector, Restarter: restarter, Catalogue: catalogue})
	}

	// Bank onboarding (ADR-028). ONBOARD_OUT_DIR turns it on: approved packages
	// are written there for the deployment pipeline, and nothing is registered
	// live. ONBOARD_SANDBOX_HOSTS lists the only hosts a request's sandbox may be
	// at; a sandbox credential is read from the environment variable the request
	// names, and only names starting ONBOARD_SANDBOX_ are ever read.
	var onboardingSvc *onboarding.Service
	if outDir := os.Getenv("ONBOARD_OUT_DIR"); outDir != "" {
		hosts := map[string]bool{}
		for _, h := range strings.Split(os.Getenv("ONBOARD_SANDBOX_HOSTS"), ",") {
			if h = strings.TrimSpace(h); h != "" {
				hosts[h] = true
			}
		}
		onboardingSvc = onboarding.New(onboarding.Config{
			AllowSandbox: func(h string) bool { return hosts[h] },
			Secret:       func(name string) (string, bool) { v := os.Getenv(name); return v, v != "" },
			OutDir:       outDir,
		}, ostore, nil)
		log.Info("bank onboarding on", "out", outDir, "sandbox hosts", len(hosts))
	}

	// Autonomy (ADR-030): which agent capabilities may approve their own narrow
	// class of proposals. AUTONOMY_INTERVAL turns the controller and its page on;
	// without it every proposal waits for a person, as before. The gate and the
	// caps default to demanding values; the AUTONOMY_* settings below only
	// change them. AUTONOMY_HALT_FILE, if it exists, stops all autonomous approval.
	var autonomyCtl *autonomy.Controller
	if every := os.Getenv("AUTONOMY_INTERVAL"); every != "" {
		d, err := time.ParseDuration(every)
		if err != nil || d < time.Second {
			fatal(log, "AUTONOMY_INTERVAL", "must be a duration of at least a second, for example 30s")
		}
		gate, caps := autonomy.DefaultGate(), autonomy.DefaultCaps()
		gate.MinDecided = atoi(log, "AUTONOMY_MIN_DECIDED", gate.MinDecided)
		gate.MinEvalCases = atoi(log, "AUTONOMY_MIN_EVAL_CASES", gate.MinEvalCases)
		caps.PerHour = atoi(log, "AUTONOMY_PER_HOUR", caps.PerHour)
		caps.PerDay = atoi(log, "AUTONOMY_PER_DAY", caps.PerDay)
		caps.MaxRejectAmount = int64(atoi(log, "AUTONOMY_MAX_REJECT_AMOUNT", int(caps.MaxRejectAmount)))
		caps.MinAge = duration(log, "AUTONOMY_MIN_AGE", "1m")
		halt := os.Getenv("AUTONOMY_HALT_FILE")
		autonomyCtl = &autonomy.Controller{EvalKey: []byte(os.Getenv("EVAL_SIGNING_KEY")), Store: astore, Proposals: proposals, Disputes: disputes, Incidents: incidents, Gate: gate, Caps: caps,
			Halt: func() bool {
				if halt == "" {
					return false
				}
				_, err := os.Stat(halt)
				return err == nil
			}}
		if catalogue != nil {
			autonomyCtl.Catalogue = catalogue
		}
		go autonomyCtl.Run(ctx, d, func(r autonomy.PassResult, err error) {
			if err != nil {
				log.Warn("autonomy pass failed", "error", err.Error())
				return
			}
			for _, id := range r.Approved {
				log.Info("approved autonomously", "proposal", id)
			}
			for cap, why := range r.Demoted {
				log.Warn("capability demoted", "capability", cap, "why", why)
			}
		})
		log.Info("autonomy control on", "every", d.String())
	}

	console := &admin.Console{Users: users, Token: token, Proj: proj, Exceptions: exc, Recon: recon, Disputes: disputes, Autonomy: autonomyCtl,
		Incidents: incidents, Runbooks: catalogue, Onboarding: onboardingSvc, RiskReview: riskReviewer, RiskPublisher: riskPublisher,
		Settle: engine, Cycles: cycles, Notify: hub, RulesPath: os.Getenv("RISK_RULES_PATH"),
		ReadToken: os.Getenv("ADMIN_READ_TOKEN"),
		// ADMIN_PROPOSE_TOKEN is the credential agentd uses to submit proposals; it
		// can do that and nothing else (ADR-026). Unset, no agent can propose, but
		// people can still read the (empty) list.
		ProposeToken: os.Getenv("ADMIN_PROPOSE_TOKEN"),
		// BACKOFFICE_PSP_TOKEN lets PSPs read disputes about their shops and add evidence (ADR-054).
		PSPToken:  os.Getenv("BACKOFFICE_PSP_TOKEN"),
		Proposals: proposals}
	// GATEWAY_OPS_TOKEN turns on the Shops page: the back office reads each PSP's merchant-gateway
	// summary (PSP_URLS) with this token. Unset, the page says it is off.
	if tok := os.Getenv("GATEWAY_OPS_TOKEN"); tok != "" {
		src := &gatewayops.Source{HTTP: signing.Client("", "psp"), PSPs: psps, Token: tok}
		console.Gateway = src
		// ADR-035: the shops' orders against the switch's events and settlement. It raises exceptions and
		// moves no money. SHOPRECON_INTERVAL (default 5m) sets how often it runs by itself; "off" leaves it
		// to the console's button.
		sr := &shoprecon.Reconciler{Orders: src, Switch: proj, Settle: cycles, Store: exc}
		console.ShopRecon = sr
		if iv := env("SHOPRECON_INTERVAL", "5m"); iv != "off" {
			d := duration(log, "SHOPRECON_INTERVAL", "5m")
			go func() {
				t := time.NewTicker(d)
				defer t.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-t.C:
						if sum, err := sr.Run(ctx); err != nil {
							log.Warn("shop reconciliation", "err", err.Error())
						} else if sum.Raised+sum.Cleared > 0 || len(sum.Unreadable) > 0 {
							log.Info("shop reconciliation", "orders", sum.Orders, "raised", sum.Raised, "cleared", sum.Cleared, "unreadable", sum.Unreadable)
						}
					}
				}
			}()
		}
	}
	srv := &http.Server{Addr: env("BACKOFFICE_ADDR", ":8090"), Handler: console.Handler(), ReadHeaderTimeout: 5 * time.Second}
	log.Info("back office listening", "addr", srv.Addr)
	err = graceful.Serve(srv, graceful.Plain)
	stop() // the consumers; an event not finished yet comes again
	if err != nil {
		fatal(log, "serve", err.Error())
	}
}

func run(log *slog.Logger, what string, f func() error) {
	if err := f(); err != nil && err != context.Canceled {
		log.Error("consumer stopped", "what", what, "err", err.Error())
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func duration(log *slog.Logger, k, def string) time.Duration {
	d, err := time.ParseDuration(env(k, def))
	if err != nil {
		fatal(log, k, err.Error())
	}
	return d
}

func split(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func pairs(log *slog.Logger, k string) map[string]string {
	out := map[string]string{}
	for _, kv := range split(os.Getenv(k)) {
		id, url, ok := strings.Cut(kv, "=")
		if !ok {
			fatal(log, k, "want id=url,id=url")
		}
		out[id] = url
	}
	return out
}

func fatal(log *slog.Logger, what, msg string) {
	log.Error("fatal", "what", what, "err", msg)
	os.Exit(1)
}

func atoi(log *slog.Logger, k string, def int) int {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		fatal(log, k, "must be a positive number")
	}
	return n
}

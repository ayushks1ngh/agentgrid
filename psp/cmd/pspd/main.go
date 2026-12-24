// Command pspd runs a demo PSP: a payer web page, a small JSON API, and the
// callback service the switch's notification hub delivers status to.
//
//	PSP_ID=psp-alpha SWITCH_URL=http://switch:8080 PSP_USERS='alice@alpha=Alice,bob@beta=Bob' pspd
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/ayushks1ngh/npci/core/secretenv"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/adapters/openai"
	"github.com/ayushks1ngh/npci/api/connectsign"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/core/metrics"
	"github.com/ayushks1ngh/npci/psp/app"
	"github.com/ayushks1ngh/npci/psp/authn"
	"github.com/ayushks1ngh/npci/psp/pgauth"
	"github.com/ayushks1ngh/npci/psp/pgorders"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	// A secret can come from NAME_FILE, as vaults and Kubernetes deliver them (ADR-078).
	if err := secretenv.Load("AUTH_KEY", "AUTH_POSTGRES_URL", "GATEWAY_POSTGRES_URL", "GATEWAY_OPS_TOKEN", "GATEWAY_NOTIFIER_TOKEN", "GATEWAY_NOTIFIER_SECRET", "BACKOFFICE_PSP_TOKEN", "GOOGLE_CLIENT_SECRET", "SMTP_PASSWORD", "TWILIO_AUTH_TOKEN"); err != nil {
		log.Error("bad configuration", "what", "secrets", "why", err.Error())
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	cell, err := strconv.ParseUint(env("SWITCH_CELL", "1"), 10, 16)
	if err != nil {
		fatal(log, "SWITCH_CELL", err.Error())
	}
	// SWITCH_CELLS=1,2 spreads new transactions over several cells (behind a
	// cell router); it overrides SWITCH_CELL.
	var cells []uint
	for _, c := range strings.Split(os.Getenv("SWITCH_CELLS"), ",") {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		n, err := strconv.ParseUint(c, 10, 16)
		if err != nil {
			fatal(log, "SWITCH_CELLS", err.Error())
		}
		cells = append(cells, uint(n))
	}
	timeout, err := time.ParseDuration(env("PSP_TIMEOUT", "10s"))
	if err != nil {
		fatal(log, "PSP_TIMEOUT", err.Error())
	}
	var users []app.User
	for _, kv := range strings.Split(os.Getenv("PSP_USERS"), ",") { // alice@alpha=Alice,bob@beta=Bob
		if kv = strings.TrimSpace(kv); kv == "" {
			continue
		}
		vpa, name, ok := strings.Cut(kv, "=")
		if !ok {
			fatal(log, "PSP_USERS", "want vpa=name pairs")
		}
		users = append(users, app.User{VPA: vpa, Name: name})
	}

	// SIGN_* turns on message signing (ADR-023). The switch (or the router in
	// front of it) answers with a signature of a switch key; the switch signs its callbacks.
	signing, err := connectsign.FromEnv(ctx, log, env("PSP_ID", "psp-alpha"))
	if err != nil {
		fatal(log, "SIGN_*", err.Error())
	}
	sw := openupiv1connect.NewSwitchServiceClient(signing.Client("", "switch"), env("SWITCH_URL", "http://localhost:8080"))
	// MERCHANTS_FILE turns on the merchant gateway (ADR-032): a JSON list of
	// {id, name, vpa, keySha256, webhookUrl, webhookSecret}. Without it no shop is served.
	gwc := app.GatewayConfig{OpsToken: os.Getenv("GATEWAY_OPS_TOKEN"), OTPRequired: os.Getenv("GATEWAY_OTP_REQUIRED") == "true", PublicURL: os.Getenv("GATEWAY_PUBLIC_URL"),
		DNS: net.DefaultResolver} // shops' custom domains are checked against real DNS (ADR-066)
	if f := os.Getenv("MERCHANTS_FILE"); f != "" {
		raw, err := os.ReadFile(f)
		if err == nil {
			err = json.Unmarshal(raw, &gwc.Merchants)
		}
		if err != nil {
			fatal(log, "MERCHANTS_FILE", err.Error())
		}
		if err := app.ValidateMerchants(gwc.Merchants); err != nil {
			fatal(log, "MERCHANTS_FILE", err.Error())
		}
	}
	switch os.Getenv("GATEWAY_NOTIFIER") {
	case "", "none":
	case "log": // development only: prints the one-time code to the log
		gwc.Notifier = app.LogNotifier{Log: log}
	case "http": // a bridge service of the operator's own posts to the real provider (docs/GATEWAY.md)
		n, err := app.NewHTTPNotifier(os.Getenv("GATEWAY_NOTIFIER_URL"), os.Getenv("GATEWAY_NOTIFIER_TOKEN"), os.Getenv("GATEWAY_NOTIFIER_SECRET"), os.Getenv("GATEWAY_NOTIFIER_INSECURE") == "true")
		if err != nil {
			fatal(log, "GATEWAY_NOTIFIER_URL", err.Error())
		}
		gwc.Notifier = n
	case "twilio": // WhatsApp through Twilio's API (ADR-081)
		n, err := app.NewTwilioNotifier(os.Getenv("TWILIO_ACCOUNT_SID"), os.Getenv("TWILIO_AUTH_TOKEN"), os.Getenv("TWILIO_WHATSAPP_FROM"))
		if err != nil {
			fatal(log, "GATEWAY_NOTIFIER=twilio", err.Error())
		}
		gwc.Notifier = n
	default:
		fatal(log, "GATEWAY_NOTIFIER", "want none, log, http or twilio")
	}
	// GATEWAY_POSTGRES_URL keeps orders, phone-code limits and queued webhooks across restarts.
	// Without it they live in memory only. One PSP process may use a database at a time.
	var orders *pgorders.Store
	if url := os.Getenv("GATEWAY_POSTGRES_URL"); url != "" {
		st, err := pgorders.Connect(ctx, url, time.Minute)
		if err != nil {
			fatal(log, "GATEWAY_POSTGRES_URL", err.Error())
		}
		defer st.Close()
		gwc.Store, orders = st, st
	}
	// Sign-in for the shop console: a password, then an authenticator code (docs/GATEWAY.md). Accounts
	// live in AUTH_FILE (mode 0600) when set, else in memory; authenticator secrets are sealed with
	// AUTH_KEY (64 hex digits). Without AUTH_KEY a random one is made for this run, so accounts made
	// against it cannot be read after a restart: set both for anything longer than a trial.
	var a *app.App // set below; the sign-in check reads the live keys, so a rotated key works
	// Accounts and sessions go to Postgres with AUTH_POSTGRES_URL, or the gateway's database when AUTH_KEY is also set,
	// so several PSP replicas accept one sign-in (ADR-044).
	authPG := os.Getenv("AUTH_POSTGRES_URL")
	if authPG == "" && os.Getenv("AUTH_KEY") != "" { // without a key, saved accounts could not be read after a restart
		authPG = os.Getenv("GATEWAY_POSTGRES_URL")
	}
	if len(gwc.Merchants) > 0 {
		key := make([]byte, 32)
		if h := os.Getenv("AUTH_KEY"); h != "" {
			k, err := hex.DecodeString(h)
			if err != nil || len(k) != 32 {
				fatal(log, "AUTH_KEY", "want 64 hex digits (openssl rand -hex 32)")
			}
			key = k
		} else {
			if _, err := rand.Read(key); err != nil {
				fatal(log, "AUTH_KEY", err.Error())
			}
			if os.Getenv("AUTH_FILE") != "" || authPG != "" {
				fatal(log, "AUTH_KEY", "is required with AUTH_FILE or a database, or the saved accounts could not be read after a restart")
			}
			log.Warn("AUTH_KEY is not set: console accounts last only until this process stops")
		}
		var st authn.Store = authn.NewMemStore()
		var sessions authn.SessionStore
		if authPG != "" {
			if os.Getenv("AUTH_FILE") != "" {
				fatal(log, "AUTH_FILE", "set AUTH_FILE or a database for accounts, not both")
			}
			pg, err := pgauth.Connect(ctx, authPG, time.Minute)
			if err != nil {
				fatal(log, "AUTH_POSTGRES_URL", err.Error())
			}
			defer pg.Close()
			st, sessions = pg, pg
		} else if f := os.Getenv("AUTH_FILE"); f != "" {
			fs, err := authn.OpenFileStore(f)
			if err != nil {
				fatal(log, "AUTH_FILE", err.Error())
			}
			st = fs
		}
		pub := os.Getenv("GATEWAY_PUBLIC_URL")
		ac := authn.Config{Issuer: env("AUTH_ISSUER", "Agentgrid"), Key: key, SecureCookie: strings.HasPrefix(pub, "https://") || os.Getenv("AUTH_COOKIE_SECURE") == "true",
			ShopOK: func(id, apiKey string) bool { return a != nil && a.ShopKeyMatches(id, apiKey) }, Sessions: sessions}
		if os.Getenv("GATEWAY_SELF_SERVE") != "false" { // sign-up without a shop id and key makes a sandbox shop (ADR-096)
			ac.NewShop = func(email string) (string, error) {
				if a == nil {
					return "", errors.New("shops cannot be made yet; try again in a moment")
				}
				return a.CreateSandboxShop(email)
			}
			ac.NameShop = func(id, name string) error {
				if a == nil {
					return nil
				}
				return a.NameShop(id, name)
			}
		}
		// MAIL turns on email verification and password reset (ADR-045): none, log (development: prints the
		// links) or smtp (any provider: SMTP_HOST, SMTP_PORT, SMTP_USER, SMTP_PASSWORD, MAIL_FROM). Links point at GATEWAY_PUBLIC_URL.
		switch env("MAIL", "none") {
		case "none":
		case "log":
			ac.Mailer = authn.LogMailer{Log: log}
		case "smtp":
			port, _ := strconv.Atoi(env("SMTP_PORT", "587"))
			m, err := authn.NewSMTPMailer(os.Getenv("SMTP_HOST"), port, os.Getenv("SMTP_USER"), os.Getenv("SMTP_PASSWORD"), os.Getenv("MAIL_FROM"), os.Getenv("SMTP_INSECURE") == "true")
			if err != nil {
				fatal(log, "SMTP_HOST", err.Error())
			}
			ac.Mailer = m
		default:
			fatal(log, "MAIL", "want none, log or smtp")
		}
		ac.BaseURL = strings.TrimRight(pub, "/")
		gwc.Mailer = ac.Mailer // invoice reminders use the same mail
		if ac.Mailer != nil && ac.BaseURL == "" {
			fatal(log, "MAIL", "needs GATEWAY_PUBLIC_URL, which the links in emails point to")
		}
		// AUTH_AUDIT_FILE appends every sign-in event as a JSON line (mode 0600); without it they are kept in memory.
		if f := os.Getenv("AUTH_AUDIT_FILE"); f != "" {
			au, err := authn.OpenAuditFile(f)
			if err != nil {
				fatal(log, "AUTH_AUDIT_FILE", err.Error())
			}
			ac.Audit = au
		}
		// Passkeys (ADR-042) need the exact origin people open the site at: GATEWAY_PUBLIC_URL, or AUTH_ORIGIN.
		if o := env("AUTH_ORIGIN", pub); o != "" {
			u, err := url.Parse(o)
			if err != nil || u.Host == "" || (u.Scheme != "https" && u.Hostname() != "localhost") {
				fatal(log, "AUTH_ORIGIN", "passkeys need https, or http://localhost (browsers allow nothing else)")
			}
			ac.Origin, ac.RPID = u.Scheme+"://"+u.Host, env("AUTH_RP_ID", u.Hostname())
		}
		// Google sign-in (ADR-040) is on when GOOGLE_CLIENT_ID is set; the authenticator code is still asked.
		if id := os.Getenv("GOOGLE_CLIENT_ID"); id != "" {
			g, err := authn.NewGoogle(id, os.Getenv("GOOGLE_CLIENT_SECRET"), os.Getenv("GOOGLE_REDIRECT_URL"))
			if err != nil {
				fatal(log, "GOOGLE_CLIENT_ID", err.Error())
			}
			ac.Google = g
		}
		svc, err := authn.New(ac, st)
		if err != nil {
			fatal(log, "AUTH_KEY", err.Error())
		}
		gwc.Auth = svc
	}
	// BACKOFFICE_URL and BACKOFFICE_PSP_TOKEN let shops see disputes about their payments and add evidence (ADR-054).
	if u := os.Getenv("BACKOFFICE_URL"); u != "" && os.Getenv("BACKOFFICE_PSP_TOKEN") != "" {
		gwc.Disputes = app.BackofficeDisputes{URL: u, Token: os.Getenv("BACKOFFICE_PSP_TOKEN")}
	}
	if gwc.OTPRequired && gwc.Notifier == nil {
		fatal(log, "GATEWAY_OTP_REQUIRED", "needs GATEWAY_NOTIFIER, or no customer could ever pay")
	}
	// ASSISTANT_MODEL selects what answers the payer assistant (ADR-034, ADR-036): "rules" (the built-in
	// planner, the default), "llm" (any OpenAI-compatible server: LLM_API_KEY, LLM_BASE_URL, LLM_MODEL) or
	// "off". The model sees a customer's own payments, so it is a data-sharing decision for the operator.
	asst := app.AssistantConfig{}
	switch env("ASSISTANT_MODEL", "rules") {
	case "rules":
	case "off":
		asst.Disabled = true
	case "llm":
		m, err := openai.FromEnv()
		if err != nil {
			fatal(log, "ASSISTANT_MODEL=llm", err.Error())
		}
		asst.Model = m
	default:
		fatal(log, "ASSISTANT_MODEL", "want rules, llm or off")
	}
	// Payers may lock their address to a phone passkey (ADR-058); it needs the site's https (or localhost) origin.
	var dev app.DeviceConfig
	if o := env("AUTH_ORIGIN", os.Getenv("GATEWAY_PUBLIC_URL")); o != "" {
		if u, err := url.Parse(o); err == nil && u.Host != "" && (u.Scheme == "https" || u.Hostname() == "localhost") {
			dev = app.DeviceConfig{RPID: env("AUTH_RP_ID", u.Hostname()), Origin: u.Scheme + "://" + u.Host}
		}
	}
	a = app.New(app.Config{HomeURL: os.Getenv("SITE_URL"), ID: env("PSP_ID", "psp-alpha"), Cell: uint(cell), Cells: cells, Users: users, Timeout: timeout,
		HandlerOptions: signing.HandlerOptions(), Gateway: gwc, Assistant: asst, Device: dev}, sw, nil)
	if reg := metrics.FromEnv(os.Getenv, log); reg != nil { // METRICS_ADDR; off when it is not set
		a.SetMetrics(reg)
		if orders != nil {
			orders.Metrics(reg)
		}
	}
	if err := a.LoadOrders(ctx); err != nil {
		fatal(log, "GATEWAY_POSTGRES_URL", "loading orders: "+err.Error())
	}
	svcEvery, err := time.ParseDuration(env("SERVICES_INTERVAL", "5s"))
	if err != nil || svcEvery <= 0 {
		fatal(log, "SERVICES_INTERVAL", "want a duration such as 5s")
	}
	go a.RunServices(ctx, svcEvery) // due scheduled payments and reward points (ADR-037)
	if len(gwc.Merchants) > 0 {
		go a.RunGateway(ctx, 5*time.Second)
	}

	// PSP_UI_ADDR serves the payer page and API, and nothing of the protocol, on
	// a plain port of its own. With mutual TLS on, PSP_ADDR then speaks only to
	// participants and an ingress reaches the people-facing port.
	if ui := os.Getenv("PSP_UI_ADDR"); ui != "" {
		uis := &http.Server{Addr: ui, Handler: a.UIHandler(), ReadHeaderTimeout: 5 * time.Second}
		go func() { <-ctx.Done(); uis.Shutdown(context.Background()) }()
		go func() {
			if err := uis.ListenAndServe(); err != http.ErrServerClosed {
				fatal(log, "PSP_UI_ADDR", err.Error())
			}
		}()
		log.Info("psp page listening", "addr", ui)
	}
	// WHATSAPP_ADDR serves Twilio's incoming WhatsApp webhook, and nothing else, on a port of
	// its own, so a tunnel or ingress to it exposes no other part of the PSP (ADR-081).
	if wa := os.Getenv("WHATSAPP_ADDR"); wa != "" {
		if os.Getenv("TWILIO_AUTH_TOKEN") == "" {
			fatal(log, "WHATSAPP_ADDR", "needs TWILIO_AUTH_TOKEN, which signs Twilio's requests")
		}
		shops, err := app.ParseWhatsAppShops(os.Getenv("WHATSAPP_SHOPS"))
		if err != nil {
			fatal(log, "WHATSAPP_SHOPS", err.Error())
		}
		was := &http.Server{Addr: wa, ReadHeaderTimeout: 5 * time.Second, Handler: a.WhatsAppHandler(app.WhatsAppConfig{
			AuthToken: os.Getenv("TWILIO_AUTH_TOKEN"), PublicURL: os.Getenv("TWILIO_WEBHOOK_URL"), Shops: shops})}
		go func() { <-ctx.Done(); was.Shutdown(context.Background()) }()
		go func() {
			if err := was.ListenAndServe(); err != http.ErrServerClosed {
				fatal(log, "WHATSAPP_ADDR", err.Error())
			}
		}()
		log.Info("whatsapp webhook listening", "addr", wa, "shops", len(shops))
	}
	srv := &http.Server{Addr: env("PSP_ADDR", ":9000"), Handler: signing.Wrap(a.Handler()), ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); srv.Shutdown(context.Background()) }()
	log.Info("psp listening", "addr", srv.Addr, "id", env("PSP_ID", "psp-alpha"))
	err = signing.Serve(srv)
	signing.Close() // flush spans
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

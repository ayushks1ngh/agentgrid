package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/static"
	"github.com/ayushks1ngh/npci/psp/authn"
)

// The merchant gateway (ADR-032): what a shop needs to take UPI payments
// through this PSP. A shop's server creates an order with its API key, the
// customer pays on a checkout page, and the shop learns the outcome from a
// signed webhook or by reading the order. Money still moves only through the
// switch; an order is paid when its payment is SUCCESS, never because a
// browser said so.

// Merchant is a shop the PSP serves. KeySHA256 is the hex SHA-256 of its API
// key, so the key itself is never stored. WebhookSecret signs deliveries.
type Merchant struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	VPA           string `json:"vpa"` // who the customer pays
	KeySHA256     string `json:"keySha256"`
	WebhookURL    string `json:"webhookUrl,omitempty"`
	WebhookSecret string `json:"webhookSecret,omitempty"`
	// Branding for this shop's checkout page (all optional; see ValidateBranding).
	BrandName  string `json:"brandName,omitempty"`
	BrandColor string `json:"brandColor,omitempty"` // #rgb or #rrggbb
	LogoURL    string `json:"logoUrl,omitempty"`    // https only
	// The rest of the look and the receipt (ADR-066); the shop can also set these from the console.
	BrandColor2     string `json:"brandColor2,omitempty"`
	BrandRadius     *int   `json:"brandRadius,omitempty"`
	BrandFont       string `json:"brandFont,omitempty"`
	BrandAppearance string `json:"brandAppearance,omitempty"`
	ReceiptNote     string `json:"receiptNote,omitempty"`
	Support         string `json:"support,omitempty"`
	// Sandbox marks a shop made at sign-up (ADR-096): test mode only, no live key until activated.
	Sandbox bool `json:"sandbox,omitempty"`
	// Owner is the email that made a sandbox shop at sign-up; empty for the operator's shops.
	Owner string `json:"owner,omitempty"`
	// Mode is "test" when the caller used a test key or the console's test view; never from the file.
	Mode string `json:"-"`
	// Scopes limit a restricted key (ADR-055); nil is the full API.
	Scopes []string `json:"-"`
	// KeyID is the key this call used: "configured" or an issued key's id (for the request log).
	KeyID string `json:"-"`
}

// Notifier sends a short text to a phone (WhatsApp, SMS, ...). It is a port:
// the gateway names no provider.
type Notifier interface {
	Send(ctx context.Context, phone, text string) error
}

// LogNotifier writes the message to the log. For development only: it prints
// the one-time code.
type LogNotifier struct{ Log *slog.Logger }

func (n LogNotifier) Send(_ context.Context, phone, text string) error {
	if n.Log != nil {
		n.Log.Warn("dev notifier: message not sent to a real phone", "phone", phone, "text", text)
	}
	return nil
}

// GatewayConfig wires the merchant side.
type GatewayConfig struct {
	Merchants []Merchant
	// Balances is a bank that tells a shop its balance (ADR-102); nil: the shop enters it.
	Balances    BalanceSource
	Notifier    Notifier    // nil means no OTP can be sent, so OTPRequired makes checkout impossible
	OTPRequired bool        // checkout asks the customer to verify a phone first
	PublicURL   string      // prefix for checkout links, for example https://pay.example.com
	DNS         TXTResolver // checks a shop's custom domain (ADR-066); nil: domains cannot be verified
	Rails       []Rail      // payment rails besides UPI (ADR-069); a SEPA sandbox is always added for test mode
	DefaultTTL  time.Duration
	Client      *http.Client // webhook delivery; nil means a 5 second client that does not follow redirects
	// AllowPrivateAppHooks lets third-party apps' webhooks reach private addresses: tests only (ADR-078).
	AllowPrivateAppHooks bool
	// RetryFor is how long a failing webhook is retried (default one hour).
	RetryFor time.Duration
	// OpsToken turns on GET /gw/ops/summary for the back office console (protocol port only).
	// Empty means there is no such route.
	OpsToken string
	// Auth is sign-in for the people of a shop (password, then an authenticator code). The console
	// opens only with its session; a server still calls the API with its key. Nil serves no console.
	Auth *authn.Service
	// Mailer sends invoice reminders when set (the same port as sign-in mail).
	Mailer authn.Mailer
	// Disputes reaches the dispute service for shops' disputes (ADR-054). Nil turns the routes off.
	Disputes DisputeSource
	// Store keeps orders, phone codes and queued webhooks across restarts. Nil keeps them
	// in memory only (development). One PSP process may write to it at a time.
	Store OrderStore
}

const (
	otpValidFor    = 5 * time.Minute
	otpMaxTries    = 5
	otpMaxSends    = 3
	otpResendAfter = 30 * time.Second
	maxOrders      = 2000 // kept when there is no store; see trimOrders
)

// Order is one thing a customer is asked to pay for.
type Order struct {
	ID         string  `json:"id"`
	MerchantID string  `json:"-"`
	Merchant   string  `json:"merchant"`           // display name
	Test       bool    `json:"test,omitempty"`     // test mode: made with a test key, paid only through the simulated switch
	Splits     []Split `json:"splits,omitempty"`   // sellers' parts, paid on by the shop (ADR-053)
	OrderID    string  `json:"orderId"`            // the shop's own reference
	Amount     int64   `json:"amountPaise"`        // minor units of Currency (the name predates currencies)
	Currency   string  `json:"currency,omitempty"` // ISO 4217; empty in orders saved before ADR-068 means INR
	// Set by the shop's rules (ADR-070): labels, and a hold on onward payments until a person releases it.
	Tags      []string `json:"tags,omitempty"`
	Hold      bool     `json:"hold,omitempty"`
	HoldBy    string   `json:"holdBy,omitempty"`
	Note      string   `json:"note,omitempty"`
	ReturnURL string   `json:"returnUrl,omitempty"`
	// Metadata is the shop's own labels for the order, fixed at creation (ValidateMetadata).
	Metadata  map[string]string `json:"metadata,omitempty"`
	Status    string            `json:"status"` // CREATED PROCESSING PAID FAILED EXPIRED REVERSED CANCELLED
	Message   string            `json:"message"`
	CreatedAt time.Time         `json:"createdAt"`
	ExpiresAt time.Time         `json:"expiresAt"`
	Attempts  []Attempt         `json:"-"`
	Refunds   []Refund          `json:"-"`
	// Webhooks is the delivery history for the shop's view; GetOrder fills it in a copy.
	Webhooks []WebhookView `json:"webhooks,omitempty"`
	// RefundViews is the shop's view of its refunds; GetOrder fills it in a copy.
	RefundViews []RefundView `json:"-"`

	dirty    bool // the store could not be written; the next tick saves again
	everPaid bool
	phone    string
	otp      otpState
	hooks    []*delivery // every webhook this order has produced, oldest first
	lastHook string      // status already announced
}

type otpState struct {
	hash     [32]byte
	sentAt   time.Time
	expires  time.Time
	sends    int
	tries    int
	verified bool
	live     bool
}

type delivery struct {
	id      string
	event   string
	body    []byte
	made    time.Time // when this try window started (a resend starts a new one)
	created time.Time // when the webhook was first made; never changes
	next    time.Time
	tries   int
	gaveUp  bool
	done    bool // delivered
	// The outcome of the latest attempt, for the shop: "HTTP 500", or the transport error.
	lastErr string
	lastAt  time.Time
	// app is the installed app this copy goes to (ADR-071); empty is the shop's own address.
	app string
	// sending: it is on its way now, so no other pass may send it.
	sending bool
}

// WebhookView is one delivery as a shop sees it.
type WebhookView struct {
	DeliveryID string    `json:"deliveryId"`
	Event      string    `json:"event"`
	Status     string    `json:"status"` // PENDING DELIVERED ABANDONED
	Attempts   int       `json:"attempts"`
	CreatedAt  time.Time `json:"createdAt"`
	NextTryAt  time.Time `json:"nextTryAt,omitempty"`
	LastTryAt  time.Time `json:"lastTryAt,omitempty"`
	LastError  string    `json:"lastError,omitempty"`
}

func (d *delivery) pending() bool { return !d.done && !d.gaveUp }

func (d *delivery) view() WebhookView {
	v := WebhookView{DeliveryID: d.id, Event: d.event, Status: "PENDING", Attempts: d.tries, CreatedAt: d.created, LastTryAt: d.lastAt, LastError: d.lastErr}
	switch {
	case d.done:
		v.Status, v.LastError = "DELIVERED", ""
	case d.gaveUp:
		v.Status = "ABANDONED"
	default:
		v.NextTryAt = d.next
	}
	return v
}

// OrderInput is what a shop's server sends.
type OrderInput struct {
	OrderID   string `json:"orderId"`
	Amount    string `json:"amount"`   // as text in Currency, for example "499.00"
	Currency  string `json:"currency"` // ISO 4217; empty means INR (ADR-068)
	Note      string `json:"note"`
	TTL       int32  `json:"ttlSeconds"`
	ReturnURL string `json:"returnUrl"`
	// Metadata: at most 10 string keys (1 to 40 characters) with string values (up to 200).
	Metadata map[string]string `json:"metadata"`
	// Splits: parts of the order the shop pays on to its sellers once it is paid (ADR-053).
	Splits []splitIn `json:"splits"`
}

var (
	// ErrAmountMismatch: the shop's orderId already exists with another amount.
	ErrAmountMismatch = errors.New("ORDER_AMOUNT_MISMATCH: this orderId already exists with a different amount")
	// ErrNoRail: the currency is known, but no rail here takes it (ADR-068).
	ErrNoRail = errors.New("CURRENCY_NOT_SUPPORTED")
	// ErrNotCancellable: only an order nobody has started paying can be cancelled.
	ErrNotCancellable = errors.New("ORDER_NOT_CANCELLABLE: only an order that is still CREATED can be cancelled")
	ErrUnauthorized   = errors.New("unauthorized")
	ErrConflict       = errors.New("conflict")
	phoneRE           = regexp.MustCompile(`^\+[1-9][0-9]{9,14}$`)
	refRE             = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
)

func (a *App) merchant(id string) (Merchant, bool) {
	for _, m := range a.merchantList() {
		if m.ID == id {
			return sandboxed(a.withBrand(m)), true
		}
	}
	return Merchant{}, false
}

// ShopKeyMatches says whether key is a live API key of the shop with this id. Signing up for a
// console account needs it: the person proves they hold the shop's key, and no more.
func (a *App) ShopKeyMatches(id, key string) bool {
	m, ok := a.merchantByKey(key)
	return ok && m.ID == id
}

// owns says whether an order is the caller's: the same shop and the same mode, so a
// test key never sees or changes a live order, nor a live key a test one.
func owns(m Merchant, o *Order) bool { return o.MerchantID == m.ID && o.Test == (m.Mode == "test") }

// refKey is where a shop's own order id is looked up; test and live ids are separate.
func refKey(merchantID string, test bool, orderID string) string {
	if test {
		return merchantID + "/test/" + orderID
	}
	return merchantID + "/" + orderID
}

func randID(prefix string) string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err) // no randomness: nothing safe to do
	}
	return prefix + hex.EncodeToString(b)
}

func rupees(p int64) string { return fmt.Sprintf("%d.%02d", p/100, p%100) }

// CreateOrder makes an order for a shop. Repeating a request with the same
// orderId and amount returns the same order; the same orderId with another
// amount is refused.
func (a *App) CreateOrder(m Merchant, in OrderInput) (Order, error) {
	cur, err := normCurrency(in.Currency)
	if err != nil {
		return Order{}, err
	}
	if a.railFor(cur, m.Mode == "test") == "" {
		mode := "live"
		if m.Mode == "test" {
			mode = "test"
		}
		return Order{}, fmt.Errorf("%w: no payment rail on this gateway takes %s in %s mode yet", ErrNoRail, cur, mode)
	}
	amt, err := ParseMoney(cur, in.Amount)
	if err != nil {
		return Order{}, err
	}
	if !refRE.MatchString(in.OrderID) {
		return Order{}, fmt.Errorf("%w: orderId must be 1 to 64 letters, digits or . _ : -", ErrInvalid)
	}
	if len(in.Note) > 100 {
		return Order{}, fmt.Errorf("%w: note is too long", ErrInvalid)
	}
	if err := ValidateMetadata(in.Metadata); err != nil {
		return Order{}, err
	}
	if in.ReturnURL != "" {
		u, err := url.Parse(in.ReturnURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return Order{}, fmt.Errorf("%w: returnUrl must be an http or https address", ErrInvalid)
		}
	}
	ttl := time.Duration(in.TTL) * time.Second
	if ttl == 0 {
		ttl = a.cfg.Gateway.DefaultTTL
	}
	if ttl == 0 {
		ttl = 5 * time.Minute
	}
	if ttl < time.Minute || ttl > time.Hour {
		return Order{}, fmt.Errorf("%w: ttlSeconds must be between 60 and 3600", ErrInvalid)
	}

	splits, err := a.splitsFor(m, in.OrderID, amt, in.Splits)
	if err != nil {
		return Order{}, err
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	ref := refKey(m.ID, m.Mode == "test", in.OrderID)
	if id, ok := a.byRef[ref]; ok {
		o := a.orders[id]
		if o != nil {
			if o.Amount != amt || currencyOf(o.Currency) != cur {
				return Order{}, ErrAmountMismatch
			}
			// Same orderId and amount: the existing order, unchanged. Metadata sent now is ignored
			// (ADR-038): a retry must be safe, and changing an order is not what a retry means.
			return *o, nil
		}
	}
	a.trimOrders()
	now := a.now()
	o := &Order{ID: randID("order_"), MerchantID: m.ID, Merchant: m.Name, OrderID: in.OrderID, Amount: amt, Currency: cur, Note: in.Note,
		ReturnURL: in.ReturnURL, Metadata: copyMeta(in.Metadata), Status: "CREATED", CreatedAt: now, ExpiresAt: now.Add(ttl), Test: m.Mode == "test", Splits: splits}
	for i := range o.Splits {
		o.Splits[i].ID = fmt.Sprintf("%s/%d", o.ID, i+1)
	}
	o.Message = orderMessage(o.Status)
	// An order the PSP cannot remember is not handed out: a shop would be told to take
	// payment for something that vanishes at the next restart.
	if err := a.save(o); err != nil {
		return Order{}, fmt.Errorf("could not save the order: %w", err)
	}
	a.orders[o.ID] = o
	a.byRef[ref] = o.ID
	return *o, nil
}

// trimOrders makes room by dropping the oldest order that is settled and has
// nothing left to announce. It applies only when orders live in memory alone (a
// demo): with a store, an order is a shop's financial record and is never
// deleted, whatever the number (ADR-105). Caller holds gmu.
func (a *App) trimOrders() {
	if a.cfg.Gateway.Store != nil || len(a.orders) < maxOrders {
		return
	}
	var oldest *Order
	for _, o := range a.orders {
		if o.Status != "PAID" && o.Status != "EXPIRED" && o.Status != "FAILED" && o.Status != "REVERSED" && o.Status != "CANCELLED" {
			continue
		}
		if o.owes() {
			continue
		}
		if oldest == nil || o.CreatedAt.Before(oldest.CreatedAt) {
			oldest = o
		}
	}
	if oldest != nil {
		a.forget(oldest)
		delete(a.byRef, refKey(oldest.MerchantID, oldest.Test, oldest.OrderID))
		for _, at := range oldest.Attempts {
			delete(a.byTxn, at.TxnID)
		}
	}
}

func orderMessage(status string) string {
	switch status {
	case "CREATED":
		return "Waiting for payment."
	case "PROCESSING":
		return "Payment is being confirmed. Do not pay again."
	case "PAID":
		return "Paid."
	case "FAILED":
		return "The payment did not go through. You can try again."
	case "EXPIRED":
		return "This order expired. Nothing was charged."
	case "REVERSED":
		return "The payment was returned to you."
	case "CANCELLED":
		return "This order was cancelled. Nothing was charged."
	}
	return ""
}

// GetOrder returns an order by id, bringing its status up to date first.
func (a *App) GetOrder(id string) (Order, bool) {
	a.gmu.Lock()
	o, ok := a.orders[id]
	a.gmu.Unlock()
	if !ok {
		return Order{}, false
	}
	a.syncOrder(o)
	a.gmu.Lock()
	defer a.gmu.Unlock()
	cp := *o
	for _, d := range o.hooks {
		if d.app == "" { // an app's copies are the app's, not the shop's list
			cp.Webhooks = append(cp.Webhooks, d.view())
		}
	}
	for i := range o.Refunds {
		cp.RefundViews = append(cp.RefundViews, o.Refunds[i].view())
	}
	cp.Refunds = append([]Refund(nil), o.Refunds...)
	return cp, true
}

// owes reports whether a webhook for this order is still to be delivered. Caller holds gmu.
func (o *Order) owes() bool {
	for _, d := range o.hooks {
		if d.pending() {
			return true
		}
	}
	return false
}

// syncOrder recomputes an order's status from its payments and, on a change
// worth telling the shop, queues a webhook. A payment that is not final keeps
// the order PROCESSING and stops it expiring: an unanswered payment is
// DEEMED, never a failure (so never an expired order).
func (a *App) syncOrder(o *Order) {
	a.gmu.Lock()
	var tx []string
	for _, at := range o.allAttempts() {
		tx = append(tx, at.TxnID)
	}
	a.gmu.Unlock()
	live := map[string]string{} // states the running PSP knows; the rest come from the stored attempt
	a.mu.Lock()
	for _, t := range tx {
		if p, ok := a.payments[t]; ok {
			live[t] = p.State
		}
	}
	a.mu.Unlock()

	a.gmu.Lock()
	defer a.gmu.Unlock()
	changed := o.dirty
	paid, doubt := false, false
	var winner string
	for i := range o.Attempts {
		at := &o.Attempts[i]
		if s, ok := live[at.TxnID]; ok && s != at.State {
			at.State, changed = s, true
		}
		switch {
		case at.State == "SUCCESS":
			paid, winner = true, at.TxnID
		case at.State == stateAbandoned:
		case !isFinal(at.State):
			doubt = true
		}
	}
	for i := range o.Refunds {
		r := &o.Refunds[i]
		if s, ok := live[r.TxnID]; ok && s != r.State {
			r.State, changed = s, true
		}
	}
	if a.syncRefunds(o) {
		changed = true
	}
	status := "CREATED"
	switch {
	case o.Status == "CANCELLED" && !paid:
		// Final. CancelOrder only cancels an order with no attempt, and CheckoutPay refuses to
		// start one afterwards, so no payment can exist here; if one somehow does and succeeded,
		// the order says PAID rather than hiding money that moved.
		status = "CANCELLED"
	case paid:
		status = "PAID"
		if !o.everPaid {
			o.everPaid, changed = true, true
		}
	case doubt:
		status = "PROCESSING"
	case o.everPaid:
		status = "REVERSED"
	case !a.now().Before(o.ExpiresAt):
		status = "EXPIRED"
	case len(o.Attempts) > 0:
		status = "FAILED"
	}
	if status != o.Status {
		changed = true
	}
	o.Status, o.Message = status, orderMessage(status)
	event := map[string]string{"PAID": "order.paid", "FAILED": "order.failed", "EXPIRED": "order.expired", "REVERSED": "order.reversed", "CANCELLED": "order.cancelled"}[status]
	if event != "" && o.lastHook != status {
		o.lastHook = status
		a.queueHook(o, event, winner)
		a.applyRulesLocked(o, event) // the shop's own rules, after the event (ADR-070)
		changed = true
	}
	if changed {
		a.saveLater(o)
	}
}

// queueHook builds the webhook once; retries repeat these exact bytes. Caller holds gmu.
func (a *App) queueHook(o *Order, event, paymentID string) {
	var extra map[string]any
	for _, at := range o.Attempts { // an agent's payment says so (ADR-089)
		if at.TxnID == paymentID && at.Agent != "" {
			extra = map[string]any{"agent": at.Agent, "agentVerified": true}
		}
	}
	a.queueHookExtra(o, event, paymentID, extra)
}

// queueHookExtra is queueHook with more fields in the body (a rule's ids, ADR-070). Caller holds gmu.
func (a *App) queueHookExtra(o *Order, event, paymentID string, extra map[string]any) {
	m, ok := a.merchant(o.MerchantID)
	if !ok {
		return
	}
	var apps []string // installed apps that asked for webhooks get live events too (ADR-071)
	if !o.Test {
		apps = a.appHookTargets(o.MerchantID)
	}
	if m.WebhookURL == "" && !o.Test && len(apps) == 0 { // a test order's webhook also goes to the test stream
		return
	}
	now := a.now()
	id := o.ID + ":" + event
	for n := 2; o.hasHook(id); n++ { // the same event twice is two deliveries, each with its own id
		id = fmt.Sprintf("%s:%s:%d", o.ID, event, n)
	}
	last := paymentID
	if n := len(o.Attempts); last == "" && n > 0 {
		last = o.Attempts[n-1].TxnID
	}
	body := map[string]any{
		"event": event, "livemode": !o.Test, "id": o.ID, "orderId": o.OrderID, "amount": FormatMoney(o.Currency, o.Amount), "amountPaise": o.Amount, "currency": currencyOf(o.Currency),
		"status": o.Status, "paymentId": last, "timestamp": now.UTC().Format(time.RFC3339),
	}
	if len(o.Metadata) > 0 {
		body["metadata"] = o.Metadata
	}
	for k, v := range extra {
		body[k] = v
	}
	build := func(did, app string) *delivery {
		body["deliveryId"] = did
		d := &delivery{id: did, event: event, made: now, created: now, next: now, app: app}
		d.body, _ = json.Marshal(body)
		return d
	}
	d := build(id, "")
	a.streamHook(o, event, d.id, d.body)
	if m.WebhookURL != "" {
		o.hooks = append(o.hooks, d)
	}
	for _, app := range apps {
		o.hooks = append(o.hooks, build(id+":"+app, app))
	}
}

func (o *Order) hasHook(id string) bool {
	for _, d := range o.hooks {
		if d.id == id {
			return true
		}
	}
	return false
}

// Sign returns the two signatures a webhook carries: HMAC-SHA256 of the raw
// body, and of "timestamp.body" so a captured delivery cannot be replayed with
// a fresh timestamp.
func Sign(secret string, timestamp string, body []byte) (v1, v2 string) {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write(body)
	v1 = hex.EncodeToString(h.Sum(nil))
	h = hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(timestamp + "."))
	h.Write(body)
	return v1, hex.EncodeToString(h.Sum(nil))
}

func (a *App) webhookClient() *http.Client {
	if a.cfg.Gateway.Client != nil {
		return a.cfg.Gateway.Client
	}
	return &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Webhooks are sent by RunGateway's second loop, apart from the housekeeping: a slow shop must hold
// up neither other shops' webhooks nor the settling of payments.
const (
	hooksAtOnce    = 64 // webhooks on their way at one time
	hooksPerTarget = 8  // of which to one receiver
	hooksEvery     = 500 * time.Millisecond
	settleAtOnce   = 8 // orders being asked about at one time
	sweepEvery     = 10 * time.Minute
)

// index files an order under the work it still needs. Every change to an order goes through save,
// which calls it. Caller holds gmu.
func (a *App) index(o *Order) {
	owes := o.owes()
	if owes {
		a.owing[o.ID] = o
		a.wakeHooks()
	} else {
		delete(a.owing, o.ID)
	}
	if o.Status == "CREATED" || o.Status == "PROCESSING" || o.Status == "FAILED" || owes || o.dirty || o.refundPending() {
		a.open[o.ID] = o
	} else {
		delete(a.open, o.ID)
	}
}

func (a *App) wakeHooks() {
	select {
	case a.hookWake <- struct{}{}:
	default: // already awake
	}
}

// forget drops an order from memory's indexes. Caller holds gmu.
func (a *App) forget(o *Order) {
	delete(a.orders, o.ID)
	delete(a.open, o.ID)
	delete(a.owing, o.ID)
}

// GatewayTick does one pass of the gateway's housekeeping and then delivers due webhooks, waiting
// for them. RunGateway does the two on timers of their own.
func (a *App) GatewayTick(ctx context.Context) {
	a.settleOrders(ctx)
	var wg sync.WaitGroup
	a.deliverDue(ctx, &wg)
	wg.Wait()
	a.SubscriptionsTick(ctx)
	a.RecurringBillsTick() // recurring bills due within a week become ordinary bills (ADR-102)
}

// settleOrders refreshes payments that are in doubt, expires orders, and saves again what the store refused.
func (a *App) settleOrders(ctx context.Context) {
	a.gmu.Lock()
	if now := time.Now(); now.Sub(a.swept) > sweepEvery { // the index is kept by save; this only guards against a mistake there
		a.swept = now
		for _, o := range a.orders {
			a.index(o)
		}
	}
	open := make([]*Order, 0, len(a.open))
	for _, o := range a.open {
		open = append(open, o)
	}
	a.gmu.Unlock()
	next := make(chan *Order)
	var wg sync.WaitGroup
	for range min(settleAtOnce, len(open)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for o := range next {
				a.settleOrder(ctx, o)
			}
		}()
	}
	for _, o := range open {
		if ctx.Err() != nil {
			break
		}
		next <- o
	}
	close(next)
	wg.Wait()
}

func (a *App) settleOrder(ctx context.Context, o *Order) {
	a.gmu.Lock()
	var pays []Attempt
	for _, at := range o.allAttempts() {
		pays = append(pays, *at)
	}
	a.gmu.Unlock()
	for _, at := range pays {
		if at.Rail != "" { // another rail answers for its own payments (ADR-069)
			a.railTick(ctx, o, at)
			continue
		}
		if at.State == stateAbandoned || isFinal(at.State) && at.State != "UNKNOWN" {
			continue
		}
		a.mu.Lock()
		p, ok := a.payments[at.TxnID]
		live := ok
		doubt := ok && !isFinal(p.State)
		a.mu.Unlock()
		switch {
		case doubt:
			a.Refresh(ctx, at.TxnID)
		case !live:
			a.refreshStored(ctx, o, at) // the payment is known only from the saved attempt (after a restart)
		}
	}
	a.syncOrder(o) // which also saves again what the store refused earlier
}

// deliverDue starts sending every webhook that is due and may go now, counting each in wg.
func (a *App) deliverDue(ctx context.Context, wg *sync.WaitGroup) {
	now := a.now()
	retryFor := a.cfg.Gateway.RetryFor
	if retryFor == 0 {
		retryFor = time.Hour
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	a.noteWebhooks(now)
	for _, o := range a.owing { // in no order, so a shop with many cannot keep the others waiting
		m, ok := a.merchant(o.MerchantID)
		gaveUp := false
		// An order's webhooks go in the order they were made: the next one waits until the
		// one before it is delivered or has been given up on, so a shop never sees "reversed" before "paid".
		head := map[string]bool{} // in order per address: an app that fails never holds up the shop's own (ADR-071)
		if a.sending[""] >= hooksAtOnce {
			break // the first to finish starts another pass
		}
		for _, d := range o.hooks {
			if !d.pending() || head[d.app] {
				continue
			}
			if !d.sending && now.Sub(d.made) > retryFor {
				d.gaveUp, gaveUp = true, true
				continue
			}
			head[d.app] = true
			to := d.app
			if to == "" {
				to = o.MerchantID
			}
			if !ok || d.sending || now.Before(d.next) || a.sending[to] >= hooksPerTarget {
				continue
			}
			d.sending = true
			a.sending[to]++
			a.sending[""]++ // all of them
			wg.Add(1)
			go a.deliver(ctx, wg, o, m, d, *d, to)
		}
		if gaveUp {
			a.saveLater(o)
		}
	}
}

func (a *App) deliver(ctx context.Context, wg *sync.WaitGroup, o *Order, m Merchant, d *delivery, sent delivery, to string) {
	defer wg.Done()
	ok, detail := a.post(ctx, m, sent)
	a.gmu.Lock()
	defer a.gmu.Unlock()
	defer a.wakeHooks() // there is room for another now
	d.sending = false
	a.sending[""]--
	if a.sending[to]--; a.sending[to] <= 0 {
		delete(a.sending, to)
	}
	if !ok && ctx.Err() != nil {
		return // this process is stopping; it says nothing about the shop
	}
	d.tries++
	d.lastAt, d.lastErr = a.now(), detail
	if ok {
		d.done = true
	} else {
		wait := time.Second << min(d.tries, 8) // 2s, 4s ... 256s
		d.next = a.now().Add(wait)
	}
	a.saveLater(o) // a restart must not forget what was delivered, or what is still owed
}

// refreshStored asks the switch about an attempt the running process has no
// record of (it was made before a restart). A payment the switch knows is
// updated to what the switch says. One it does not know, after a grace period
// longer than a payment call can take, never started and moved no money: it is
// marked abandoned so the order can be paid again. Anything else (the switch
// unreachable, or still inside the grace) changes nothing.
func (a *App) refreshStored(ctx context.Context, o *Order, at Attempt) {
	known, kerr := a.recall(at.TxnID)
	if known {
		a.Refresh(ctx, at.TxnID)
		return // syncOrder reads the payment
	}
	neverSent := kerr == nil && at.Logged && at.earlier
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	resp, err := a.switchFor(o.Test).GetTxnStatus(ctx, connect.NewRequest(&openupiv1.GetTxnStatusRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", TxnId: at.TxnID, MsgId: fmt.Sprintf("s%d", a.now().UnixNano()), ParticipantId: a.cfg.ID},
	}))
	a.gmu.Lock()
	defer a.gmu.Unlock()
	for _, cur := range o.allAttempts() {
		if cur.TxnID != at.TxnID {
			continue
		}
		switch {
		case err == nil:
			if st := short(resp.Msg.State.String(), "TXN_STATE_"); st != cur.State {
				cur.State = st
				a.saveLater(o)
			}
		case connect.CodeOf(err) == connect.CodeNotFound && (neverSent || a.now().Sub(cur.At) > a.attemptGrace()):
			cur.State = stateAbandoned
			a.saveLater(o)
		}
	}
}

// attemptGrace is how long an attempt may sit unknown to the switch before it is
// treated as never started: well past the time a payment call is allowed to take.
func (a *App) attemptGrace() time.Duration { return max(2*time.Minute, 4*a.cfg.Timeout) }

// post makes one delivery attempt. The detail is what the shop is shown if it fails: a status code or a
// short transport error, never the response body (which is the shop's own, and may be large or sensitive).
func (a *App) post(ctx context.Context, m Merchant, d delivery) (bool, string) {
	to, secret := m.WebhookURL, m.WebhookSecret
	if d.app != "" { // an installed app's copy: its own address and secret, while it is installed (ADR-071)
		app, ok := a.apps.app(d.app)
		if !ok || app.WebhookURL == "" || !a.installed(d.app, m.ID) {
			return true, "app removed"
		}
		to, secret = app.WebhookURL, app.WebhookSecret
	}
	ts := strconv.FormatInt(a.now().Unix(), 10)
	v1, v2 := Sign(secret, ts, d.body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(d.body))
	if err != nil {
		return false, "bad webhook address"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gateway-Signature", v1)
	req.Header.Set("X-Gateway-Signature-V2", v2)
	req.Header.Set("X-Gateway-Delivery-Id", d.id)
	req.Header.Set("X-Gateway-Event", d.event)
	req.Header.Set("X-Gateway-Timestamp", ts)
	client := a.webhookClient()
	if d.app != "" {
		client = appHookClient(client, a.cfg.Gateway.AllowPrivateAppHooks)
	}
	resp, err := client.Do(req)
	if err != nil {
		var ne interface{ Timeout() bool }
		if errors.As(err, &ne) && ne.Timeout() {
			return false, "timed out"
		}
		if errors.Is(err, errPrivateAddress) {
			return false, "refused: the address is not on the public internet"
		}
		return false, "could not connect"
	}
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true, ""
	}
	return false, fmt.Sprintf("HTTP %d", resp.StatusCode)
}

// RunGateway keeps the gateway's housekeeping and its webhooks going until ctx ends, and returns
// when nothing of either is still running.
func (a *App) RunGateway(ctx context.Context, every time.Duration) {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(hooksEvery) // retries fall due by the clock
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-a.hookWake:
			}
			a.deliverDue(ctx, &wg)
		}
	}()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.settleOrders(ctx)
			a.SubscriptionsTick(ctx)
			a.RecurringBillsTick()
		}
	}
}

// gwTouch is called when a payment's state may have changed.
func (a *App) gwTouch(txn string) {
	a.gmu.Lock()
	hit := a.byTxn[txn]
	a.gmu.Unlock()
	if hit != nil {
		a.syncOrder(hit)
	}
}

// SendOTP sends a one-time code to the customer's phone before they may pay.
func (a *App) SendOTP(ctx context.Context, orderID, phone string) error {
	if !phoneRE.MatchString(phone) {
		return fmt.Errorf("%w: phone must look like +919876543210", ErrInvalid)
	}
	if a.cfg.Gateway.Notifier == nil {
		return fmt.Errorf("%w: phone verification is not available", ErrInvalid)
	}
	var b [4]byte
	rand.Read(b[:])
	code := fmt.Sprintf("%06d", (uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3]))%1000000)

	a.gmu.Lock()
	o, ok := a.orders[orderID]
	if !ok {
		a.gmu.Unlock()
		return ErrNotFound
	}
	now := a.now()
	if o.otp.live && now.Sub(o.otp.sentAt) < otpResendAfter {
		a.gmu.Unlock()
		return fmt.Errorf("%w: wait a little before asking for another code", ErrConflict)
	}
	if o.otp.sends >= otpMaxSends {
		a.gmu.Unlock()
		return fmt.Errorf("%w: too many codes for this order", ErrConflict)
	}
	o.otp = otpState{hash: sha256.Sum256([]byte(orderID + ":" + code)), sentAt: now, expires: now.Add(otpValidFor), sends: o.otp.sends + 1, live: true}
	o.phone = phone
	a.saveLater(o) // the send count and the tries must survive a restart, or a restart resets the limits
	a.gmu.Unlock()
	return a.cfg.Gateway.Notifier.Send(ctx, phone, "Your payment code is "+code+". It is valid for 5 minutes. Do not share it.")
}

// VerifyOTP checks the code. Five wrong tries burn it.
func (a *App) VerifyOTP(orderID, code string) error {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	o, ok := a.orders[orderID]
	if !ok {
		return ErrNotFound
	}
	s := &o.otp
	if !s.live || a.now().After(s.expires) || s.tries >= otpMaxTries {
		return fmt.Errorf("%w: ask for a new code", ErrInvalid)
	}
	s.tries++
	got := sha256.Sum256([]byte(orderID + ":" + code))
	if subtle.ConstantTimeCompare(got[:], s.hash[:]) != 1 {
		a.saveLater(o)
		return fmt.Errorf("%w: that code is not right", ErrInvalid)
	}
	s.verified, s.live = true, false
	a.saveLater(o)
	return nil
}

// CheckoutPay is the customer paying an order from the checkout page.
func (a *App) CheckoutPay(ctx context.Context, orderID string, in Input) (Order, error) {
	a.gmu.Lock()
	o, ok := a.orders[orderID]
	a.gmu.Unlock()
	if !ok {
		return Order{}, ErrNotFound
	}
	m, ok := a.merchant(o.MerchantID)
	if !ok {
		return Order{}, ErrNotFound
	}
	a.syncOrder(o)
	a.gmu.Lock()
	switch {
	case o.Status == "PAID" || o.Status == "PROCESSING":
		cp := *o
		a.gmu.Unlock() // a second attempt now could charge twice
		return cp, fmt.Errorf("%w: this order is already paid or being confirmed", ErrConflict)
	case o.Status == "EXPIRED" || o.Status == "REVERSED" || o.Status == "CANCELLED":
		cp := *o
		a.gmu.Unlock()
		return cp, fmt.Errorf("%w: this order can no longer be paid", ErrConflict)
	case a.cfg.Gateway.OTPRequired && !o.otp.verified:
		cp := *o
		a.gmu.Unlock()
		return cp, fmt.Errorf("%w: verify your phone first", ErrInvalid)
	}
	a.gmu.Unlock()
	if a.beforeAttempt != nil {
		a.beforeAttempt() // a test seam: lets a test cancel in the gap between the check above and the attempt below
	}
	if name := a.railFor(o.Currency, o.Test); name != "upi" { // another rail (ADR-069); Currency and Test never change
		r := a.rail(name)
		if r == nil {
			return Order{}, fmt.Errorf("%w: no payment rail takes this order", ErrConflict)
		}
		return a.payByRail(ctx, o, m, r, in.From)
	}
	if strings.EqualFold(in.From, m.VPA) {
		return Order{}, fmt.Errorf("%w: you cannot pay yourself", ErrInvalid)
	}
	if in.agentID == "" { // an agent's token (ADR-088) is checked by the payer's bank against the reserve instead
		if err := a.checkDevice(ctx, in.From); err != nil { // a bound payer confirms on their device (ADR-058)
			return Order{}, err
		}
	}
	in.To, in.Amount, in.Note = m.VPA, rupees(o.Amount), "Order "+o.OrderID
	if _, err := a.checkInput(in); err != nil {
		return Order{}, err
	}
	id, err := a.newTxnID(in.From)
	if err != nil {
		return Order{}, err
	}
	// The attempt, with the transaction id the payment will use, is saved before the
	// payment is sent. If the PSP dies in between, the attempt is found after the restart
	// and looked up at the switch; sending first would risk money moved with no order for it.
	a.gmu.Lock()
	// A cancel may have landed since the check above; this one is the one that counts, because
	// it and CancelOrder both run under gmu: either the attempt is recorded first (and the
	// cancel is refused) or the cancel is first (and no attempt is made).
	if o.Status == "CANCELLED" {
		cp := *o
		a.gmu.Unlock()
		return cp, fmt.Errorf("%w: this order can no longer be paid", ErrConflict)
	}
	for _, at := range o.Attempts { // two checkouts at once must not both pass the check above
		if at.State == "SUCCESS" || (at.State != stateAbandoned && !isFinal(at.State)) {
			cp := *o
			a.gmu.Unlock()
			return cp, fmt.Errorf("%w: this order is already paid or being confirmed", ErrConflict)
		}
	}
	o.Attempts = append(o.Attempts, Attempt{TxnID: id.String(), State: "SENDING", At: a.now(), Payer: in.From, Agent: in.agentID, Logged: a.state() != nil && !o.Test})
	if err := a.save(o); err != nil {
		o.Attempts = o.Attempts[:len(o.Attempts)-1]
		a.gmu.Unlock()
		return Order{}, fmt.Errorf("could not save the attempt: %w", err)
	}
	a.byTxn[id.String()] = o
	test := o.Test
	a.gmu.Unlock()
	if test {
		ctx = inSandbox(ctx) // a test order never reaches the real switch
	}
	if _, err := a.payWith(ctx, in, id); err != nil {
		a.gmu.Lock()
		o.Attempts[len(o.Attempts)-1].State = stateAbandoned // nothing was sent
		a.saveLater(o)
		a.gmu.Unlock()
		return Order{}, err
	}
	a.syncOrder(o)
	a.gmu.Lock()
	defer a.gmu.Unlock()
	return *o, nil
}

// publicOrder is what the checkout page may see: no merchant reference, no payment ids.
func (a *App) publicOrder(o Order) map[string]any {
	link, _ := a.OrderLink(o.ID) // takes gmu itself, so before the lock below
	a.gmu.Lock()
	defer a.gmu.Unlock()
	cur := a.orders[o.ID]
	v := map[string]any{"id": o.ID, "merchant": o.Merchant, "amount": FormatMoney(o.Currency, o.Amount), "currency": currencyOf(o.Currency), "note": o.Note, "status": o.Status, "message": o.Message,
		"expiresAt": o.ExpiresAt, "returnUrl": o.ReturnURL, "otpRequired": a.cfg.Gateway.OTPRequired, "otpVerified": cur != nil && cur.otp.verified, "test": o.Test}
	if m, ok := a.merchant(o.MerchantID); ok {
		if b := brandOf(m); b != nil {
			v["brand"] = b
		}
		if t := receiptText(m, o); t != "" && o.Status == "PAID" {
			v["receipt"] = t
		}
	}
	if link != "" {
		v["upiLink"] = link
	}
	v["form"] = "upi" // what checkout asks the payer for (ADR-069)
	if r := a.rail(a.railFor(o.Currency, o.Test)); r != nil {
		v["form"] = r.Form()
	}
	return v
}

func (a *App) gatewayRoutes(mux *http.ServeMux, sub *static.Files) {
	mux.HandleFunc("GET /checkout/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		sub.Serve(w, r, "checkout.html")
	})
	if au := a.cfg.Gateway.Auth; au != nil {
		au.Routes(mux)
	}
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		pageHeaders(w)
		sub.Serve(w, r, "login.html")
	})
	mux.HandleFunc("GET /console", func(w http.ResponseWriter, r *http.Request) {
		// Only a signed-in person (password and second factor) gets the page: never framed, never cached, no referrer.
		pageHeaders(w)
		au := a.cfg.Gateway.Auth
		if au == nil {
			http.Error(w, "sign-in is not set up on this server", http.StatusServiceUnavailable)
			return
		}
		if _, ok := au.FromRequest(r); !ok {
			http.Redirect(w, r, "/login?next=/console", http.StatusSeeOther)
			return
		}
		sub.Serve(w, r, "console.html")
	})
	// The first-sign-in questions are a popup on the console now (ADR-086); an old link lands there.
	mux.HandleFunc("GET /welcome", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/console", http.StatusSeeOther) })
	// The console was called the dashboard until ADR-097; old links and bookmarks still land on it.
	mux.HandleFunc("GET /dashboard", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/console", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /sdk/pay.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		sub.Serve(w, r, "pay.js")
	})
	auth := func(w http.ResponseWriter, r *http.Request) (Merchant, bool) {
		key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			// No key: a signed-in person of a shop (both factors done) acts as that shop.
			if au := a.cfg.Gateway.Auth; au != nil {
				if sess, ok := au.FromRequest(r); ok {
					if !roleAllows(sess.Role, r.Pattern) {
						writeJSON(w, 403, map[string]string{"error": "Your role (" + sess.Role + ") does not allow this. Ask an owner or admin."})
						return Merchant{}, false
					}
					if m, ok := a.merchant(sess.ShopID); ok {
						if r.Header.Get("X-OpenUPI-Mode") == "test" { // the console's test view
							m.Mode = "test"
						}
						return m, true
					}
				}
			}
			writeJSON(w, 401, map[string]string{"error": "send your API key as Authorization: Bearer <key>"})
			return Merchant{}, false
		}
		m, ok := a.merchantByKey(key)
		if !ok {
			writeJSON(w, 401, map[string]string{"error": "unknown API key"})
			return Merchant{}, false
		}
		v, vok := apiVersion(r)
		noteKey(r, m, v)
		if vok {
			w.Header().Set("OpenUPI-Version", v)
		} else {
			writeJSON(w, 400, map[string]any{"error": "unknown OpenUPI-Version; this server speaks " + strings.Join(APIVersions, ", "), "code": "UNKNOWN_VERSION"})
			return Merchant{}, false
		}
		if m.Scopes != nil && !scopeAllows(m.Scopes, r.Pattern) {
			writeJSON(w, 403, map[string]any{"error": "this restricted key may not do that", "code": "SCOPE_MISSING", "needs": scopeFor(r.Pattern)})
			return Merchant{}, false
		}
		return m, true
	}
	a.acpRoutes(mux, auth)        // ACP checkout sessions for agent platforms (ADR-099)
	a.activationRoutes(mux, auth) // a sandbox shop asks to go live (ADR-101)
	// A payment inside a chat or voice conversation (ADR-089): one call, what to show or say.
	mux.HandleFunc("POST /gw/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in SessionInput
		if !readBody(w, r, &in) {
			return
		}
		out, err := a.createSession(r.Context(), m, in)
		if err != nil && out == nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("POST /gw/v1/orders", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in OrderInput
		if !readBody(w, r, &in) {
			return
		}
		o, err := a.CreateOrder(m, in)
		switch {
		case errors.Is(err, ErrAmountMismatch):
			writeJSON(w, 409, map[string]string{"error": err.Error(), "code": "ORDER_AMOUNT_MISMATCH"})
		case errors.Is(err, ErrNoRail):
			writeJSON(w, 400, map[string]string{"error": strings.TrimPrefix(err.Error(), "CURRENCY_NOT_SUPPORTED: "), "code": "CURRENCY_NOT_SUPPORTED"})
		case errors.Is(err, ErrInvalid):
			writeJSON(w, 400, map[string]string{"error": err.Error()})
		case err != nil:
			writeJSON(w, 500, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, 200, a.merchantView(o))
		}
	})
	a.opsRoutes(mux)
	a.refundRoutes(mux, auth)
	a.keyRoutes(mux, auth)
	a.linkRoutes(mux, auth)
	a.qrOrderRoutes(mux, auth)
	a.approvalRoutes(mux, auth)
	a.shopInfoRoutes(mux, auth)
	a.catalogRoutes(mux, auth)
	a.invoiceRoutes(mux, sub, auth)
	a.subscriptionRoutes(mux, auth)
	a.reportRoutes(mux, auth)
	a.splitRoutes(mux, auth)
	a.disputeRoutes(mux, auth)
	a.apiRoutes(mux, auth)
	a.offerRoutes(mux, auth)
	a.streamRoutes(mux, auth)
	a.requestRoutes(mux, auth)
	a.brandRoutes(mux, auth)
	a.domainRoutes(mux, auth)
	a.ruleRoutes(mux, auth)
	a.appRoutes(mux, auth)
	a.ownerAssistantRoutes(mux, auth)
	a.digestRoutes(mux, auth)
	a.booksRoutes(mux, auth)
	a.invoiceTextRoutes(mux, auth)
	a.suggestRoutes(mux, auth)
	a.supportRoutes(mux)
	a.merchantMCPRoutes(mux, auth)
	a.statusRoutes(mux, sub)
	mux.HandleFunc("POST /gw/v1/orders/{id}/webhooks/{delivery}/resend", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		v, err := a.ResendWebhook(m, r.PathValue("id"), r.PathValue("delivery"))
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, v)
	})
	mux.HandleFunc("POST /gw/v1/orders/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		o, err := a.CancelOrder(m, r.PathValue("id"))
		switch {
		case errors.Is(err, ErrNotCancellable):
			writeJSON(w, 409, map[string]string{"error": err.Error(), "code": "ORDER_NOT_CANCELLABLE", "status": o.Status})
		case err != nil:
			gwErr(w, err)
		default:
			writeJSON(w, 200, a.merchantView(o))
		}
	})
	mux.HandleFunc("GET /gw/v1/webhooks", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		st := strings.ToUpper(r.URL.Query().Get("status"))
		if st != "" && st != "PENDING" && st != "DELIVERED" && st != "ABANDONED" {
			writeJSON(w, 400, map[string]string{"error": "status must be PENDING, DELIVERED or ABANDONED"})
			return
		}
		writeJSON(w, 200, map[string]any{"webhooks": a.Webhooks(m, st)})
	})
	mux.HandleFunc("GET /gw/v1/orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		o, found := a.GetOrder(r.PathValue("id"))
		if !found || !owns(m, &o) {
			writeJSON(w, 404, map[string]string{"error": "order not found"})
			return
		}
		writeJSON(w, 200, a.merchantView(o))
	})
	// Customer side: the order id is the capability, so it is random and long.
	mux.HandleFunc("GET /gw/v1/public/orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		o, found := a.GetOrder(r.PathValue("id"))
		if !found {
			writeJSON(w, 404, map[string]string{"error": "order not found"})
			return
		}
		writeJSON(w, 200, a.publicOrder(o))
	})
	mux.HandleFunc("POST /gw/v1/public/orders/{id}/otp", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Phone, Code string }
		if !readBody(w, r, &in) {
			return
		}
		var err error
		if in.Code != "" {
			err = a.VerifyOTP(r.PathValue("id"), in.Code)
		} else {
			err = a.SendOTP(r.Context(), r.PathValue("id"), in.Phone)
		}
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /gw/v1/public/orders/{id}/pay", func(w http.ResponseWriter, r *http.Request) {
		var in Input
		if !readBody(w, r, &in) {
			return
		}
		o, err := a.CheckoutPay(r.Context(), r.PathValue("id"), in)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, a.publicOrder(o))
	})
}

func (a *App) merchantView(o Order) map[string]any {
	base := a.publicBase(o.MerchantID)
	return map[string]any{"id": o.ID, "orderId": o.OrderID, "amount": FormatMoney(o.Currency, o.Amount), "amountPaise": o.Amount, "currency": currencyOf(o.Currency), "status": o.Status, "message": o.Message, "test": o.Test, "splits": o.Splits,
		"paymentIds": attemptIDs(o.Attempts), "webhooks": o.Webhooks, "amountRefunded": FormatMoney(o.Currency, o.refunded()), "refunds": o.RefundViews, "checkoutUrl": base + "/checkout/" + o.ID, "createdAt": o.CreatedAt, "expiresAt": o.ExpiresAt, "metadata": metaView(o.Metadata),
		"tags": nonNil(o.Tags), "hold": o.Hold, "holdBy": o.HoldBy, "paidByAgent": orderAgent(o)}
}

func gwErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeJSON(w, 404, map[string]string{"error": "order not found"})
	case errors.Is(err, ErrInvalid):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case errors.Is(err, ErrConflict):
		writeJSON(w, 409, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, 502, map[string]string{"error": err.Error()})
	}
}

func attemptIDs(as []Attempt) []string {
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, a.TxnID)
	}
	return out
}

// ShopWebhook is a delivery with the order it belongs to, for the shop's list.
type ShopWebhook struct {
	OrderID string `json:"orderId"` // the shop's own reference
	ID      string `json:"id"`      // the order id here
	WebhookView
}

// Webhooks lists a shop's deliveries, newest first, optionally only those in one status.
func (a *App) Webhooks(m Merchant, status string) []ShopWebhook {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	out := []ShopWebhook{}
	for _, o := range a.orders {
		if !owns(m, o) {
			continue
		}
		for _, d := range o.hooks {
			if d.app != "" {
				continue
			}
			if v := d.view(); status == "" || v.Status == status {
				out = append(out, ShopWebhook{OrderID: o.OrderID, ID: o.ID, WebhookView: v})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].DeliveryID > out[j].DeliveryID
	})
	if len(out) > 200 {
		out = out[:200]
	}
	return out
}

// ResendWebhook puts a delivery that is pending or was abandoned back in the queue, to be tried
// now with the same body and delivery id, and gives it a fresh hour. A delivered one is refused:
// the shop already has it, and dedupes on the delivery id.
func (a *App) ResendWebhook(m Merchant, orderID, deliveryID string) (WebhookView, error) {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	o, ok := a.orders[orderID]
	if !ok || !owns(m, o) {
		return WebhookView{}, ErrNotFound
	}
	for _, d := range o.hooks {
		if d.id != deliveryID || d.app != "" {
			continue
		}
		if d.done {
			return WebhookView{}, fmt.Errorf("%w: that webhook was already delivered", ErrConflict)
		}
		d.gaveUp, d.made, d.next = false, a.now(), a.now()
		a.saveLater(o)
		return d.view(), nil
	}
	return WebhookView{}, ErrNotFound
}

// pageHeaders are for pages that show a shop's data or take a password.
func pageHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; form-action 'none'; base-uri 'none'")
}

// Package app is the PSP: the payer-facing side of the network. It holds the
// customer's payment history, sends payments to the switch, and receives the
// switch's status callbacks. It is a demo PSP; it has no accounts of its own
// and never sees balances, which stay at the banks.
package app

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ayushks1ngh/npci/agent/mcp"
	"github.com/ayushks1ngh/npci/core/static"
	"github.com/ayushks1ngh/npci/psp/authn"
	"hash/fnv"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/core/txnid"
)

//go:embed web
var web embed.FS

// webFiles is the embedded pages and scripts, compressed and tagged once per process (core/static).
var webFiles = sync.OnceValue(func() *static.Files {
	s := static.Must(fs.Sub(web, "web"))
	s.PagePolicy = PagePolicy
	return s
})

// PagePolicy is the security policy of every page that does not set its own (ADR-080). Pages
// carry no inline script, so only this site's script files run. Images may come from any https
// address, for a shop's logo. No frame-ancestors: shops embed checkout (ADR-065).
const PagePolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: https:; connect-src 'self'; object-src 'none'; base-uri 'none'"

// User is a demo customer the page can pay as.
type User struct {
	VPA  string `json:"vpa"`
	Name string `json:"name"`
}

// Payment is one payment as the customer sees it.
type Payment struct {
	TxnID     string    `json:"txnId"`
	MsgID     string    `json:"msgId"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Amount    int64     `json:"amount"` // minor units
	Note      string    `json:"note,omitempty"`
	Sandbox   bool      `json:"sandbox,omitempty"` // test mode: went to the simulated switch (ADR-048)
	Lite      bool      `json:"lite,omitempty"`    // paid from the Lite balance, with no PIN (ADR-059)
	Agent     string    `json:"agent,omitempty"`   // the AI agent that asked for it, from its reserve (ADR-087)
	State     string    `json:"state"`
	Code      string    `json:"code,omitempty"`
	Message   string    `json:"message"`
	Error     string    `json:"error,omitempty"`
	Seq       int64     `json:"seq"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`

	// answered: the state came from the switch's reply, which carries no seq.
	answered bool
	pin      []byte
	reserve  string // the agent's reserve at the payer's bank

	sends  int       // times it was sent to the switch
	sentAt time.Time // the last of them
	closed bool      // the switch never had it, so no money moved; it must never be sent again
	// restored: read from the store after a restart, so its PIN is gone and only the switch knows more.
	restored bool
}

// Config is the PSP's wiring.
type Config struct {
	ID   string // participant id sent to the switch, for example psp-alpha
	Cell uint   // cell the switch serves, when Cells is empty
	// Cells are the cells this PSP spreads payers over, behind a cell router.
	// A payer is always served by the same cell (see cellFor); a retry keeps its
	// id and so its cell.
	Cells   []uint
	Users   []User
	Timeout time.Duration // how long to wait for the switch's reply
	Keep    int           // payments remembered
	// HandlerOptions apply to the callback service the switch calls, for
	// example the check that a signed callback names the sender in its header.
	HandlerOptions []connect.HandlerOption
	// Gateway is the merchant side (ADR-032); the zero value serves no merchants.
	Gateway GatewayConfig
	// HomeURL, when set, is where this server's home page sends people (SITE_URL, ADR-097): the
	// public landing page, so the app's own address shows the same front door as the website.
	HomeURL string
	// Assistant is the payer assistant (ADR-034); the zero value uses the built-in rule-based planner.
	Assistant AssistantConfig
	// Device lets payers lock their address to a phone passkey (ADR-058); empty is off.
	Device DeviceConfig
}

// App is the PSP.
type App struct {
	cfg             Config
	switchc         openupiv1connect.SwitchServiceClient
	sandboxc        openupiv1connect.SwitchServiceClient // test mode: the simulated switch (ADR-048)
	dev             deviceState
	streams         hookStreams   // test webhooks for `agentgrid listen` (ADR-062)
	reqlog          requestLog    // keyed API calls per shop (ADR-063)
	notices         statusNotices // the operator's words on the status page (ADR-063)
	swSeen          atomic.Int64  // when the status page last asked the switch, and what it found
	swDown          atomic.Bool
	brands          brandStore  // each shop's own look and receipt (ADR-066)
	domains         domainStore // each shop's own address for its customer pages (ADR-066)
	rails           []Rail      // ways money moves besides UPI (ADR-069)
	rules           ruleStore   // shops' "when this, then that" rules (ADR-070)
	apps            appStore    // third-party apps and where they are installed (ADR-071)
	followDismissed dismissed   // follow-ups a person dismissed (ADR-073)
	mcpOnce         sync.Once   // the merchant MCP server (ADR-077)
	mcpSrv          *mcp.Server
	mcpAudit        shopAudit
	agents          agentStore             // AI agents payers let spend from a reserve (ADR-087)
	agentX          agentExtras            // their approvals, one-time tokens and evidence (ADR-088)
	x402v2          x402Settled            // x402 v2 settlements, by token (ADR-099)
	acp             acpStore               // ACP checkout sessions (ADR-099)
	activations     map[string]*Activation // requests to go live, by shop (ADR-101); under gmu
	agentMCPOnce    sync.Once              // their MCP server (ADR-091)
	books           booksStore             // bills a shop owes, decided by people (ADR-092)
	agentMCPSrv     *mcp.Server
	now             func() time.Time

	mu       sync.Mutex
	payments map[string]*Payment
	collects map[string]*CollectItem
	mandates map[string]*MandateItem

	gmu           waitMutex // guards the gateway's orders; never held while taking mu
	orders        map[string]*Order
	open          map[string]*Order     // orders the tick has work for: a small part of them all
	owing         map[string]*Order     // orders with a webhook still to deliver
	swept         time.Time             // when open and owing were last rebuilt from every order
	sending       map[string]int        // webhooks on their way now, by receiver
	hookWake      chan struct{}         // a webhook was queued
	byRef         map[string]string     // merchant id + "/" + merchant order id -> order id
	byTxn         map[string]*Order     // a payment attempt's transaction id -> its order
	gkeys         map[string]*KeyRecord // keys shops issued themselves, by hash
	shops         shopRegistry          // shops made at sign-up (ADR-096)
	retire        map[string]time.Time  // merchant id -> when the key in the operator's file stops working
	links         map[string]*Link
	afterLinkSnap func() // nil outside tests
	beforeAttempt func() // nil outside tests: runs in CheckoutPay after its first status check, before the attempt is recorded
	asks          askLimiter
	linkRef       map[string]string // merchant id + "/" + the shop's link id -> link id
	shopSettings  map[string]*ShopSettings
	refundReqs    map[string]*RefundRequest // by request id, which is also the refund id
	customers     map[string]*Customer
	products      map[string]*Product
	invoices      map[string]*Invoice
	plans         map[string]*SubPlan
	subs          map[string]*Subscription
	sellers       map[string]*Seller
	offers        map[string]*Offer

	saver stateSaver // what must survive a crash (ADR-109)

	svc *servicesState // bills, scheduled payments and points (ADR-037)
	m   instruments    // what this PSP counts (ADR-107)
}

// New builds a PSP that talks to the switch through sw. A nil clock means time.Now.
func New(cfg Config, sw openupiv1connect.SwitchServiceClient, now func() time.Time) *App {
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.Keep == 0 {
		cfg.Keep = 200
	}
	if now == nil {
		now = time.Now
	}
	return &App{cfg: cfg, switchc: sw, sandboxc: newSandboxClient(now), now: now, payments: map[string]*Payment{}, collects: map[string]*CollectItem{}, mandates: map[string]*MandateItem{}, orders: map[string]*Order{}, open: map[string]*Order{}, owing: map[string]*Order{}, sending: map[string]int{}, hookWake: make(chan struct{}, 1), byRef: map[string]string{}, byTxn: map[string]*Order{}, gkeys: map[string]*KeyRecord{}, retire: map[string]time.Time{}, links: map[string]*Link{}, linkRef: map[string]string{}, shopSettings: map[string]*ShopSettings{}, refundReqs: map[string]*RefundRequest{}, customers: map[string]*Customer{}, products: map[string]*Product{}, invoices: map[string]*Invoice{}, plans: map[string]*SubPlan{}, subs: map[string]*Subscription{}, sellers: map[string]*Seller{}, offers: map[string]*Offer{}, svc: newServicesState(), dev: deviceState{keys: map[string][]authn.Passkey{}, challenges: map[string]devChallenge{}},
		rails: append(append([]Rail{}, cfg.Gateway.Rails...), &SEPASandbox{Now: now})} // rails beyond UPI (ADR-069); the sandbox takes test mode only
}

// Input is a payment request from the customer.
type Input struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"` // rupees as typed, for example "250.50"
	PIN    string `json:"pin"`
	Note   string `json:"note"`
	// Lite pays from the payer's Lite balance with no PIN (ADR-059). Only for an address
	// locked to this device, which proves itself with every payment.
	Lite bool `json:"lite,omitempty"`
	// Set only by the agent API (ADR-087), never from JSON: a payment an AI agent asked for, from
	// its reserve at the payer's bank, with no PIN.
	agentID, reserveID string
}

// newTxnID makes an id in the cell that serves payer.
func (a *App) newTxnID(payer string) (txnid.ID, error) {
	return a.newTxnIDIn(a.cellFor(payer))
}

func (a *App) newTxnIDIn(cell txnid.Cell) (txnid.ID, error) {
	return txnid.New(cell, a.now(), rand.Reader)
}

// cellFor picks the cell for a payer, and always the same one. A payer's risk
// state (velocity counters, limits) lives in the cell that sees their payments,
// so spreading one payer over several cells would let them exceed a limit by
// splitting their attempts. Different payers spread evenly. The trade-off: if
// a payer's cell is down, that payer's payments fail rather than move to a cell
// that knows nothing of their recent activity.
func (a *App) cellFor(payer string) txnid.Cell {
	if len(a.cfg.Cells) == 0 {
		return txnid.Cell(a.cfg.Cell)
	}
	cells := append([]uint(nil), a.cfg.Cells...)
	sort.Slice(cells, func(i, j int) bool { return cells[i] < cells[j] }) // order must not depend on configuration order
	h := fnv.New32a()
	h.Write([]byte(payer))
	return txnid.Cell(cells[int(h.Sum32())%len(cells)])
}

// ErrInvalid is returned for input the customer must fix.
var ErrInvalid = errors.New("invalid payment")

// ParseAmount turns "250.5" into 25050 minor units without floating point.
func ParseAmount(s string) (int64, error) {
	s = strings.TrimSpace(s)
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" && frac == "" || len(frac) > 2 || strings.ContainsAny(s, "+-eE ") {
		return 0, fmt.Errorf("%w: amount must look like 250 or 250.50", ErrInvalid)
	}
	var n int64
	for _, r := range whole + frac + strings.Repeat("0", 2-len(frac)) {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("%w: amount must look like 250 or 250.50", ErrInvalid)
		}
		if n > (1<<62)/10 {
			return 0, fmt.Errorf("%w: amount is too large", ErrInvalid)
		}
		n = n*10 + int64(r-'0')
	}
	if n <= 0 {
		return 0, fmt.Errorf("%w: amount must be more than zero", ErrInvalid)
	}
	return n, nil
}

// checkInput validates what a customer typed and returns the amount in minor units.
func (a *App) checkInput(in Input) (int64, error) {
	amt, err := ParseAmount(in.Amount)
	if err != nil {
		return 0, err
	}
	if !strings.Contains(in.From, "@") || !strings.Contains(in.To, "@") {
		return 0, fmt.Errorf("%w: a VPA looks like name@bank", ErrInvalid)
	}
	if in.agentID != "" { // the payer's bank checks the reserve; there is no PIN to ask for
		return amt, nil
	}
	if in.Lite {
		if amt > LiteMaxPayment {
			return 0, fmt.Errorf("%w: Lite pays at most ₹500 at a time; pay with your PIN instead", ErrInvalid)
		}
		return amt, nil
	}
	if in.PIN == "" {
		return 0, fmt.Errorf("%w: enter your PIN", ErrInvalid)
	}
	return amt, nil
}

// Pay creates a payment and sends it to the switch. If the switch does not
// answer in time the payment is returned with an Error and can be retried: a
// retry reuses the same txnId and msgId, so the switch cannot pay twice.
func (a *App) Pay(ctx context.Context, in Input) (Payment, error) {
	id, err := a.newTxnID(in.From)
	if err != nil {
		return Payment{}, err
	}
	return a.payChecked(ctx, in, id)
}

// payChecked is Pay with the transaction id chosen by the caller.
func (a *App) payChecked(ctx context.Context, in Input, id txnid.ID) (Payment, error) {
	if _, err := a.checkInput(in); err != nil {
		return Payment{}, err
	}
	if in.Lite && !a.liteAllowed(in.From) {
		return Payment{}, fmt.Errorf("%w: %v", ErrInvalid, ErrLiteNeedsDevice)
	}
	if err := a.checkDevice(ctx, in.From); err != nil { // a bound address needs its device too (ADR-058)
		return Payment{}, err
	}
	return a.payWith(ctx, in, id)
}

// payWith is Pay with the transaction id chosen by the caller, who may have saved
// it first (the merchant gateway does). It is not reachable from the JSON API,
// so a customer cannot choose an id.
func (a *App) payWith(ctx context.Context, in Input, id txnid.ID) (Payment, error) {
	amt, err := a.checkInput(in)
	if err != nil {
		return Payment{}, err
	}
	p := &Payment{TxnID: id.String(), MsgID: "m1", From: in.From, To: in.To, Amount: amt, Note: in.Note,
		State: "SENDING", CreatedAt: a.now(), UpdatedAt: a.now(), pin: []byte(in.PIN), Sandbox: isSandbox(ctx), Lite: in.Lite,
		Agent: in.agentID, reserve: in.reserveID}
	if in.Lite || in.agentID != "" {
		p.pin = nil // a Lite or agent payment carries no PIN at all
	}
	p.Message = explain(p)
	a.mu.Lock()
	if _, again := a.payments[p.TxnID]; !again { // the same id is the same payment, whoever asks
		a.payments[p.TxnID] = p
		a.trim()
	}
	a.mu.Unlock()
	return a.send(ctx, p.TxnID)
}

// Retry sends the same payment again with the same ids.
func (a *App) Retry(ctx context.Context, txn string) (Payment, error) {
	if _, err := a.recall(txn); err != nil {
		return Payment{}, err
	}
	a.mu.Lock()
	p, ok := a.payments[txn]
	// After a restart the PIN is gone: sent again without it the bank could only refuse, so the switch is asked instead.
	ask := ok && p.restored && len(p.pin) == 0 && !p.Lite && p.reserve == ""
	a.mu.Unlock()
	if !ok {
		return Payment{}, ErrNotFound
	}
	if ask {
		return a.Refresh(ctx, txn)
	}
	return a.send(ctx, txn)
}

// ErrNotFound is returned for an unknown transaction.
var ErrNotFound = errors.New("payment not found")

// send stores the payment and then sends it. An error means this call sent nothing.
func (a *App) send(ctx context.Context, txn string) (Payment, error) {
	a.mu.Lock()
	sent := a.payments[txn]
	if sent == nil { // dropped from memory by many newer ones
		a.mu.Unlock()
		return Payment{}, ErrNotFound
	}
	if sent.closed { // the customer was told it is over, and may have paid another way
		defer a.mu.Unlock()
		return *sent, nil
	}
	sent.sends++
	sent.sentAt = a.now()
	p := *sent
	a.mu.Unlock()
	if err := a.keepPayment(txn); err != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		if sent.sends--; sent.sends == 0 {
			delete(a.payments, txn)
		}
		return Payment{}, err
	}
	defer a.keepPayment(txn) // the answer, once the lock below is free

	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	resp, err := a.switchFor(p.Sandbox).Pay(ctx, connect.NewRequest(&openupiv1.PayRequest{
		Header:   &openupiv1.Header{ApiVersion: "v1", TxnId: p.TxnID, MsgId: p.MsgID, ParticipantId: a.cfg.ID},
		PayerVpa: p.From, PayeeVpa: p.To,
		Amount:            &openupiv1.Amount{MinorUnits: p.Amount, Currency: "INR"},
		EncryptedPinBlock: p.pin, Note: p.Note, Lite: p.Lite, ReserveId: p.reserve, AgentId: p.Agent,
	}))

	a.mu.Lock()
	defer a.mu.Unlock()
	cur := a.payments[txn]
	if cur == nil { // trimmed while in flight
		cur = &p
	}
	cur.UpdatedAt = a.now()
	if switchBusy(err) && cur.sends == 1 {
		neverStarted(cur, "SWITCH_BUSY")
	} else if err != nil {
		// No answer is not a failure: the payment may have gone through.
		cur.Error = err.Error()
		if cur.State == "SENDING" {
			cur.State = "UNKNOWN"
		}
	} else {
		cur.Error, cur.answered = "", true
		cur.State, cur.Code = short(resp.Msg.State.String(), "TXN_STATE_"), short(resp.Msg.Code.String(), "RESPONSE_CODE_")
	}
	cur.Message = explain(cur)
	return *cur, nil
}

// switchBusy reports the switch's refusal to start a payment because it has too
// many in progress (ADR-107). That call recorded nothing. It settles a payment
// only when it was the only call: an earlier one may have been accepted.
func switchBusy(err error) bool {
	return err != nil && connect.CodeOf(err) == connect.CodeResourceExhausted
}

// neverStarted ends a payment the switch has no record of and never will.
func neverStarted(p *Payment, code string) {
	p.State, p.Code, p.Error, p.closed = "DECLINED", code, "", true
}

// Refresh asks the switch for the current state.
func (a *App) Refresh(ctx context.Context, txn string) (Payment, error) {
	if _, err := a.recall(txn); err != nil {
		return Payment{}, err
	}
	a.mu.Lock()
	p, ok := a.payments[txn]
	a.mu.Unlock()
	if !ok {
		return Payment{}, ErrNotFound
	}
	a.mu.Lock()
	sandbox := p.Sandbox
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	resp, err := a.switchFor(sandbox).GetTxnStatus(ctx, connect.NewRequest(&openupiv1.GetTxnStatusRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", TxnId: txn, MsgId: fmt.Sprintf("s%d", a.now().UnixNano()), ParticipantId: a.cfg.ID},
	}))
	changed := false
	defer func() {
		if changed {
			_ = a.keepPayment(txn)
		}
	}()
	a.mu.Lock()
	defer a.mu.Unlock()
	was := *p
	defer func() {
		changed = was.State != p.State || was.Code != p.Code || was.answered != p.answered || was.closed != p.closed
	}()
	last := p.sentAt
	if last.IsZero() {
		last = p.CreatedAt
	}
	switch {
	case connect.CodeOf(err) == connect.CodeNotFound && !p.answered && p.Seq == 0 && !isFinal(p.State) && a.now().Sub(last) > a.attemptGrace():
		// The switch never received it, for example because it was down, and the call
		// that carried it ended long ago. Without this the order it pays for would say
		// "being confirmed" for ever and could not be paid.
		neverStarted(p, "NEVER_STARTED")
	case err != nil:
		p.Error = err.Error()
	default:
		p.Error, p.answered = "", true
		p.State, p.Code = short(resp.Msg.State.String(), "TXN_STATE_"), short(resp.Msg.Code.String(), "RESPONSE_CODE_")
	}
	p.UpdatedAt = a.now()
	p.Message = explain(p)
	return *p, nil
}

// NotifyStatus implements PspCallbackService. The switch retries and may
// deliver out of order, so only a higher seq changes anything, and a late
// early-stage update never replaces a final answer the switch already gave.
func (a *App) NotifyStatus(_ context.Context, req *connect.Request[openupiv1.NotifyStatusRequest]) (*connect.Response[openupiv1.NotifyStatusResponse], error) {
	n := req.Msg
	reply := connect.NewResponse(&openupiv1.NotifyStatusResponse{Header: &openupiv1.Header{ApiVersion: "v1", TxnId: n.GetHeader().GetTxnId(), MsgId: n.GetHeader().GetMsgId(), ParticipantId: a.cfg.ID}})
	defer a.gwTouch(n.GetHeader().GetTxnId()) // runs after the unlock below
	changed := false
	defer func() {
		if changed {
			_ = a.keepPayment(n.GetHeader().GetTxnId())
		}
	}()
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.payments[n.GetHeader().GetTxnId()]
	if !ok || n.Seq <= p.Seq {
		return reply, nil // not ours, or already seen
	}
	state := short(n.State.String(), "TXN_STATE_")
	if p.answered && p.Seq == 0 && isFinal(p.State) && !isFinal(state) {
		return reply, nil
	}
	p.Seq, p.State, p.Code = n.Seq, state, short(n.Code.String(), "RESPONSE_CODE_")
	p.UpdatedAt = a.now()
	p.Message = explain(p)
	changed = true
	return reply, nil
}

// List returns payments, newest first.
func (a *App) List() []Payment {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Payment, 0, len(a.payments))
	for _, p := range a.payments {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].TxnID > out[j].TxnID
	})
	return out
}

func (a *App) trim() {
	if len(a.payments) <= a.cfg.Keep {
		return
	}
	var oldest *Payment
	for _, p := range a.payments {
		if oldest == nil || p.CreatedAt.Before(oldest.CreatedAt) {
			oldest = p
		}
	}
	delete(a.payments, oldest.TxnID)
}

func short(s, prefix string) string { return strings.TrimPrefix(s, prefix) }

func isFinal(state string) bool {
	switch state {
	case "SUCCESS", "DECLINED", "FAILED", "REVERSED":
		return true
	}
	return false
}

// explain says in plain words what a customer should understand.
func explain(p *Payment) string {
	switch p.State {
	case "SENDING":
		return "Sending to the switch."
	case "UNKNOWN":
		return "No answer yet. Your money may or may not have moved; retry is safe and cannot pay twice."
	case "SUCCESS":
		return "Paid."
	case "DEEMED":
		return "Pending. The result is not known yet and is being confirmed with the banks. Do not pay again."
	case "REVERSED":
		return "Payment did not complete and your money was returned."
	case "DECLINED", "FAILED":
		return codeText(p.Code)
	}
	return "In progress."
}

func codeText(code string) string {
	switch code {
	case "INVALID_VPA":
		return "One of the payment addresses does not exist."
	case "INSUFFICIENT_FUNDS":
		return "Not enough money in the account."
	case "LIMIT_EXCEEDED":
		return "This amount is over the allowed limit."
	case "RISK_DECLINED":
		return "The payment was declined for safety reasons."
	case "WRONG_PIN":
		return "Wrong PIN."
	case "PIN_ATTEMPTS_EXCEEDED":
		return "Too many wrong PIN attempts. Try again later."
	case "ACCOUNT_BLOCKED":
		return "The account is blocked."
	case "COLLECT_EXPIRED":
		return "This request has expired."
	case "COLLECT_DECLINED":
		return "The request was declined."
	case "COLLECT_NOT_PENDING":
		return "This request has already been answered."
	case "MANDATE_INVALID":
		return "That standing authorisation is not valid (it may be revoked, expired, or not yours)."
	case "MANDATE_LIMIT_EXCEEDED":
		return "This is more than the authorised amount."
	case "MANDATE_TOO_SOON":
		return "A payment was already taken for this period."
	case "MANDATE_NOT_PENDING":
		return "This request has already been answered."
	case "BANK_UNAVAILABLE":
		return "The bank is not reachable right now."
	case "SWITCH_BUSY":
		return "The payment network is busy. No money has moved. Please try again in a moment."
	case "NEVER_STARTED":
		return "The payment never started, so no money has moved. You can pay again."
	}
	return "The payment did not go through (" + code + ")."
}

// UIHandler is Handler without the switch's callback service: the page and the
// JSON API only. A deployment that puts the participant port behind mutual TLS
// serves this one on a second, plain port for the people-facing ingress, so the
// protocol endpoints never take a request that did not come through mTLS.
func (a *App) UIHandler() http.Handler {
	h := a.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The operator summary is for the back office over the protocol port, never for the ingress.
		if strings.HasPrefix(r.URL.Path, "/openupi.") || strings.HasPrefix(r.URL.Path, "/gw/ops/") {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// Handler serves the page, the JSON API and the switch's callback service.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	sub := webFiles()
	mux.Handle("/", orNotFound(sub))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.HomeURL != "" {
			http.Redirect(w, r, a.cfg.HomeURL, http.StatusFound)
			return
		}
		sub.Serve(w, r, "landing.html")
	})
	mux.HandleFunc("GET /app", func(w http.ResponseWriter, r *http.Request) { sub.Serve(w, r, "index.html") })
	// The payer app installs as a PWA (ADR-056).
	mux.HandleFunc("GET /manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/manifest+json")
		sub.Serve(w, r, "manifest.webmanifest")
	})
	// The API reference (ADR-060): the OpenAPI description and a page that reads it.
	mux.HandleFunc("GET /openapi.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		sub.Serve(w, r, "openapi.json")
	})
	mux.HandleFunc("GET /docs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		sub.Serve(w, r, "docs.html")
	})
	mux.HandleFunc("GET /sw.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache") // a new worker is picked up on the next visit
		sub.Serve(w, r, "sw.js")
	})
	mux.HandleFunc("GET /merchant", func(w http.ResponseWriter, r *http.Request) { sub.Serve(w, r, "merchant.html") })
	path, h := openupiv1connect.NewPspCallbackServiceHandler(a, a.cfg.HandlerOptions...)
	mux.Handle(path, h)

	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"pspId": a.cfg.ID, "users": a.cfg.Users})
	})
	mux.HandleFunc("GET /api/payments", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, a.List()) })
	mux.HandleFunc("POST /api/payments", func(w http.ResponseWriter, r *http.Request) {
		var in Input
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad request"})
			return
		}
		p, err := a.Pay(r.Context(), in)
		reply(w, p, err)
	})
	mux.HandleFunc("POST /api/payments/{id}/retry", func(w http.ResponseWriter, r *http.Request) {
		p, err := a.Retry(r.Context(), r.PathValue("id"))
		reply(w, p, err)
	})
	mux.HandleFunc("POST /api/payments/{id}/refresh", func(w http.ResponseWriter, r *http.Request) {
		p, err := a.Refresh(r.Context(), r.PathValue("id"))
		reply(w, p, err)
	})
	a.collectRoutes(mux)
	a.mandateRoutes(mux)
	a.gatewayRoutes(mux, sub)
	a.assistantRoutes(mux)
	a.qrRoutes(mux)
	a.deviceRoutes(mux)
	a.liteRoutes(mux)
	a.agentRoutes(mux)
	a.servicesRoutes(mux, sub)
	// Any request may carry a device proof (X-Device-Proof) for the payment it makes.
	logged := a.withDomains(a.withRequestLog(mux))
	return a.measured(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { logged.ServeHTTP(w, withProof(r)) }))
}

func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(v); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad request"})
		return false
	}
	return true
}

func replyItem(w http.ResponseWriter, it CollectItem, err error) {
	switch {
	case errors.Is(err, ErrInvalid):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case errors.Is(err, ErrNotFound):
		writeJSON(w, 404, map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(w, 502, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, 200, it)
	}
}

func reply(w http.ResponseWriter, p Payment, err error) {
	switch {
	case errors.Is(err, ErrInvalid):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case errors.Is(err, ErrNotFound):
		writeJSON(w, 404, map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(w, 500, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, 200, p)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func isInvalid(err error) bool { return errors.Is(err, ErrInvalid) }

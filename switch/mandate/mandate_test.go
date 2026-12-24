package mandate_test

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/switch/collect"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/mandate"
	"github.com/ayushks1ngh/npci/switch/mandate/storetest"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	rcOK       = openupiv1.ResponseCode_RESPONSE_CODE_OK
	rcInvalid  = openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
	rcLimit    = openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_LIMIT_EXCEEDED
	rcNotPend  = openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_NOT_PENDING
	rcWrongPIN = openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN
	rcBankDown = openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE
)

var t0 = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeBank is a bank that holds mandates. It implements orchestrator.Bank
// (unused methods fail loudly) and mandate.BankMandates.
type fakeBank struct {
	orchestrator.Bank
	mu         sync.Mutex
	registered []*openupiv1.RegisterMandateRequest
	cancelled  []*openupiv1.CancelMandateRequest
	pin        string
	down       atomic.Bool
	loseReply  atomic.Bool // the bank registers the mandate, but its reply never arrives
}

func (b *fakeBank) RegisterMandate(_ context.Context, r *openupiv1.RegisterMandateRequest) (*openupiv1.RegisterMandateResponse, error) {
	if b.down.Load() {
		return nil, errors.New("bank down")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.registered = append(b.registered, r)
	if string(r.EncryptedPinBlock) != b.pin {
		return &openupiv1.RegisterMandateResponse{Code: rcWrongPIN}, nil
	}
	if b.loseReply.Load() {
		return nil, errors.New("reply lost")
	}
	return &openupiv1.RegisterMandateResponse{Code: rcOK}, nil
}

func (b *fakeBank) CancelMandate(_ context.Context, r *openupiv1.CancelMandateRequest) (*openupiv1.CancelMandateResponse, error) {
	if b.down.Load() {
		return nil, errors.New("bank down")
	}
	b.mu.Lock()
	b.cancelled = append(b.cancelled, r)
	b.mu.Unlock()
	return &openupiv1.CancelMandateResponse{Code: rcOK}, nil
}

type fakePayer struct {
	mu    sync.Mutex
	calls []*openupiv1.PayRequest
}

func (p *fakePayer) Pay(_ context.Context, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
	p.mu.Lock()
	p.calls = append(p.calls, r)
	p.mu.Unlock()
	return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_SUCCESS, Code: rcOK}, nil
}

type fakeNotifier struct {
	mu   sync.Mutex
	sent []string
	fail atomic.Bool
}

func (n *fakeNotifier) NotifyMandate(_ context.Context, psp string, _ *openupiv1.NotifyMandateRequest) error {
	if n.fail.Load() {
		return errors.New("psp down")
	}
	n.mu.Lock()
	n.sent = append(n.sent, psp)
	n.mu.Unlock()
	return nil
}

func (n *fakeNotifier) count() int { n.mu.Lock(); defer n.mu.Unlock(); return len(n.sent) }

type world struct {
	svc  *mandate.Service
	bank *fakeBank
	pay  *fakePayer
	not  *fakeNotifier
	clk  *clock
}

func setup(t *testing.T) *world {
	t.Helper()
	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"})
	vpas.Register("gym@gymco", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-gym", Name: "Gym"})
	bank := &fakeBank{pin: "1234"}
	banks := directory.NewBanks()
	banks.Register("bank-a", bank)
	w := &world{bank: bank, pay: &fakePayer{}, not: &fakeNotifier{}, clk: &clock{t: t0}}
	w.svc = mandate.New(mandate.Config{Cell: 1}, mandate.NewMemory(), vpas, banks, w.pay, w.not,
		collect.HandlePSPs{"alpha": "psp-alpha", "gymco": "psp-gym"}, w.clk.now, nil)
	return w
}

func newID(t *testing.T) string {
	t.Helper()
	id, err := txnid.New(1, t0, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return id.String()
}

func hdr(id, msg, psp string) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: "v1", TxnId: id, MsgId: msg, ParticipantId: psp}
}

// The gym asks Alice for a daily mandate of up to ₹300, valid 30 days.
func (w *world) ask(id, msg string) *openupiv1.CreateMandateRequest {
	return &openupiv1.CreateMandateRequest{
		Header: hdr(id, msg, "psp-gym"), PayerVpa: "alice@alpha", PayeeVpa: "gym@gymco",
		MaxAmount:  &openupiv1.Amount{MinorUnits: 30000, Currency: "INR"},
		Frequency:  openupiv1.MandateFrequency_MANDATE_FREQUENCY_DAILY,
		ValidUntil: timestamppb.New(w.clk.now().Add(30 * 24 * time.Hour)), Note: "Gym",
	}
}

func answer(id, msg string, approve bool, pin string) *openupiv1.RespondMandateRequest {
	r := &openupiv1.RespondMandateRequest{Header: hdr(id, msg, "psp-alpha"), Approve: approve}
	if approve {
		r.EncryptedPinBlock = []byte(pin)
	}
	return r
}

func (w *world) active(t *testing.T) string {
	t.Helper()
	id := newID(t)
	if _, err := w.svc.Create(context.Background(), w.ask(id, "c1")); err != nil {
		t.Fatal(err)
	}
	if r, err := w.svc.Respond(context.Background(), answer(id, "r1", true, "1234")); err != nil || r.State != openupiv1.MandateState_MANDATE_STATE_ACTIVE {
		t.Fatalf("activate: %+v %v", r, err)
	}
	return id
}

func exec(id, mandateID, psp string, minor int64) *openupiv1.ExecuteMandateRequest {
	return &openupiv1.ExecuteMandateRequest{Header: hdr(id, "e1", psp), MandateId: mandateID,
		Amount: &openupiv1.Amount{MinorUnits: minor, Currency: "INR"}, Note: "Oct fee"}
}

func TestCreateNotifiesThePayersPSPOnceAndRetriesAreHarmless(t *testing.T) {
	w := setup(t)
	id := newID(t)
	r, err := w.svc.Create(context.Background(), w.ask(id, "c1"))
	if err != nil || r.Code != rcOK || r.State != openupiv1.MandateState_MANDATE_STATE_PENDING {
		t.Fatalf("%+v %v", r, err)
	}
	if w.not.count() != 1 || w.not.sent[0] != "psp-alpha" {
		t.Fatalf("notifications: %v", w.not.sent)
	}
	if again, _ := w.svc.Create(context.Background(), w.ask(id, "c1")); again.Code != rcOK || w.not.count() != 1 {
		t.Fatalf("retry: %+v, %d notifications", again, w.not.count())
	}
	if other, _ := w.svc.Create(context.Background(), w.ask(id, "c2")); other.Code != openupiv1.ResponseCode_RESPONSE_CODE_DUPLICATE {
		t.Fatalf("new msg id: %+v", other)
	}
}

func TestCreateRejectsBadRequests(t *testing.T) {
	w := setup(t)
	for name, mut := range map[string]func(*openupiv1.CreateMandateRequest){
		"zero cap":     func(r *openupiv1.CreateMandateRequest) { r.MaxAmount.MinorUnits = 0 },
		"self":         func(r *openupiv1.CreateMandateRequest) { r.PayeeVpa = r.PayerVpa },
		"no frequency": func(r *openupiv1.CreateMandateRequest) { r.Frequency = 0 },
		"already over": func(r *openupiv1.CreateMandateRequest) { r.ValidUntil = timestamppb.New(t0.Add(-time.Hour)) },
		"no end":       func(r *openupiv1.CreateMandateRequest) { r.ValidUntil = nil },
		"too long": func(r *openupiv1.CreateMandateRequest) {
			r.ValidUntil = timestamppb.New(t0.Add(5 * 366 * 24 * time.Hour))
		},
		"bad txn id":     func(r *openupiv1.CreateMandateRequest) { r.Header.TxnId = "nope" },
		"missing msg id": func(r *openupiv1.CreateMandateRequest) { r.Header.MsgId = "" },
	} {
		r := w.ask(newID(t), "c1")
		mut(r)
		if _, err := w.svc.Create(context.Background(), r); !errors.Is(err, mandate.ErrBadRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	r := w.ask(newID(t), "c1")
	r.PayerVpa = "ghost@alpha"
	if resp, err := w.svc.Create(context.Background(), r); err != nil || resp.Code != openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA {
		t.Fatalf("unknown payer: %+v %v", resp, err)
	}
	if w.not.count() != 0 {
		t.Fatal("a rejected request notified someone")
	}
}

func TestApprovalRegistersTheTermsAtTheBankAndTheBankSeesThePIN(t *testing.T) {
	w := setup(t)
	id := w.active(t)
	r := w.bank.registered[0]
	if r.AccountRef != "acct-alice" || r.MandateId != id || r.PayeeVpa != "gym@gymco" || r.MaxAmount.MinorUnits != 30000 ||
		string(r.EncryptedPinBlock) != "1234" {
		t.Fatalf("registration: %+v", r)
	}
	if r.MinIntervalSeconds != int32((23 * time.Hour).Seconds()) {
		t.Fatalf("daily mandate min interval %ds, want 23h", r.MinIntervalSeconds)
	}
	if !r.ValidFrom.AsTime().Equal(t0) || !r.ValidUntil.AsTime().Equal(t0.Add(30*24*time.Hour)) {
		t.Fatalf("window: %v to %v", r.ValidFrom.AsTime(), r.ValidUntil.AsTime())
	}
	// A retry of the same answer returns the stored result and registers nothing more.
	if again, _ := w.svc.Respond(context.Background(), answer(id, "r1", true, "1234")); again.Code != rcOK || len(w.bank.registered) != 1 {
		t.Fatalf("retry: %+v, %d registrations", again, len(w.bank.registered))
	}
}

func TestAWrongPINLeavesItPendingAndANewAttemptIsANewMessage(t *testing.T) {
	w := setup(t)
	id := newID(t)
	w.svc.Create(context.Background(), w.ask(id, "c1"))
	first, _ := w.svc.Respond(context.Background(), answer(id, "r1", true, "0000"))
	if first.Code != rcWrongPIN || first.State != openupiv1.MandateState_MANDATE_STATE_PENDING {
		t.Fatalf("%+v", first)
	}
	second, _ := w.svc.Respond(context.Background(), answer(id, "r2", true, "1234"))
	if second.Code != rcOK || second.State != openupiv1.MandateState_MANDATE_STATE_ACTIVE {
		t.Fatalf("%+v", second)
	}
	if a, b := w.bank.registered[0].Header.MsgId, w.bank.registered[1].Header.MsgId; a == b {
		t.Fatalf("both attempts used bank message id %q, so the bank would replay the first answer", a)
	}
}

func TestABankThatDoesNotAnswerLeavesItPending(t *testing.T) {
	w := setup(t)
	id := newID(t)
	w.svc.Create(context.Background(), w.ask(id, "c1"))
	w.bank.down.Store(true)
	r, _ := w.svc.Respond(context.Background(), answer(id, "r1", true, "1234"))
	if r.Code != rcBankDown || r.State != openupiv1.MandateState_MANDATE_STATE_PENDING {
		t.Fatalf("%+v", r)
	}
	w.bank.down.Store(false)
	if r, _ := w.svc.Respond(context.Background(), answer(id, "r2", true, "1234")); r.State != openupiv1.MandateState_MANDATE_STATE_ACTIVE {
		t.Fatalf("after the bank came back: %+v", r)
	}
}

func TestConcurrentApprovalsMakeOneActiveMandate(t *testing.T) {
	w := setup(t)
	id := newID(t)
	w.svc.Create(context.Background(), w.ask(id, "c1"))
	var wg sync.WaitGroup
	var active atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := w.svc.Respond(context.Background(), answer(id, "r"+string(rune('a'+i)), true, "1234"))
			if err == nil && r.Code == rcOK {
				active.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if active.Load() != 1 {
		t.Fatalf("%d approvals reported success, want 1", active.Load())
	}
}

func TestDeclineAndExpiry(t *testing.T) {
	w := setup(t)
	a, b := newID(t), newID(t)
	w.svc.Create(context.Background(), w.ask(a, "c1"))
	w.svc.Create(context.Background(), w.ask(b, "c1"))
	if r, _ := w.svc.Respond(context.Background(), answer(a, "r1", false, "")); r.State != openupiv1.MandateState_MANDATE_STATE_DECLINED {
		t.Fatalf("decline: %+v", r)
	}
	if r, _ := w.svc.Respond(context.Background(), answer(a, "r2", true, "1234")); r.Code != rcNotPend || len(w.bank.registered) != 0 {
		t.Fatalf("approving a declined request: %+v, %d registrations", r, len(w.bank.registered))
	}
	w.clk.advance(25 * time.Hour)
	if r, _ := w.svc.Respond(context.Background(), answer(b, "r1", true, "1234")); r.State != openupiv1.MandateState_MANDATE_STATE_EXPIRED || len(w.bank.registered) != 0 {
		t.Fatalf("approving an expired request: %+v", r)
	}
}

func TestExecuteIsOnlyForTheCreatingPSPWithinTheCapOnAnActiveMandate(t *testing.T) {
	w := setup(t)
	id := w.active(t)
	ctx := context.Background()

	r, err := w.svc.Execute(ctx, exec(newID(t), id, "psp-gym", 25000))
	if err != nil || r.Code != rcOK || r.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("execute: %+v %v", r, err)
	}
	p := w.pay.calls[0]
	if p.MandateId != id || p.PayerVpa != "alice@alpha" || p.PayeeVpa != "gym@gymco" || p.Amount.MinorUnits != 25000 ||
		len(p.EncryptedPinBlock) != 0 || p.Header.ParticipantId != "psp-gym" {
		t.Fatalf("payment: %+v", p)
	}
	if r, _ := w.svc.Execute(ctx, exec(newID(t), id, "psp-gym", 30001)); r.Code != rcLimit {
		t.Fatalf("over the cap: %+v", r)
	}
	// Another PSP, and the payer's own PSP, are told the mandate is invalid.
	for _, psp := range []string{"psp-other", "psp-alpha"} {
		if r, _ := w.svc.Execute(ctx, exec(newID(t), id, psp, 100)); r.Code != rcInvalid {
			t.Fatalf("%s: %+v", psp, r)
		}
	}
	if r, _ := w.svc.Execute(ctx, exec(newID(t), newID(t), "psp-gym", 100)); r.Code != rcInvalid {
		t.Fatalf("unknown mandate: %+v", r)
	}
	if _, err := w.svc.Execute(ctx, exec(newID(t), id, "psp-gym", 0)); !errors.Is(err, mandate.ErrBadRequest) {
		t.Fatalf("zero amount: %v", err)
	}
	if n := len(w.pay.calls); n != 1 {
		t.Fatalf("%d payments started, want 1", n)
	}
}

func TestAPendingOrExpiredMandateCannotBeExecuted(t *testing.T) {
	w := setup(t)
	pending := newID(t)
	w.svc.Create(context.Background(), w.ask(pending, "c1"))
	if r, _ := w.svc.Execute(context.Background(), exec(newID(t), pending, "psp-gym", 100)); r.Code != rcInvalid {
		t.Fatalf("pending: %+v", r)
	}
	active := w.active(t)
	w.clk.advance(31 * 24 * time.Hour)
	if r, _ := w.svc.Execute(context.Background(), exec(newID(t), active, "psp-gym", 100)); r.Code != rcInvalid {
		t.Fatalf("past its end date: %+v", r)
	}
	if len(w.pay.calls) != 0 {
		t.Fatalf("%d payments started", len(w.pay.calls))
	}
}

func TestRevokeTellsTheBankFirstAndOnlyThePayersPSPMayDoIt(t *testing.T) {
	w := setup(t)
	id := w.active(t)
	revoke := func(psp, msg string) *openupiv1.RevokeMandateResponse {
		r, err := w.svc.Revoke(context.Background(), &openupiv1.RevokeMandateRequest{Header: hdr(id, msg, psp)})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := revoke("psp-gym", "v1"); r.Code != rcInvalid {
		t.Fatalf("the payee's PSP revoking: %+v", r)
	}
	w.bank.down.Store(true)
	if r := revoke("psp-alpha", "v2"); r.Code != rcBankDown || r.State != openupiv1.MandateState_MANDATE_STATE_ACTIVE {
		t.Fatalf("bank down: %+v (the mandate must stay active so it is not believed revoked)", r)
	}
	w.bank.down.Store(false)
	if r := revoke("psp-alpha", "v3"); r.Code != rcOK || r.State != openupiv1.MandateState_MANDATE_STATE_REVOKED {
		t.Fatalf("revoke: %+v", r)
	}
	if len(w.bank.cancelled) != 1 || w.bank.cancelled[0].MandateId != id || w.bank.cancelled[0].AccountRef != "acct-alice" {
		t.Fatalf("bank cancellations: %+v", w.bank.cancelled)
	}
	if r := revoke("psp-alpha", "v4"); r.Code != rcOK {
		t.Fatalf("revoking twice: %+v", r)
	}
	if r, _ := w.svc.Execute(context.Background(), exec(newID(t), id, "psp-gym", 100)); r.Code != rcInvalid {
		t.Fatalf("execute after revoke: %+v", r)
	}
}

func TestStatusIsOnlyForTheTwoPSPsInvolved(t *testing.T) {
	w := setup(t)
	id := w.active(t)
	for psp, want := range map[string]openupiv1.ResponseCode{"psp-gym": rcOK, "psp-alpha": rcOK, "psp-other": rcInvalid} {
		r, err := w.svc.Status(context.Background(), &openupiv1.GetMandateRequest{Header: hdr(id, "s1", psp)})
		if err != nil || r.Code != want {
			t.Errorf("%s: %+v %v", psp, r, err)
		}
	}
	r, _ := w.svc.Status(context.Background(), &openupiv1.GetMandateRequest{Header: hdr(id, "s2", "psp-gym")})
	if r.State != openupiv1.MandateState_MANDATE_STATE_ACTIVE || r.MaxAmount.MinorUnits != 30000 {
		t.Fatalf("%+v", r)
	}
}

func TestTheSweeperExpiresAndRetriesNotifications(t *testing.T) {
	w := setup(t)
	w.not.fail.Store(true)
	id := newID(t)
	if r, err := w.svc.Create(context.Background(), w.ask(id, "c1")); err != nil || r.Code != rcOK {
		t.Fatalf("a PSP being down must not fail the request: %+v %v", r, err)
	}
	w.not.fail.Store(false)
	if _, again, _ := w.svc.Sweep(context.Background()); again != 1 || w.not.count() != 1 {
		t.Fatalf("renotified %d, delivered %d", again, w.not.count())
	}
	if _, again, _ := w.svc.Sweep(context.Background()); again != 0 {
		t.Fatalf("delivered twice")
	}
	w.clk.advance(25 * time.Hour)
	if expired, _, _ := w.svc.Sweep(context.Background()); expired != 1 {
		t.Fatalf("expired %d", expired)
	}
}

func TestIntervalForEachFrequency(t *testing.T) {
	for f, want := range map[openupiv1.MandateFrequency]time.Duration{
		openupiv1.MandateFrequency_MANDATE_FREQUENCY_DAILY:   23 * time.Hour,
		openupiv1.MandateFrequency_MANDATE_FREQUENCY_WEEKLY:  7*24*time.Hour - time.Hour,
		openupiv1.MandateFrequency_MANDATE_FREQUENCY_MONTHLY: 28*24*time.Hour - time.Hour,
	} {
		if got, ok := mandate.Interval(f); !ok || got != want {
			t.Errorf("%v: %v %v", f, got, ok)
		}
	}
	if _, ok := mandate.Interval(0); ok {
		t.Error("unspecified frequency accepted")
	}
}

func TestMemoryStoreMeetsTheContract(t *testing.T) {
	storetest.Run(t, func(*testing.T) mandate.Store { return mandate.NewMemory() })
}

// Only the PSP of the payer may answer for the payer. The requester's PSP knows
// the id, but it must not be able to decline the mandate or try PINs.
func TestOnlyThePayersPSPMayAnswerAMandate(t *testing.T) {
	w := setup(t)
	id := newID(t)
	if _, err := w.svc.Create(context.Background(), w.ask(id, "c1")); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"psp-gym", "psp-other", ""} {
		req := answer(id, "r1", false, "")
		req.Header.ParticipantId = who
		if _, err := w.svc.Respond(context.Background(), req); !errors.Is(err, mandate.ErrNotFound) {
			t.Fatalf("%q: %v", who, err)
		}
	}
}

// A retry of the registration (the first reply was lost, or the PIN was wrong) must
// carry the same terms as the first, or the bank, which compares them with what it
// already holds, refuses it and the mandate stays pending against an active one.
func TestEveryRegistrationAttemptCarriesTheSameStart(t *testing.T) {
	w := setup(t)
	ctx := context.Background()
	id := newID(t)
	if _, err := w.svc.Create(ctx, w.ask(id, "c1")); err != nil {
		t.Fatal(err)
	}
	w.svc.Respond(ctx, answer(id, "r1", true, "0000")) // wrong PIN: the bank saw the terms
	w.clk.mu.Lock()
	w.clk.t = w.clk.t.Add(3 * time.Minute)
	w.clk.mu.Unlock()
	if r, err := w.svc.Respond(ctx, answer(id, "r2", true, "1234")); err != nil || r.Code != rcOK {
		t.Fatalf("%+v %v", r, err)
	}
	if len(w.bank.registered) != 2 {
		t.Fatalf("%d registrations", len(w.bank.registered))
	}
	a, b := w.bank.registered[0], w.bank.registered[1]
	if !a.ValidFrom.AsTime().Equal(b.ValidFrom.AsTime()) || !a.ValidUntil.AsTime().Equal(b.ValidUntil.AsTime()) || a.MaxAmount.MinorUnits != b.MaxAmount.MinorUnits {
		t.Fatalf("the retry changed the terms: %v and %v", a.ValidFrom.AsTime(), b.ValidFrom.AsTime())
	}
}

// The bank registered the mandate and its reply was lost, and the payer never
// tried again. The switch's record expires; the bank must be told to drop what it
// holds, or it keeps an active mandate the switch will never use.
func TestAMandateWhoseRegistrationReplyWasLostAndNeverRetriedIsCancelledAtTheBankWhenItExpires(t *testing.T) {
	w := setup(t)
	ctx := context.Background()
	id := newID(t)
	if r, err := w.svc.Create(ctx, w.ask(id, "c1")); err != nil || r.Code != rcOK {
		t.Fatalf("create: %+v %v", r, err)
	}
	w.bank.loseReply.Store(true)
	if r, err := w.svc.Respond(ctx, answer(id, "r1", true, "1234")); err != nil || r.Code != openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE {
		t.Fatalf("a lost reply must read as unavailable: %+v %v", r, err)
	}
	if len(w.bank.registered) != 1 || len(w.bank.cancelled) != 0 {
		t.Fatalf("registered %d, cancelled %d", len(w.bank.registered), len(w.bank.cancelled))
	}
	w.clk.advance(7 * 24 * time.Hour)
	w.svc.Sweep(ctx)
	w.svc.Sweep(ctx) // a second sweep must not cancel again
	if len(w.bank.cancelled) != 1 || w.bank.cancelled[0].MandateId != id {
		t.Fatalf("the bank was not told to drop the stray mandate exactly once: %+v", w.bank.cancelled)
	}
}

// A request nobody tried to register has nothing at the bank to cancel.
func TestAnUnansweredMandateRequestMakesNoBankCall(t *testing.T) {
	w := setup(t)
	ctx := context.Background()
	id := newID(t)
	w.svc.Create(ctx, w.ask(id, "c1"))
	w.clk.advance(7 * 24 * time.Hour)
	w.svc.Sweep(ctx)
	if len(w.bank.cancelled) != 0 || len(w.bank.registered) != 0 {
		t.Fatalf("bank calls for a request that was never answered: %d registered, %d cancelled", len(w.bank.registered), len(w.bank.cancelled))
	}
}

// staleStore serves a saved copy of one mandate on Get, as a reader that read just
// before another caller expired it would see.
type staleStore struct {
	*mandate.Memory
	mu    sync.Mutex
	stale *mandate.Mandate
}

func (s *staleStore) Get(ctx context.Context, id string) (mandate.Mandate, error) {
	s.mu.Lock()
	st := s.stale
	s.mu.Unlock()
	if st != nil && st.ID == id {
		return *st, nil
	}
	return s.Memory.Get(ctx, id)
}

// Two callers can both see the mandate pending and both try to expire it (every
// status check and the sweeper do). Only the one whose transition applied cancels
// at the bank. The second caller is made certain by serving it the stale record.
func TestOnlyTheCallerThatExpiredAMandateCancelsItAtTheBank(t *testing.T) {
	w := setup(t)
	mem := mandate.NewMemory()
	store := &staleStore{Memory: mem}
	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"})
	vpas.Register("gym@gymco", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-gym", Name: "Gym"})
	banks := directory.NewBanks()
	banks.Register("bank-a", w.bank)
	w.svc = mandate.New(mandate.Config{Cell: 1}, store, vpas, banks, w.pay, w.not,
		collect.HandlePSPs{"alpha": "psp-alpha", "gymco": "psp-gym"}, w.clk.now, nil)

	ctx := context.Background()
	id := newID(t)
	w.svc.Create(ctx, w.ask(id, "c1"))
	w.bank.loseReply.Store(true)
	w.svc.Respond(ctx, answer(id, "r1", true, "1234"))
	pending, err := mem.Get(ctx, id)
	if err != nil || pending.State != mandate.Pending {
		t.Fatalf("setup: %+v %v", pending, err)
	}
	store.mu.Lock()
	store.stale = &pending
	store.mu.Unlock()
	w.clk.advance(7 * 24 * time.Hour)
	for i := 0; i < 2; i++ { // both calls read the pending copy
		w.svc.Status(ctx, &openupiv1.GetMandateRequest{Header: hdr(id, "s"+string(rune('a'+i)), "psp-gym")})
	}
	if n := len(w.bank.cancelled); n != 1 {
		t.Fatalf("%d cancellations at the bank, want exactly 1", n)
	}
}

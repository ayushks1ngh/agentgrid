package collect_test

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
	"github.com/ayushks1ngh/npci/switch/collect/storetest"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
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

// fakePayer answers Pay as scripted and records every call.
type fakePayer struct {
	mu    sync.Mutex
	calls []*openupiv1.PayRequest
	reply func(n int, req *openupiv1.PayRequest) (*openupiv1.PayResponse, error)
	state openupiv1.TxnState // what GetTxnStatus says; success when unset
	// statusErr, when set, is what GetTxnStatus returns instead of a state.
	statusErr error
}

func (f *fakePayer) Pay(_ context.Context, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, r)
	n := len(f.calls)
	f.mu.Unlock()
	return f.reply(n, r)
}

func (f *fakePayer) GetTxnStatus(context.Context, *openupiv1.GetTxnStatusRequest) (*openupiv1.GetTxnStatusResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	if f.state == openupiv1.TxnState_TXN_STATE_UNSPECIFIED {
		return &openupiv1.GetTxnStatusResponse{State: openupiv1.TxnState_TXN_STATE_SUCCESS}, nil
	}
	return &openupiv1.GetTxnStatusResponse{State: f.state}, nil
}

func (f *fakePayer) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }

func paid(*openupiv1.PayRequest) *openupiv1.PayResponse {
	return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_SUCCESS, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}
}

type fakeNotifier struct {
	mu   sync.Mutex
	sent []string // psp ids
	fail atomic.Bool
}

func (n *fakeNotifier) NotifyCollect(_ context.Context, psp string, _ *openupiv1.NotifyCollectRequest) error {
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
	svc *collect.Service
	pay *fakePayer
	not *fakeNotifier
	clk *clock
}

func setup(t *testing.T, reply func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error)) *world {
	t.Helper()
	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "a1", Name: "Alice"})
	vpas.Register("bob@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "b1", Name: "Bob"})
	w := &world{pay: &fakePayer{reply: reply}, not: &fakeNotifier{}, clk: &clock{t: t0}}
	if reply == nil {
		w.pay.reply = func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return paid(r), nil }
	}
	w.svc = collect.New(collect.Config{Cell: 1}, collect.NewMemory(), vpas, w.pay, w.not,
		collect.HandlePSPs{"alpha": "psp-alpha", "beta": "psp-beta"}, w.clk.now, nil)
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

func hdr(id, msg string) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: "v1", TxnId: id, MsgId: msg, ParticipantId: "psp-test"}
}

// Bob asks Alice for ₹100.
func ask(id, msg string) *openupiv1.CollectRequest {
	return &openupiv1.CollectRequest{Header: hdr(id, msg), PayerVpa: "alice@alpha", PayeeVpa: "bob@beta",
		Amount: &openupiv1.Amount{MinorUnits: 10000, Currency: "INR"}, Note: "dinner"}
}

func answer(id, msg string, approve bool) *openupiv1.RespondCollectRequest {
	// The payer is alice@alpha, so the answer comes from alpha's PSP.
	h := hdr(id, msg)
	h.ParticipantId = "psp-alpha"
	r := &openupiv1.RespondCollectRequest{Header: h, Approve: approve}
	if approve {
		r.EncryptedPinBlock = []byte("1234")
	}
	return r
}

func TestCreateNotifiesThePayersPSPOnceAndRetriesAreHarmless(t *testing.T) {
	w := setup(t, nil)
	id := newID(t)
	r, err := w.svc.Create(context.Background(), ask(id, "c1"))
	if err != nil || r.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK || r.State != openupiv1.CollectState_COLLECT_STATE_PENDING {
		t.Fatalf("create: %+v %v", r, err)
	}
	if w.not.count() != 1 || w.not.sent[0] != "psp-alpha" {
		t.Fatalf("payer's PSP not told exactly once: %v", w.not.sent)
	}
	if again, _ := w.svc.Create(context.Background(), ask(id, "c1")); again.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK || w.not.count() != 1 {
		t.Fatalf("a retry re-notified or failed: %+v, %d notifications", again, w.not.count())
	}
	if other, _ := w.svc.Create(context.Background(), ask(id, "c2")); other.Code != openupiv1.ResponseCode_RESPONSE_CODE_DUPLICATE {
		t.Fatalf("same id, new msg: %+v", other)
	}
}

func TestCreateRejectsBadRequests(t *testing.T) {
	w := setup(t, nil)
	bad := func(mut func(*openupiv1.CollectRequest)) error {
		r := ask(newID(t), "c1")
		mut(r)
		_, err := w.svc.Create(context.Background(), r)
		return err
	}
	for name, mut := range map[string]func(*openupiv1.CollectRequest){
		"zero amount": func(r *openupiv1.CollectRequest) { r.Amount.MinorUnits = 0 },
		"self":        func(r *openupiv1.CollectRequest) { r.PayeeVpa = r.PayerVpa },
		"tiny ttl":    func(r *openupiv1.CollectRequest) { r.TtlSeconds = 5 },
		"huge ttl":    func(r *openupiv1.CollectRequest) { r.TtlSeconds = 7 * 24 * 3600 },
		"no msg id":   func(r *openupiv1.CollectRequest) { r.Header.MsgId = "" },
		"bad id":      func(r *openupiv1.CollectRequest) { r.Header.TxnId = "nope" },
	} {
		if err := bad(mut); !errors.Is(err, collect.ErrBadRequest) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	r := ask(newID(t), "c1")
	r.PayerVpa = "ghost@alpha"
	if resp, err := w.svc.Create(context.Background(), r); err != nil || resp.Code != openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA {
		t.Fatalf("unknown payer: %+v %v", resp, err)
	}
	if w.not.count() != 0 {
		t.Fatal("a rejected request notified someone")
	}
}

func TestApprovalStartsOnePaymentFromPayerToRequesterUnderAFreshId(t *testing.T) {
	w := setup(t, nil)
	id := newID(t)
	w.svc.Create(context.Background(), ask(id, "c1"))
	r, err := w.svc.Respond(context.Background(), answer(id, "r1", true))
	if err != nil || r.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK || r.State != openupiv1.CollectState_COLLECT_STATE_APPROVED {
		t.Fatalf("respond: %+v %v", r, err)
	}
	if w.pay.count() != 1 {
		t.Fatalf("%d payments", w.pay.count())
	}
	p := w.pay.calls[0]
	if p.PayerVpa != "alice@alpha" || p.PayeeVpa != "bob@beta" || p.Amount.MinorUnits != 10000 || string(p.EncryptedPinBlock) != "1234" {
		t.Fatalf("payment direction or contents wrong: %+v", p)
	}
	if p.Header.TxnId == id || r.PaymentTxnId != p.Header.TxnId || p.Header.ParticipantId != "psp-alpha" {
		t.Fatalf("payment id: collect %s, payment %s, reported %s", id, p.Header.TxnId, r.PaymentTxnId)
	}
	if r.PaymentState != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("payment state %v", r.PaymentState)
	}
	// Retrying the same answer returns the stored result and pays nothing more.
	if again, _ := w.svc.Respond(context.Background(), answer(id, "r1", true)); again.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK || w.pay.count() != 1 {
		t.Fatalf("retry: %+v, %d payments", again, w.pay.count())
	}
	// A different answer after approval is refused.
	if late, _ := w.svc.Respond(context.Background(), answer(id, "r2", true)); late.Code != openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_NOT_PENDING || w.pay.count() != 1 {
		t.Fatalf("second approval: %+v, %d payments", late, w.pay.count())
	}
}

func TestConcurrentApprovalsMakeExactlyOnePayment(t *testing.T) {
	w := setup(t, func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		time.Sleep(20 * time.Millisecond)
		return paid(r), nil
	})
	id := newID(t)
	w.svc.Create(context.Background(), ask(id, "c1"))
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w.svc.Respond(context.Background(), answer(id, "r"+string(rune('a'+i)), true))
		}(i)
	}
	wg.Wait()
	if n := w.pay.count(); n != 1 {
		t.Fatalf("%d payments started for one collect, want 1", n)
	}
}

func TestAFailedPaymentReturnsTheCollectToPendingSoThePayerCanRetry(t *testing.T) {
	w := setup(t, func(n int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		if n == 1 {
			return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_FAILED, Code: openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN}, nil
		}
		return paid(r), nil
	})
	id := newID(t)
	w.svc.Create(context.Background(), ask(id, "c1"))
	first, _ := w.svc.Respond(context.Background(), answer(id, "r1", true))
	if first.Code != openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN || first.State != openupiv1.CollectState_COLLECT_STATE_PENDING {
		t.Fatalf("after wrong PIN: %+v", first)
	}
	// The same answer retried is not a second attempt at the bank.
	if again, _ := w.svc.Respond(context.Background(), answer(id, "r1", true)); again.Code != openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN || w.pay.count() != 1 {
		t.Fatalf("retry of a failed answer: %+v, %d payments", again, w.pay.count())
	}
	second, _ := w.svc.Respond(context.Background(), answer(id, "r2", true))
	if second.State != openupiv1.CollectState_COLLECT_STATE_APPROVED || second.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		t.Fatalf("second try: %+v", second)
	}
	if w.pay.calls[0].Header.TxnId == w.pay.calls[1].Header.TxnId {
		t.Fatal("two attempts reused one payment id")
	}
}

func TestNoAnswerFromThePaymentLeavesTheCollectApprovedAndDeemed(t *testing.T) {
	w := setup(t, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return nil, errors.New("timeout") })
	id := newID(t)
	w.svc.Create(context.Background(), ask(id, "c1"))
	r, err := w.svc.Respond(context.Background(), answer(id, "r1", true))
	if err != nil || r.Code != openupiv1.ResponseCode_RESPONSE_CODE_DEEMED || r.State != openupiv1.CollectState_COLLECT_STATE_APPROVED {
		t.Fatalf("%+v %v", r, err)
	}
	if late, _ := w.svc.Respond(context.Background(), answer(id, "r2", true)); late.Code != openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_NOT_PENDING {
		t.Fatalf("a second approval while the first is unresolved: %+v", late)
	}
	if w.pay.count() != 1 {
		t.Fatalf("%d payments", w.pay.count())
	}
}

func TestDeclineEndsItAndNeedsNoPIN(t *testing.T) {
	w := setup(t, nil)
	id := newID(t)
	w.svc.Create(context.Background(), ask(id, "c1"))
	r, _ := w.svc.Respond(context.Background(), answer(id, "r1", false))
	if r.State != openupiv1.CollectState_COLLECT_STATE_DECLINED || r.Code != openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_DECLINED {
		t.Fatalf("%+v", r)
	}
	if late, _ := w.svc.Respond(context.Background(), answer(id, "r2", true)); late.Code != openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_NOT_PENDING || w.pay.count() != 0 {
		t.Fatalf("approving a declined collect: %+v, %d payments", late, w.pay.count())
	}
}

func TestApprovingNeedsAPIN(t *testing.T) {
	w := setup(t, nil)
	id := newID(t)
	w.svc.Create(context.Background(), ask(id, "c1"))
	req := answer(id, "r1", true)
	req.EncryptedPinBlock = nil
	if _, err := w.svc.Respond(context.Background(), req); !errors.Is(err, collect.ErrBadRequest) || w.pay.count() != 0 {
		t.Fatalf("err %v, %d payments", err, w.pay.count())
	}
}

func TestAnExpiredCollectCannotBeApprovedAndTheSweeperExpiresIt(t *testing.T) {
	w := setup(t, nil)
	a, b := newID(t), newID(t)
	ra := ask(a, "c1")
	ra.TtlSeconds = 120
	w.svc.Create(context.Background(), ra)
	rb := ask(b, "c1")
	rb.TtlSeconds = 120
	w.svc.Create(context.Background(), rb)

	w.clk.advance(3 * time.Minute)
	r, _ := w.svc.Respond(context.Background(), answer(a, "r1", true))
	if r.Code != openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_EXPIRED || r.State != openupiv1.CollectState_COLLECT_STATE_EXPIRED || w.pay.count() != 0 {
		t.Fatalf("approving an expired collect: %+v, %d payments", r, w.pay.count())
	}
	expired, _, err := w.svc.Sweep(context.Background())
	if err != nil || expired != 1 {
		t.Fatalf("sweep expired %d, err %v", expired, err)
	}
	st, _ := w.svc.Status(context.Background(), &openupiv1.GetCollectStatusRequest{Header: hdr(b, "s1")})
	if st.State != openupiv1.CollectState_COLLECT_STATE_EXPIRED {
		t.Fatalf("status %v", st.State)
	}
}

func TestTheSweeperRetriesANotificationThatFailed(t *testing.T) {
	w := setup(t, nil)
	w.not.fail.Store(true)
	id := newID(t)
	if r, err := w.svc.Create(context.Background(), ask(id, "c1")); err != nil || r.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		t.Fatalf("a PSP being down must not fail the request: %+v %v", r, err)
	}
	if w.not.count() != 0 {
		t.Fatal("notification recorded while the PSP was down")
	}
	w.not.fail.Store(false)
	if _, again, _ := w.svc.Sweep(context.Background()); again != 1 || w.not.count() != 1 {
		t.Fatalf("renotified %d, delivered %d", again, w.not.count())
	}
	// Once delivered it is not sent again.
	if _, again, _ := w.svc.Sweep(context.Background()); again != 0 || w.not.count() != 1 {
		t.Fatalf("delivered again: %d, %d", again, w.not.count())
	}
}

func TestStatusShowsThePaymentOnceApproved(t *testing.T) {
	w := setup(t, nil)
	id := newID(t)
	w.svc.Create(context.Background(), ask(id, "c1"))
	if st, _ := w.svc.Status(context.Background(), &openupiv1.GetCollectStatusRequest{Header: hdr(id, "s1")}); st.State != openupiv1.CollectState_COLLECT_STATE_PENDING || st.PaymentTxnId != "" {
		t.Fatalf("pending: %+v", st)
	}
	w.svc.Respond(context.Background(), answer(id, "r1", true))
	st, _ := w.svc.Status(context.Background(), &openupiv1.GetCollectStatusRequest{Header: hdr(id, "s2")})
	if st.State != openupiv1.CollectState_COLLECT_STATE_APPROVED || st.PaymentTxnId == "" || st.PaymentState != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("approved: %+v", st)
	}
	if _, err := w.svc.Status(context.Background(), &openupiv1.GetCollectStatusRequest{Header: hdr(newID(t), "s3")}); !errors.Is(err, collect.ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
}

func TestMemoryStoreMeetsTheContract(t *testing.T) {
	storetest.Run(t, func(*testing.T) collect.Store { return collect.NewMemory() })
}

// Only the PSP of the payer may answer. The requester's PSP knows the id and is
// signed in, but it must not be able to decline the request, or try PINs.
func TestOnlyThePayersPSPMayAnswer(t *testing.T) {
	w := setup(t, func(n int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return paid(r), nil })
	id := newID(t)
	w.svc.Create(context.Background(), ask(id, "c1"))
	for _, who := range []string{"psp-beta", "psp-test", ""} {
		req := answer(id, "r1", false)
		req.Header.ParticipantId = who
		if _, err := w.svc.Respond(context.Background(), req); !errors.Is(err, collect.ErrNotFound) {
			t.Fatalf("%q: %v", who, err)
		}
	}
	if resp, err := w.svc.Respond(context.Background(), answer(id, "r2", false)); err != nil || resp.Code != openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_DECLINED {
		t.Fatalf("the payer's own PSP: %+v %v", resp, err)
	}
}

// A payment in doubt when it was approved can end without moving money. The
// collect must then become pending again, or the payer can never retry it.
func TestACollectWhosePaymentLaterFailedIsPendingAgain(t *testing.T) {
	w := setup(t, func(n int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		if n == 1 {
			return nil, errors.New("timeout")
		}
		return paid(r), nil
	})
	ctx := context.Background()
	id := newID(t)
	w.svc.Create(ctx, ask(id, "c1"))
	if r, _ := w.svc.Respond(ctx, answer(id, "r1", true)); r.State != openupiv1.CollectState_COLLECT_STATE_APPROVED {
		t.Fatalf("%+v", r)
	}
	status := func(msg string) *openupiv1.GetCollectStatusResponse {
		st, err := w.svc.Status(ctx, &openupiv1.GetCollectStatusRequest{Header: hdr(id, msg)})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	// Still unknown: stays approved.
	w.pay.state = openupiv1.TxnState_TXN_STATE_DEEMED
	if st := status("s1"); st.State != openupiv1.CollectState_COLLECT_STATE_APPROVED {
		t.Fatalf("an unresolved payment moved the collect: %+v", st)
	}
	// Reversed: no money moved, the payer may try again.
	w.pay.state = openupiv1.TxnState_TXN_STATE_REVERSED
	if st := status("s2"); st.State != openupiv1.CollectState_COLLECT_STATE_PENDING || st.PaymentTxnId != "" {
		t.Fatalf("the failed payment left the collect stuck: %+v", st)
	}
	w.pay.state = openupiv1.TxnState_TXN_STATE_SUCCESS
	if r, _ := w.svc.Respond(ctx, answer(id, "r2", true)); r.State != openupiv1.CollectState_COLLECT_STATE_APPROVED || r.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		t.Fatalf("the retry: %+v", r)
	}
}

// strandedApproval makes the state a crash leaves behind: the approval won and
// recorded a payment id, and the switch died before it created the payment.
func strandedApproval(t *testing.T, w *world, store collect.Store) string {
	t.Helper()
	ctx := context.Background()
	id := newID(t)
	if r, err := w.svc.Create(ctx, ask(id, "c1")); err != nil || r.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		t.Fatalf("create: %+v %v", r, err)
	}
	pay := newID(t)
	if _, won, err := store.Transition(ctx, id, collect.Pending, func(x *collect.Collect) {
		x.State, x.PaymentTxnID, x.ApprovedAt = collect.Approved, pay, w.clk.now()
	}); !won || err != nil {
		t.Fatalf("could not strand the approval: %v %v", won, err)
	}
	return id
}

func setupWithStore(t *testing.T) (*world, collect.Store) {
	t.Helper()
	w := setup(t, nil)
	store := collect.NewMemory()
	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "a1", Name: "Alice"})
	vpas.Register("bob@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "b1", Name: "Bob"})
	w.svc = collect.New(collect.Config{Cell: 1}, store, vpas, w.pay, w.not, collect.HandlePSPs{"alpha": "psp-alpha", "beta": "psp-beta"}, w.clk.now, nil)
	return w, store
}

func stateOf(t *testing.T, store collect.Store, id string) collect.Collect {
	t.Helper()
	c, err := store.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAnApprovalWhosePaymentNeverStartedIsReleasedAfterTheGraceAndCanBeApprovedAgain(t *testing.T) {
	w, store := setupWithStore(t)
	w.pay.statusErr = orchestrator.ErrNotFound
	id := strandedApproval(t, w, store)
	ctx := context.Background()

	w.svc.Sweep(ctx)
	if c := stateOf(t, store, id); c.State != collect.Approved {
		t.Fatalf("released inside the grace, when the payment may still be starting: %s", c.State)
	}
	w.clk.advance(3 * time.Minute)
	w.svc.Sweep(ctx)
	c := stateOf(t, store, id)
	if c.State != collect.Pending || c.PaymentTxnID != "" || !c.ApprovedAt.IsZero() {
		t.Fatalf("a payment that never started must send the collect back to PENDING: %+v", c)
	}
	if w.pay.count() != 0 {
		t.Fatalf("releasing must not create a payment: %d calls", w.pay.count())
	}
	w.pay.statusErr = nil
	if r, err := w.svc.Respond(ctx, answer(id, "r2", true)); err != nil || r.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK || w.pay.count() != 1 {
		t.Fatalf("approving again must make exactly one payment: %+v %v, %d calls", r, err, w.pay.count())
	}
}

func TestAnApprovalWhosePaymentExistsIsNeverReleased(t *testing.T) {
	for name, tc := range map[string]struct {
		state openupiv1.TxnState
		err   error
	}{
		"in doubt":                 {state: openupiv1.TxnState_TXN_STATE_DEEMED},
		"succeeded":                {state: openupiv1.TxnState_TXN_STATE_SUCCESS},
		"status could not be read": {err: errors.New("switch store down")},
	} {
		t.Run(name, func(t *testing.T) {
			w, store := setupWithStore(t)
			w.pay.state, w.pay.statusErr = tc.state, tc.err
			id := strandedApproval(t, w, store)
			w.clk.advance(time.Hour)
			w.svc.Sweep(context.Background())
			if c := stateOf(t, store, id); c.State != collect.Approved || c.PaymentTxnID == "" {
				t.Fatalf("a payment that exists, or may exist, must keep the collect APPROVED: %+v", c)
			}
		})
	}
}

func TestStatusAlsoReleasesALostApproval(t *testing.T) {
	w, store := setupWithStore(t)
	w.pay.statusErr = orchestrator.ErrNotFound
	id := strandedApproval(t, w, store)
	w.clk.advance(3 * time.Minute)
	r, err := w.svc.Status(context.Background(), &openupiv1.GetCollectStatusRequest{Header: hdr(id, "s9")})
	if err != nil || r.State != openupiv1.CollectState_COLLECT_STATE_PENDING {
		t.Fatalf("the payer's own status check must show it pending again: %+v %v", r, err)
	}
}

// The switch refused to start the payment, so the request is still open: the
// payer is not told it may have been paid, and can approve again.
func TestAnApprovalRefusedByABusySwitchLeavesTheRequestOpen(t *testing.T) {
	w := setup(t, func(n int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		if n == 1 {
			return nil, orchestrator.ErrBusy
		}
		return paid(r), nil
	})
	id := newID(t)
	if _, err := w.svc.Create(context.Background(), ask(id, "c1")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.Respond(context.Background(), answer(id, "r1", true)); !errors.Is(err, orchestrator.ErrBusy) {
		t.Fatalf("got %v, want ErrBusy", err)
	}
	r, err := w.svc.Respond(context.Background(), answer(id, "r2", true))
	if err != nil || r.State != openupiv1.CollectState_COLLECT_STATE_APPROVED || r.PaymentState != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("%+v %v", r, err)
	}
	if w.pay.count() != 2 || w.pay.calls[0].Header.TxnId == w.pay.calls[1].Header.TxnId {
		t.Fatalf("%d payments", w.pay.count())
	}
}

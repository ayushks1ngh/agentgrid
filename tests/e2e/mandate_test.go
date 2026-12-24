package e2e

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/switch/collect"
	"github.com/ayushks1ngh/npci/switch/connectx"
	"github.com/ayushks1ngh/npci/switch/mandate"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A mandate world is a normal world plus a mandate service. Alice (bank A, ₹1000)
// is the payer. Bob (bank B) is the payee, standing in for a gym.

type mclock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *mclock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *mclock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type quietNotifier struct{}

func (quietNotifier) NotifyMandate(context.Context, string, *openupiv1.NotifyMandateRequest) error {
	return nil
}

type mworld struct {
	*world
	svc *mandate.Service
	clk *mclock
}

func newMandateWorld(t *testing.T) *mworld {
	t.Helper()
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	clk := &mclock{t: time.Now().UTC().Truncate(time.Second)}
	// The sample banks check mandate windows against the same clock.
	w.bankA.Ledger().SetClock(clk.now)
	svc := mandate.New(mandate.Config{Cell: cell}, mandate.NewMemory(), w.vpas, w.banks, w.orch, quietNotifier{},
		collect.HandlePSPs{"alpha": "psp-alpha", "beta": "psp-gym"}, clk.now, nil)
	return &mworld{world: w, svc: svc, clk: clk}
}

func (m *mworld) create(cap int64, freq openupiv1.MandateFrequency) string {
	m.t.Helper()
	id := m.newTxn().String()
	r, err := m.svc.Create(context.Background(), &openupiv1.CreateMandateRequest{
		Header:     &openupiv1.Header{ApiVersion: "v1", TxnId: id, MsgId: "c1", ParticipantId: "psp-gym"},
		PayerVpa:   "alice@alpha",
		PayeeVpa:   "bob@beta",
		MaxAmount:  &openupiv1.Amount{MinorUnits: cap, Currency: inr},
		Frequency:  freq,
		ValidUntil: timestamppb.New(m.clk.now().Add(30 * 24 * time.Hour)),
		Note:       "Gym",
	})
	if err != nil || r.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		m.t.Fatalf("create: %+v %v", r, err)
	}
	return id
}

func (m *mworld) approve(id, msg, pinBlock string) *openupiv1.RespondMandateResponse {
	m.t.Helper()
	r, err := m.svc.Respond(context.Background(), &openupiv1.RespondMandateRequest{
		Header:  &openupiv1.Header{ApiVersion: "v1", TxnId: id, MsgId: msg, ParticipantId: "psp-alpha"},
		Approve: true, EncryptedPinBlock: []byte(pinBlock),
	})
	if err != nil {
		m.t.Fatalf("respond: %v", err)
	}
	return r
}

func (m *mworld) activate(cap int64) string {
	m.t.Helper()
	id := m.create(cap, openupiv1.MandateFrequency_MANDATE_FREQUENCY_DAILY)
	if r := m.approve(id, "r1", pin); r.State != openupiv1.MandateState_MANDATE_STATE_ACTIVE {
		m.t.Fatalf("activate: %+v", r)
	}
	return id
}

func (m *mworld) execute(mandateID string, minor int64) *openupiv1.ExecuteMandateResponse {
	m.t.Helper()
	r, err := m.svc.Execute(context.Background(), &openupiv1.ExecuteMandateRequest{
		Header:    &openupiv1.Header{ApiVersion: "v1", TxnId: m.newTxn().String(), MsgId: "e1", ParticipantId: "psp-gym"},
		MandateId: mandateID, Amount: &openupiv1.Amount{MinorUnits: minor, Currency: inr}, Note: "fee",
	})
	if err != nil {
		m.t.Fatalf("execute: %v", err)
	}
	return r
}

func TestAMandatePaymentMovesMoneyWithNoPINAndIsThenHeldBackUntilTheNextPeriod(t *testing.T) {
	m := newMandateWorld(t)
	id := m.activate(30_000) // cap ₹300, daily

	r := m.execute(id, 25_000)
	if r.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK || r.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("first: %+v", r)
	}
	m.expectBalances(100_000-25_000, 0, 5_000+25_000)

	// Taken again straight away: the bank refuses and no money moves.
	r = m.execute(id, 25_000)
	if r.Code != openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_TOO_SOON || r.State == openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("second: %+v", r)
	}
	m.expectBalances(100_000-25_000, 0, 5_000+25_000)

	// A day later it works again.
	m.clk.advance(25 * time.Hour)
	if r := m.execute(id, 25_000); r.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("next period: %+v", r)
	}
	m.expectBalances(100_000-50_000, 0, 5_000+50_000)
}

func TestAWrongPINAtApprovalCreatesNothingAndTheRightOneActivates(t *testing.T) {
	m := newMandateWorld(t)
	id := m.create(30_000, openupiv1.MandateFrequency_MANDATE_FREQUENCY_WEEKLY)
	if r := m.approve(id, "r1", "0000"); r.Code != openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN || r.State != openupiv1.MandateState_MANDATE_STATE_PENDING {
		t.Fatalf("wrong PIN: %+v", r)
	}
	if r := m.execute(id, 100); r.Code != openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID {
		t.Fatalf("execute before approval: %+v", r)
	}
	if r := m.approve(id, "r2", pin); r.State != openupiv1.MandateState_MANDATE_STATE_ACTIVE {
		t.Fatalf("right PIN: %+v", r)
	}
	m.expectBalances(100_000, 0, 5_000)
}

// The switch is not trusted. These go straight to the orchestrator with a
// mandate id, as a buggy or compromised switch component might, and the
// payer's bank must still refuse.
func TestTheBankRefusesWhatTheMandateDoesNotAllowEvenIfTheSwitchAsks(t *testing.T) {
	m := newMandateWorld(t)
	id := m.activate(30_000)

	direct := func(payee string, minor int64) *openupiv1.PayResponse {
		req := payReq(m.newTxn(), "m1", "alice@alpha", payee, minor, "")
		req.MandateId = id
		resp, err := m.orch.Pay(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	// More than the cap.
	if r := direct("bob@beta", 30_001); r.Code != openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_LIMIT_EXCEEDED {
		t.Fatalf("over the cap: %s/%s", r.State, r.Code)
	}
	// A payee the payer never authorised: register another VPA at bank B and try it.
	m.vpas.Register("mallory@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob2"})
	if r := direct("mallory@beta", 100); r.Code != openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID {
		t.Fatalf("wrong payee: %s/%s", r.State, r.Code)
	}
	m.expectBalances(100_000, 0, 5_000)

	// After the payer revokes, even a direct call is refused by the bank.
	rv, err := m.svc.Revoke(context.Background(), &openupiv1.RevokeMandateRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", TxnId: id, MsgId: "v1", ParticipantId: "psp-alpha"}})
	if err != nil || rv.State != openupiv1.MandateState_MANDATE_STATE_REVOKED {
		t.Fatalf("revoke: %+v %v", rv, err)
	}
	if r := direct("bob@beta", 100); r.Code != openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID {
		t.Fatalf("after revoke: %s/%s", r.State, r.Code)
	}
	if r := m.execute(id, 100); r.Code != openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID {
		t.Fatalf("through the service after revoke: %+v", r)
	}
	m.expectBalances(100_000, 0, 5_000)
}

func TestTheBankRefusesAMandateDebitOnceItsWindowHasEnded(t *testing.T) {
	m := newMandateWorld(t)
	id := m.activate(30_000)
	m.clk.advance(31 * 24 * time.Hour)
	req := payReq(m.newTxn(), "m1", "alice@alpha", "bob@beta", 100, "")
	req.MandateId = id
	resp, err := m.orch.Pay(context.Background(), req) // straight to the bank's rules, past the service's own expiry check
	if err != nil || resp.Code != openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID {
		t.Fatalf("%+v %v", resp, err)
	}
}

func TestAPSPCannotSkipThePINByAttachingAMandateIdToAnOrdinaryPayment(t *testing.T) {
	m := newMandateWorld(t)
	id := m.activate(30_000)
	h := connectx.SwitchHandlerFull(m.orch, nil, m.svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := payReq(m.newTxn(), "m1", "alice@alpha", "bob@beta", 100, "")
	req.MandateId = id
	_, err := h.Pay(context.Background(), connect.NewRequest(req))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("got %v, want invalid argument", err)
	}
	m.expectBalances(100_000, 0, 5_000)
	// Without the mandate id the same call is an ordinary payment and needs the PIN.
	req.MandateId = ""
	resp, err := h.Pay(context.Background(), connect.NewRequest(req))
	if err != nil || resp.Msg.Code != openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN {
		t.Fatalf("ordinary payment with no PIN: %+v %v", resp, err)
	}
}

func TestALostBankReplyOnAMandatePaymentIsDeemedThenResolvedLikeAnyOther(t *testing.T) {
	m := newMandateWorld(t)
	id := m.activate(30_000)
	// The beneficiary bank processes the credit but its reply is lost.
	m.bankB.SetProfile(bank.Profile{Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropAfter}})
	r := m.execute(id, 25_000)
	if r.State != openupiv1.TxnState_TXN_STATE_DEEMED {
		t.Fatalf("got %+v, want DEEMED", r)
	}
	m.bankB.SetProfile(bank.Profile{})
	if _, err := m.orch.ResumeStuck(context.Background(), 0, 10); err != nil {
		t.Fatal(err)
	}
	m.expectBalances(100_000-25_000, 0, 5_000+25_000)
}

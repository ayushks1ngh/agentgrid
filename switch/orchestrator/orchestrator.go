package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/idle"
	"github.com/ayushks1ngh/npci/core/trace"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
)

const apiVersion = "v1"

// Config holds the orchestrator's settings.
type Config struct {
	// ParticipantID is the id this switch puts in outgoing headers.
	ParticipantID string
	// Cell is the only cell this orchestrator serves.
	Cell txnid.Cell
	// LegTimeout bounds each call to a bank. A leg that exceeds it is DEEMED.
	LegTimeout time.Duration
	// GiveUpAfter is how long a payment may stay unresolved before the switch
	// tells a person (ADR-020). It keeps trying afterwards. Default 15 minutes.
	GiveUpAfter time.Duration
	// ResumeConcurrency is how many stuck payments a sweep resolves at once.
	// Default 16.
	ResumeConcurrency int
	// Limits refuse new payments past what the switch or a bank can carry (ADR-107).
	Limits Limits
}

// Orchestrator runs payments.
type Orchestrator struct {
	cfg   Config
	vpa   VPAResolver
	banks Router
	risk  Risk
	store Store
	now   func() time.Time

	recovery  Recovery
	attention Attention
	attended  sync.Map // txn id -> true: attention already raised by this process

	gate *admission
	pace *idle.Pacer // nil: background work always looks at its own interval
	m    instruments
}

// New builds an Orchestrator. now may be nil to use the wall clock.
func New(cfg Config, vpa VPAResolver, banks Router, risk Risk, store Store, now func() time.Time) *Orchestrator {
	if now == nil {
		now = time.Now
	}
	if cfg.LegTimeout == 0 {
		cfg.LegTimeout = 2 * time.Second
	}
	if cfg.GiveUpAfter == 0 {
		cfg.GiveUpAfter = 15 * time.Minute
	}
	if cfg.ResumeConcurrency <= 0 {
		cfg.ResumeConcurrency = 16
	}
	return &Orchestrator{cfg: cfg, vpa: vpa, banks: banks, risk: risk, store: store, now: now, gate: newAdmission(cfg.Limits, now)}
}

// Pay runs a push payment. A retry with the same (txn_id, msg_id) returns the
// stored result and sends nothing to any bank. ErrBusy means this call recorded
// nothing and reached no bank; it says nothing about an earlier call with the
// same id.
func (o *Orchestrator) Pay(ctx context.Context, req *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
	h := req.GetHeader()
	id, err := txnid.Parse(h.GetTxnId())
	if err != nil || h.GetMsgId() == "" {
		return nil, fmt.Errorf("%w: %v", ErrBadID, err)
	}
	if id.Cell() != o.cfg.Cell {
		return nil, ErrWrongCell
	}
	if err := checkPay(req); err != nil {
		return nil, err
	}

	if !o.gate.enter(ctx) {
		o.m.refused.Inc(refusedBusy)
		return nil, ErrBusy
	}
	defer o.gate.leave()

	now := o.now()
	t := &Txn{
		ID: id, PayMsgID: h.GetMsgId(), State: txnstate.Initiated,
		PayerVPA: req.GetPayerVpa(), PayeeVPA: req.GetPayeeVpa(), Amount: req.GetAmount(),
		PSPID: h.GetParticipantId(), CreatedAt: now, UpdatedAt: now,
		AgentID: req.GetAgentId(), ReserveID: req.GetReserveId(),
	}
	existing, created, err := o.store.Create(ctx, t)
	if err != nil {
		return nil, err
	}
	if !created {
		return o.replay(existing, h.GetMsgId()), nil
	}

	start := time.Now()
	o.run(ctx, t, req.GetEncryptedPinBlock(), req.GetMandateId(), req.GetLite(), req.GetReserveId(), req.GetAgentId())
	o.m.paySecs.Observe(time.Since(start))
	o.m.payments.Inc(t.State.String(), strings.TrimPrefix(t.Code.String(), "RESPONSE_CODE_"))
	return o.response(t, t.Code), nil
}

// Bounds on what a payment request may carry. They are far above anything a
// real client sends; they exist so a request cannot be used to store or forward
// an arbitrary amount of data, or an amount that overflows later sums.
const (
	maxField     = 256
	maxMsgID     = 64
	maxPinBlock  = 512
	maxMinorUnit = 1 << 40
)

// checkPay refuses a request that cannot be a payment. A wrong or missing
// amount, another currency, or an oversized field is the sender's bug, not a
// decline: nothing is recorded and the PSP gets an invalid-argument error.
func checkPay(req *openupiv1.PayRequest) error {
	a := req.GetAmount()
	switch {
	case a == nil || a.GetMinorUnits() > maxMinorUnit:
		// Zero and negative amounts are not refused here: the risk layer declines them
		// and the decline is recorded, which is the established behaviour.
		return fmt.Errorf("%w: the request needs an amount that is not absurdly large", ErrBadRequest)
	case a.GetCurrency() != "INR":
		return fmt.Errorf("%w: only INR is supported", ErrBadRequest)
	case len(req.GetPayerVpa()) > maxField || len(req.GetPayeeVpa()) > maxField || len(req.GetNote()) > maxField || len(req.GetMandateId()) > maxField:
		return fmt.Errorf("%w: a field is too long", ErrBadRequest)
	case len(req.GetHeader().GetMsgId()) > maxMsgID:
		return fmt.Errorf("%w: the message id is too long", ErrBadRequest)
	case len(req.GetEncryptedPinBlock()) > maxPinBlock:
		return fmt.Errorf("%w: the PIN block is too long", ErrBadRequest)
	case req.GetLite() && req.GetMandateId() != "":
		return fmt.Errorf("%w: a payment is Lite or under a mandate, not both", ErrBadRequest)
	case req.GetReserveId() != "" && (req.GetLite() || req.GetMandateId() != ""):
		return fmt.Errorf("%w: a payment from an agent's reserve is not also Lite or under a mandate", ErrBadRequest)
	case (req.GetReserveId() == "") != (req.GetAgentId() == ""):
		return fmt.Errorf("%w: a payment from a reserve names its agent, and only such a payment does", ErrBadRequest)
	case len(req.GetReserveId()) > maxMsgID || len(req.GetAgentId()) > maxMsgID:
		return fmt.Errorf("%w: a field is too long", ErrBadRequest)
	}
	return nil
}

// GetTxnStatus returns the stored state of a transaction.
func (o *Orchestrator) GetTxnStatus(ctx context.Context, req *openupiv1.GetTxnStatusRequest) (*openupiv1.GetTxnStatusResponse, error) {
	id, err := txnid.Parse(req.GetHeader().GetTxnId())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadID, err)
	}
	t, err := o.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &openupiv1.GetTxnStatusResponse{
		Header: o.header(t.ID, req.GetHeader().GetMsgId()),
		Code:   t.Code,
		State:  protoState(t.State),
	}, nil
}

func (o *Orchestrator) replay(t *Txn, msgID string) *openupiv1.PayResponse {
	if t.PayMsgID == msgID {
		return o.response(t, t.Code)
	}
	// Same transaction, different message: not a retry, so do not rerun it.
	return o.response(t, openupiv1.ResponseCode_RESPONSE_CODE_DUPLICATE)
}

// run drives the saga. It always leaves t in a state the state machine allows
// and records every step through the store.
func (o *Orchestrator) run(ctx context.Context, t *Txn, pin []byte, mandateID string, lite bool, reserveID, agentID string) {
	// 1. Resolve both VPAs.
	payer, err := o.vpa.Resolve(ctx, t.PayerVPA)
	if err != nil {
		o.decline(ctx, t, openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA)
		return
	}
	payee, err := o.vpa.Resolve(ctx, t.PayeeVPA)
	if err != nil {
		o.decline(ctx, t, openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA)
		return
	}
	t.Payer, t.Payee = payer, payee

	// A bank that is overloaded or has stopped answering gets no new payments
	// (ADR-107). No money has moved, so this is a decline. It comes before the
	// risk check so that it does not use up the payer's allowed attempts.
	release, try, refused := o.gate.useBanks(payer.BankID, payee.BankID)
	if refused != "" {
		o.m.refused.Inc(refused)
		o.decline(ctx, t, openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE)
		return
	}
	defer release()

	// 2. Risk and limits.
	if code := o.risk.Check(ctx, RiskInput{PayerVPA: t.PayerVPA, PayeeVPA: t.PayeeVPA, Amount: t.Amount}); code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		o.decline(ctx, t, code)
		return
	}

	// 3. Routing.
	remitter, err := o.banks.Bank(ctx, payer.BankID)
	if err != nil {
		o.decline(ctx, t, openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE)
		return
	}
	beneficiary, err := o.banks.Bank(ctx, payee.BankID)
	if err != nil {
		o.decline(ctx, t, openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE)
		return
	}

	// The first payment to try a payer's bank that had stopped answering asks it
	// something harmless first, so finding it still down does not put money in doubt.
	if try[payer.BankID] && payer.BankID != payee.BankID {
		if err := o.leg(ctx, payer.BankID, "try", func(c context.Context) error {
			_, e := remitter.ValAdd(c, &openupiv1.ValAddRequest{Header: o.header(t.ID, "try"), AccountRef: payer.AccountRef})
			return e
		}); err != nil {
			o.decline(ctx, t, openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE)
			return
		}
	}

	// 4. Is the payee valid? No money has moved, so a problem here is a decline.
	var va *openupiv1.ValAddResponse
	err = o.leg(ctx, payee.BankID, "valadd", func(c context.Context) (e error) {
		va, e = beneficiary.ValAdd(c, &openupiv1.ValAddRequest{Header: o.header(t.ID, "valadd"), AccountRef: payee.AccountRef})
		return e
	})
	if err != nil {
		o.decline(ctx, t, openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE)
		return
	}
	if va.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		o.decline(ctx, t, va.GetCode())
		return
	}
	if !o.apply(ctx, t, txnstate.EvValidate, openupiv1.ResponseCode_RESPONSE_CODE_OK) {
		return
	}

	// 5. Debit places a hold at the remitter.
	var dr *openupiv1.DebitResponse
	err = o.leg(ctx, payer.BankID, "debit", func(c context.Context) (e error) {
		// Under a mandate there is no PIN: the payer's bank holds the mandate
		// and checks it (ADR-016).
		req := &openupiv1.DebitRequest{Header: o.header(t.ID, "debit"), AccountRef: payer.AccountRef, Amount: t.Amount, EncryptedPinBlock: pin}
		if mandateID != "" {
			req.EncryptedPinBlock, req.MandateId, req.PayeeVpa = nil, mandateID, t.PayeeVPA
		}
		if lite { // ADR-059: no PIN; the payer's bank checks the Lite balance and limits
			req.EncryptedPinBlock, req.Lite = nil, true
		}
		if reserveID != "" { // ADR-087: no PIN; the payer's bank checks the agent's reserve
			req.EncryptedPinBlock, req.ReserveId, req.AgentId, req.PayeeVpa = nil, reserveID, agentID, t.PayeeVPA
		}
		dr, e = remitter.Debit(c, req)
		return e
	})
	if err != nil {
		// No answer: the hold may or may not exist. DEEMED, not failed.
		o.apply(ctx, t, txnstate.EvTimeout, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
		return
	}
	if ambiguousBankCode(dr.GetCode()) {
		// The bank said it could not tell, which is not a refusal: the hold may exist.
		o.apply(ctx, t, txnstate.EvTimeout, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
		return
	}
	if dr.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		o.apply(ctx, t, txnstate.EvDebitRejected, dr.GetCode())
		return
	}
	t.HoldRef = dr.GetHoldRef()
	if !o.apply(ctx, t, txnstate.EvDebitHeld, openupiv1.ResponseCode_RESPONSE_CODE_OK) {
		return
	}

	// 6. Credit the beneficiary.
	if !o.apply(ctx, t, txnstate.EvCreditSent, openupiv1.ResponseCode_RESPONSE_CODE_OK) {
		return
	}
	var cr *openupiv1.CreditResponse
	err = o.leg(ctx, payee.BankID, "credit", func(c context.Context) (e error) {
		cr, e = beneficiary.Credit(c, &openupiv1.CreditRequest{Header: o.header(t.ID, "credit"), AccountRef: payee.AccountRef, Amount: t.Amount})
		return e
	})
	if err != nil {
		o.apply(ctx, t, txnstate.EvTimeout, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
		return
	}
	if ambiguousBankCode(cr.GetCode()) {
		// Not a refusal: the credit may have posted, so releasing the hold could create money.
		o.apply(ctx, t, txnstate.EvTimeout, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
		return
	}
	if cr.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		o.reverse(ctx, t, remitter, cr.GetCode())
		return
	}
	t.CreditRef = cr.GetCreditRef()
	if !o.apply(ctx, t, txnstate.EvCreditConfirmed, openupiv1.ResponseCode_RESPONSE_CODE_OK) {
		return
	}

	// 7. Capture the hold. The credit is already posted, so a failure here must
	// be retried, never reversed: the transaction stays CAPTURED and Resume
	// finishes it.
	o.capture(ctx, t, remitter)
}

// ambiguousBankCode reports codes that say a bank could not complete or
// recognise a request rather than refused it. Treating one as a refusal would
// fail a payment whose hold or credit may exist; it is a lost reply (DEEMED).
func ambiguousBankCode(c openupiv1.ResponseCode) bool {
	switch c {
	case openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE,
		openupiv1.ResponseCode_RESPONSE_CODE_INTERNAL,
		openupiv1.ResponseCode_RESPONSE_CODE_DUPLICATE:
		return true
	}
	return false
}

// capture asks the remitter to turn the hold into a debit and, on success,
// moves the transaction to SUCCESS. On failure it leaves the state CAPTURED.
func (o *Orchestrator) capture(ctx context.Context, t *Txn, remitter Bank) bool {
	var cp *openupiv1.CaptureResponse
	err := o.leg(ctx, t.Payer.BankID, "capture", func(c context.Context) (e error) {
		cp, e = remitter.Capture(c, &openupiv1.CaptureRequest{Header: o.header(t.ID, "capture"), HoldRef: t.HoldRef})
		return e
	})
	if err != nil || cp.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		t.Code = openupiv1.ResponseCode_RESPONSE_CODE_DEEMED
		o.track(ctx, t.ID) // the credit is posted: finishing the capture must not wait for a sweep
		return false
	}
	return o.apply(ctx, t, txnstate.EvCaptureDone, openupiv1.ResponseCode_RESPONSE_CODE_OK)
}

// reverse starts a reversal after a failed credit.
func (o *Orchestrator) reverse(ctx context.Context, t *Txn, remitter Bank, reason openupiv1.ResponseCode) {
	if !o.apply(ctx, t, txnstate.EvCreditFailed, reason) {
		return
	}
	o.completeReversal(ctx, t, remitter, reason)
}

// completeReversal takes a transaction in REVERSAL_PENDING or REVERSING to
// REVERSED by asking the remitter to release the hold. If the bank does not
// acknowledge, the transaction stays REVERSING and Resume tries again; the
// bank treats a repeated reversal as a no-op.
func (o *Orchestrator) completeReversal(ctx context.Context, t *Txn, remitter Bank, reason openupiv1.ResponseCode) {
	if t.State == txnstate.ReversalPending && !o.apply(ctx, t, txnstate.EvReversalStarted, reason) {
		return
	}
	var rr *openupiv1.ReversalResponse
	err := o.leg(ctx, t.Payer.BankID, "reversal", func(c context.Context) (e error) {
		rr, e = remitter.Reversal(c, &openupiv1.ReversalRequest{Header: o.header(t.ID, "reversal"), HoldRef: t.HoldRef})
		return e
	})
	if err != nil || rr.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		o.track(ctx, t.ID) // the hold is still on: releasing it must not wait for a sweep
		return
	}
	o.apply(ctx, t, txnstate.EvReversalDone, reason)
}

func (o *Orchestrator) decline(ctx context.Context, t *Txn, code openupiv1.ResponseCode) {
	o.apply(ctx, t, txnstate.EvDecline, code)
}

// apply moves t through the state machine and persists the step. It returns
// false when the step could not be recorded, in which case the saga stops.
func (o *Orchestrator) apply(ctx context.Context, t *Txn, ev txnstate.Event, code openupiv1.ResponseCode) bool {
	from := t.State
	to, err := txnstate.Next(from, ev)
	if err != nil {
		// A bug in the saga, not a runtime condition. Stop rather than guess.
		t.Code = openupiv1.ResponseCode_RESPONSE_CODE_INTERNAL
		return false
	}
	t.State, t.Code, t.UpdatedAt = to, code, o.now()
	if err := o.store.Save(ctx, t, Event{
		TxnID: t.ID, From: from, To: to, On: ev, Code: code, At: t.UpdatedAt,
		Amount: t.Amount, RemitterBank: t.Payer.BankID, BeneficiaryBank: t.Payee.BankID, PSPID: t.PSPID, AgentID: t.AgentID,
		Traceparent: trace.Traceparent(ctx),
	}); err != nil {
		t.State = from
		t.Code = openupiv1.ResponseCode_RESPONSE_CODE_INTERNAL
		return false
	}
	if to == txnstate.Deemed {
		o.track(ctx, t.ID) // outcome unknown: start resolving it in the background
	}
	return true
}

// leg runs one call to a bank under the leg timeout. A deadline counts as no answer.
func (o *Orchestrator) leg(ctx context.Context, bank, name string, call func(context.Context) error) error {
	start := time.Now()
	c, cancel := context.WithTimeout(ctx, o.cfg.LegTimeout)
	defer cancel()
	err := call(c)
	if err == nil && c.Err() != nil {
		err = c.Err()
	}
	if errors.Is(err, context.Canceled) && ctx.Err() == nil {
		err = context.DeadlineExceeded
	}
	switch {
	case err == nil:
		o.gate.heard(bank, true)
		o.m.legSecs.Observe(time.Since(start), bank, name)
	case ctx.Err() == nil: // when our own caller went away, the bank is not to blame
		o.gate.heard(bank, false)
		o.m.legLost.Inc(bank, name)
	}
	return err
}

func (o *Orchestrator) header(id txnid.ID, msgID string) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: apiVersion, TxnId: id.String(), MsgId: msgID, ParticipantId: o.cfg.ParticipantID}
}

func (o *Orchestrator) response(t *Txn, code openupiv1.ResponseCode) *openupiv1.PayResponse {
	return &openupiv1.PayResponse{Header: o.header(t.ID, t.PayMsgID), Code: code, State: protoState(t.State)}
}

func protoState(s txnstate.State) openupiv1.TxnState {
	// The proto enum has the same order as the Go states, offset by none.
	return openupiv1.TxnState(s)
}

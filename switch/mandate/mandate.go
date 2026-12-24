// Package mandate is the mandate service: a payer gives a payee a standing
// authorisation, approved once with a PIN, and the payee then takes payments
// under it without a PIN (ADR-016). The payer's bank holds the authorisation
// and enforces it on every debit; this service only moves requests along and
// starts the payments.
package mandate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// State of a mandate.
type State string

const (
	Pending  State = "PENDING"
	Active   State = "ACTIVE"
	Declined State = "DECLINED"
	Expired  State = "EXPIRED"
	Revoked  State = "REVOKED"
)

// Mandate is one standing authorisation.
type Mandate struct {
	ID           string // txnId-format id chosen by the requester's PSP
	MsgID        string
	PayerVPA     string
	PayeeVPA     string
	Max          *openupiv1.Amount
	Frequency    openupiv1.MandateFrequency
	ValidFrom    time.Time // set when the payer approves
	ValidUntil   time.Time
	Note         string
	RequesterPSP string
	State        State
	RespondBy    time.Time
	CreatedAt    time.Time
	Notified     bool

	// LastMsgID and LastCode remember the payer's latest answer so a retry of
	// it returns the same result.
	LastMsgID string
	LastCode  openupiv1.ResponseCode
}

var (
	ErrBadRequest = errors.New("mandate: bad request")
	ErrNotFound   = errors.New("mandate: not found")
)

// Store keeps mandates. Transition must be atomic.
type Store interface {
	Create(ctx context.Context, m Mandate) (existing Mandate, created bool, err error)
	Get(ctx context.Context, id string) (Mandate, error)
	// Transition applies change only if the mandate is in state from.
	Transition(ctx context.Context, id string, from State, change func(*Mandate)) (Mandate, bool, error)
	// Live lists mandates that are PENDING or ACTIVE, oldest first.
	Live(ctx context.Context) ([]Mandate, error)
}

// Memory is an in-memory Store.
type Memory struct {
	mu sync.Mutex
	m  map[string]Mandate
}

func NewMemory() *Memory { return &Memory{m: map[string]Mandate{}} }

func (s *Memory) Create(_ context.Context, m Mandate) (Mandate, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.m[m.ID]; ok {
		return old, false, nil
	}
	s.m[m.ID] = m
	return m, true, nil
}

func (s *Memory) Get(_ context.Context, id string) (Mandate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.m[id]
	if !ok {
		return Mandate{}, ErrNotFound
	}
	return m, nil
}

func (s *Memory) Transition(_ context.Context, id string, from State, change func(*Mandate)) (Mandate, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.m[id]
	if !ok {
		return Mandate{}, false, ErrNotFound
	}
	if m.State != from {
		return m, false, nil
	}
	change(&m)
	s.m[id] = m
	return m, true, nil
}

func (s *Memory) Live(_ context.Context) ([]Mandate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Mandate
	for _, m := range s.m {
		if m.State == Pending || m.State == Active {
			out = append(out, m)
		}
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && (out[j].CreatedAt.Before(out[j-1].CreatedAt) ||
			out[j].CreatedAt.Equal(out[j-1].CreatedAt) && out[j].ID < out[j-1].ID); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// Payer runs the payment an execution leads to. *orchestrator.Orchestrator
// satisfies it.
type Payer interface {
	Pay(ctx context.Context, req *openupiv1.PayRequest) (*openupiv1.PayResponse, error)
}

// BankMandates is the part of a bank connection the service needs. The
// switch's bank client implements it.
type BankMandates interface {
	RegisterMandate(context.Context, *openupiv1.RegisterMandateRequest) (*openupiv1.RegisterMandateResponse, error)
	CancelMandate(context.Context, *openupiv1.CancelMandateRequest) (*openupiv1.CancelMandateResponse, error)
}

// Notifier tells a PSP that one of its customers has been asked for a mandate.
type Notifier interface {
	NotifyMandate(ctx context.Context, psp string, n *openupiv1.NotifyMandateRequest) error
}

// PSPs says which PSP serves a VPA.
type PSPs interface {
	PSPFor(vpa string) (string, bool)
}

// Config tunes the service.
type Config struct {
	Cell          txnid.Cell
	ParticipantID string
	// RespondWithin is how long a payer has to answer a request.
	RespondWithin time.Duration
	// MaxValidity is the longest a mandate may run.
	MaxValidity time.Duration
}

// Service is the mandate service.
type Service struct {
	cfg   Config
	store Store
	vpa   orchestrator.VPAResolver
	banks orchestrator.Router
	pay   Payer
	note  Notifier
	psps  PSPs
	now   func() time.Time
	log   *slog.Logger
}

// New builds the service. A nil clock means time.Now; a nil logger discards.
func New(cfg Config, store Store, vpa orchestrator.VPAResolver, banks orchestrator.Router, pay Payer, note Notifier, psps PSPs, now func() time.Time, log *slog.Logger) *Service {
	if cfg.RespondWithin == 0 {
		cfg.RespondWithin = 24 * time.Hour
	}
	if cfg.MaxValidity == 0 {
		cfg.MaxValidity = 366 * 24 * time.Hour
	}
	if cfg.ParticipantID == "" {
		cfg.ParticipantID = "switch-1"
	}
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	return &Service{cfg: cfg, store: store, vpa: vpa, banks: banks, pay: pay, note: note, psps: psps, now: now, log: log}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

func (s *Service) header(id, msg string) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: "v1", TxnId: id, MsgId: msg, ParticipantId: s.cfg.ParticipantID, SentAt: timestamppb.New(s.now())}
}

func protoState(st State) openupiv1.MandateState {
	switch st {
	case Pending:
		return openupiv1.MandateState_MANDATE_STATE_PENDING
	case Active:
		return openupiv1.MandateState_MANDATE_STATE_ACTIVE
	case Declined:
		return openupiv1.MandateState_MANDATE_STATE_DECLINED
	case Expired:
		return openupiv1.MandateState_MANDATE_STATE_EXPIRED
	case Revoked:
		return openupiv1.MandateState_MANDATE_STATE_REVOKED
	}
	return openupiv1.MandateState_MANDATE_STATE_UNSPECIFIED
}

// Interval is the shortest gap the bank enforces between two debits for a
// frequency: the period less an hour of tolerance, so a payment taken a little
// early in a cycle is not wrongly refused.
func Interval(f openupiv1.MandateFrequency) (time.Duration, bool) {
	var period time.Duration
	switch f {
	case openupiv1.MandateFrequency_MANDATE_FREQUENCY_DAILY:
		period = 24 * time.Hour
	case openupiv1.MandateFrequency_MANDATE_FREQUENCY_WEEKLY:
		period = 7 * 24 * time.Hour
	case openupiv1.MandateFrequency_MANDATE_FREQUENCY_MONTHLY:
		period = 28 * 24 * time.Hour
	default:
		return 0, false
	}
	return period - time.Hour, true
}

func (s *Service) parseID(id, msg string) (string, error) {
	t, err := txnid.Parse(id)
	if err != nil || msg == "" {
		return "", fmt.Errorf("%w: bad txn_id or msg_id", ErrBadRequest)
	}
	if t.Cell() != s.cfg.Cell {
		return "", fmt.Errorf("%w: wrong cell", ErrBadRequest)
	}
	return t.String(), nil
}

// Create records a mandate request and tells the payer's PSP. A retry with the
// same (txn_id, msg_id) returns the stored result.
func (s *Service) Create(ctx context.Context, req *openupiv1.CreateMandateRequest) (*openupiv1.CreateMandateResponse, error) {
	h := req.GetHeader()
	id, err := s.parseID(h.GetTxnId(), h.GetMsgId())
	if err != nil {
		return nil, err
	}
	if req.GetMaxAmount().GetMinorUnits() <= 0 || req.GetPayerVpa() == "" || req.GetPayeeVpa() == "" || req.GetPayerVpa() == req.GetPayeeVpa() {
		return nil, fmt.Errorf("%w: need two different VPAs and a positive cap", ErrBadRequest)
	}
	if _, ok := Interval(req.GetFrequency()); !ok {
		return nil, fmt.Errorf("%w: frequency must be daily, weekly or monthly", ErrBadRequest)
	}
	now := s.now()
	until := req.GetValidUntil().AsTime()
	if req.GetValidUntil() == nil || !until.After(now) || until.After(now.Add(s.cfg.MaxValidity)) {
		return nil, fmt.Errorf("%w: valid_until must be in the future and within %s", ErrBadRequest, s.cfg.MaxValidity)
	}
	for _, v := range []string{req.GetPayerVpa(), req.GetPayeeVpa()} {
		if _, err := s.vpa.Resolve(ctx, v); err != nil {
			return &openupiv1.CreateMandateResponse{Header: s.header(id, h.GetMsgId()), Code: openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA}, nil
		}
	}
	m := Mandate{
		ID: id, MsgID: h.GetMsgId(), PayerVPA: req.GetPayerVpa(), PayeeVPA: req.GetPayeeVpa(), Max: req.GetMaxAmount(),
		Frequency: req.GetFrequency(), ValidUntil: until, Note: req.GetNote(), RequesterPSP: h.GetParticipantId(),
		State: Pending, RespondBy: now.Add(s.cfg.RespondWithin), CreatedAt: now,
	}
	existing, created, err := s.store.Create(ctx, m)
	if err != nil {
		return nil, err
	}
	if !created {
		code := openupiv1.ResponseCode_RESPONSE_CODE_OK
		if existing.MsgID != h.GetMsgId() {
			code = openupiv1.ResponseCode_RESPONSE_CODE_DUPLICATE
		}
		return s.createResponse(existing, h.GetMsgId(), code), nil
	}
	s.tell(ctx, m)
	return s.createResponse(m, h.GetMsgId(), openupiv1.ResponseCode_RESPONSE_CODE_OK), nil
}

func (s *Service) createResponse(m Mandate, msg string, code openupiv1.ResponseCode) *openupiv1.CreateMandateResponse {
	return &openupiv1.CreateMandateResponse{Header: s.header(m.ID, msg), Code: code, State: protoState(m.State), RespondBy: timestamppb.New(m.RespondBy)}
}

func (s *Service) tell(ctx context.Context, m Mandate) {
	psp, ok := s.psps.PSPFor(m.PayerVPA)
	if !ok {
		s.log.Warn("mandate: no PSP for payer; it will be retried", "mandate", m.ID)
		return
	}
	err := s.note.NotifyMandate(ctx, psp, &openupiv1.NotifyMandateRequest{
		Header: s.header(m.ID, "n1"), PayerVpa: m.PayerVPA, PayeeVpa: m.PayeeVPA, MaxAmount: m.Max, Frequency: m.Frequency,
		ValidUntil: timestamppb.New(m.ValidUntil), Note: m.Note, RespondBy: timestamppb.New(m.RespondBy),
	})
	if err != nil {
		s.log.Warn("mandate: notifying the payer's PSP failed; it will be retried", "mandate", m.ID, "psp", psp, "err", err.Error())
		return
	}
	s.store.Transition(ctx, m.ID, Pending, func(x *Mandate) { x.Notified = true })
}

// bankFor finds the payer's bank connection and account reference.
func (s *Service) bankFor(ctx context.Context, payerVPA string) (BankMandates, string, error) {
	acct, err := s.vpa.Resolve(ctx, payerVPA)
	if err != nil {
		return nil, "", err
	}
	b, err := s.banks.Bank(ctx, acct.BankID)
	if err != nil {
		return nil, "", err
	}
	bm, ok := b.(BankMandates)
	if !ok {
		return nil, "", fmt.Errorf("bank %q does not support mandates", acct.BankID)
	}
	return bm, acct.AccountRef, nil
}

// Respond records the payer's answer. Declining ends the request. Approving
// sends the PIN to the payer's bank, which checks it and registers the mandate;
// only when the bank says yes does the mandate become ACTIVE. A wrong PIN, or a
// bank that does not answer, leaves it PENDING for another try.
func (s *Service) Respond(ctx context.Context, req *openupiv1.RespondMandateRequest) (*openupiv1.RespondMandateResponse, error) {
	h := req.GetHeader()
	id, err := s.parseID(h.GetTxnId(), h.GetMsgId())
	if err != nil {
		return nil, err
	}
	m, err := s.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// Only the PSP of the payer may answer for the payer. Any signed participant that
	// knows an id (the requester's PSP always does) could otherwise decline it, or try PINs.
	if psp, ok := s.psps.PSPFor(m.PayerVPA); !ok || psp != h.GetParticipantId() {
		return nil, ErrNotFound
	}
	if m.LastMsgID == h.GetMsgId() {
		return s.respondResponse(m, h.GetMsgId(), m.LastCode), nil
	}
	if m.State == Pending && !s.now().Before(m.RespondBy) {
		m, _, _ = s.store.Transition(ctx, id, Pending, func(x *Mandate) { x.State = Expired })
	}
	if m.State != Pending {
		code := openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_NOT_PENDING
		if m.State == Expired {
			code = openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
		}
		return s.respondResponse(m, h.GetMsgId(), code), nil
	}

	if !req.GetApprove() {
		code := openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_DECLINED
		m, won, err := s.store.Transition(ctx, id, Pending, func(x *Mandate) { x.State, x.LastMsgID, x.LastCode = Declined, h.GetMsgId(), code })
		if err != nil {
			return nil, err
		}
		if !won {
			code = openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_NOT_PENDING
		}
		return s.respondResponse(m, h.GetMsgId(), code), nil
	}
	if len(req.GetEncryptedPinBlock()) == 0 {
		return nil, fmt.Errorf("%w: approving needs a PIN", ErrBadRequest)
	}

	bank, account, err := s.bankFor(ctx, m.PayerVPA)
	if err != nil {
		s.log.Warn("mandate: no bank for payer", "mandate", id, "err", err.Error())
		return s.respondResponse(m, h.GetMsgId(), openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE), nil
	}
	interval, _ := Interval(m.Frequency)
	// The start is fixed by the first attempt and kept: the bank compares the terms of a
	// registration with those it already holds, so a retry after a lost reply must send the
	// same ones, or the bank holds an active mandate the switch never learns of.
	from := m.ValidFrom
	if from.IsZero() {
		from = s.now()
		if cur, won, err := s.store.Transition(ctx, id, Pending, func(x *Mandate) {
			if x.ValidFrom.IsZero() {
				x.ValidFrom = from
			}
		}); err != nil {
			return nil, err
		} else if won {
			from = cur.ValidFrom // another attempt may have fixed it first
		}
	}
	// The bank's reply is cached per (txn_id, msg_id), so the message id carries
	// the payer's message id: a new PIN attempt is a new message.
	resp, berr := bank.RegisterMandate(ctx, &openupiv1.RegisterMandateRequest{
		Header: s.header(id, "reg-"+h.GetMsgId()), AccountRef: account, MandateId: id, PayeeVpa: m.PayeeVPA, MaxAmount: m.Max,
		ValidFrom: timestamppb.New(from), ValidUntil: timestamppb.New(m.ValidUntil),
		MinIntervalSeconds: int32(interval / time.Second), EncryptedPinBlock: req.GetEncryptedPinBlock(),
	})
	if berr != nil {
		s.log.Warn("mandate: bank did not answer the registration", "mandate", id, "err", berr.Error())
		return s.respondResponse(m, h.GetMsgId(), openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE), nil
	}
	if resp.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		code := resp.GetCode()
		m, _, _ = s.store.Transition(ctx, id, Pending, func(x *Mandate) { x.LastMsgID, x.LastCode = h.GetMsgId(), code })
		return s.respondResponse(m, h.GetMsgId(), code), nil
	}
	m, won, err := s.store.Transition(ctx, id, Pending, func(x *Mandate) {
		x.State, x.ValidFrom, x.LastMsgID, x.LastCode = Active, from, h.GetMsgId(), openupiv1.ResponseCode_RESPONSE_CODE_OK
	})
	if err != nil {
		return nil, err
	}
	if !won {
		// Another answer got there first. The bank accepted the same terms, so
		// there is nothing to undo unless that answer was a decline.
		if m.State == Declined {
			s.cancelAtBank(ctx, bank, account, id)
		}
		return s.respondResponse(m, h.GetMsgId(), openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_NOT_PENDING), nil
	}
	return s.respondResponse(m, h.GetMsgId(), openupiv1.ResponseCode_RESPONSE_CODE_OK), nil
}

func (s *Service) cancelAtBank(ctx context.Context, bank BankMandates, account, id string) {
	if _, err := bank.CancelMandate(ctx, &openupiv1.CancelMandateRequest{Header: s.header(id, "cancel-late"), AccountRef: account, MandateId: id}); err != nil {
		s.log.Warn("mandate: could not cancel a stray registration at the bank", "mandate", id, "err", err.Error())
	}
}

func (s *Service) respondResponse(m Mandate, msg string, code openupiv1.ResponseCode) *openupiv1.RespondMandateResponse {
	return &openupiv1.RespondMandateResponse{Header: s.header(m.ID, msg), Code: code, State: protoState(m.State)}
}

// Execute takes one payment under an active mandate. Only the PSP that created
// the mandate may call it. The payment is an ordinary push payment, so every
// guarantee of the payment saga applies; the payer's bank makes the final check
// of the mandate when the debit arrives.
func (s *Service) Execute(ctx context.Context, req *openupiv1.ExecuteMandateRequest) (*openupiv1.ExecuteMandateResponse, error) {
	h := req.GetHeader()
	payID, err := s.parseID(h.GetTxnId(), h.GetMsgId())
	if err != nil {
		return nil, err
	}
	if req.GetAmount().GetMinorUnits() <= 0 {
		return nil, fmt.Errorf("%w: amount must be positive", ErrBadRequest)
	}
	reply := func(code openupiv1.ResponseCode, st openupiv1.TxnState) *openupiv1.ExecuteMandateResponse {
		return &openupiv1.ExecuteMandateResponse{Header: s.header(payID, h.GetMsgId()), Code: code, State: st}
	}
	mid, err := s.normaliseID(req.GetMandateId())
	if err != nil {
		return nil, err
	}
	m, err := s.store.Get(ctx, mid)
	if errors.Is(err, ErrNotFound) {
		return reply(openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID, 0), nil
	}
	if err != nil {
		return nil, err
	}
	// Anyone else gets the same answer as for an unknown mandate.
	if h.GetParticipantId() != m.RequesterPSP {
		return reply(openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID, 0), nil
	}
	m = s.refresh(ctx, m)
	if m.State != Active {
		return reply(openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID, 0), nil
	}
	if req.GetAmount().GetMinorUnits() > m.Max.GetMinorUnits() {
		return reply(openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_LIMIT_EXCEEDED, 0), nil
	}
	resp, err := s.pay.Pay(ctx, &openupiv1.PayRequest{
		Header:   &openupiv1.Header{ApiVersion: "v1", TxnId: payID, MsgId: h.GetMsgId(), ParticipantId: h.GetParticipantId(), SentAt: timestamppb.New(s.now())},
		PayerVpa: m.PayerVPA, PayeeVpa: m.PayeeVPA, Amount: req.GetAmount(), Note: req.GetNote(), MandateId: m.ID,
	})
	if err != nil {
		return nil, err
	}
	return reply(resp.GetCode(), resp.GetState()), nil
}

// normaliseID checks a mandate id is well formed and returns its canonical form.
func (s *Service) normaliseID(id string) (string, error) {
	t, err := txnid.Parse(id)
	if err != nil {
		return "", fmt.Errorf("%w: bad mandate_id", ErrBadRequest)
	}
	return t.String(), nil
}

// refresh expires a mandate whose time has passed, so nothing relies on the
// sweeper having run.
func (s *Service) refresh(ctx context.Context, m Mandate) Mandate {
	now := s.now()
	switch {
	case m.State == Pending && !now.Before(m.RespondBy):
		before := m
		var won bool
		m, won, _ = s.store.Transition(ctx, m.ID, Pending, func(x *Mandate) { x.State = Expired })
		// A registration was attempted (its start is fixed by the first attempt) and its
		// reply may have been lost, so the bank may hold an active mandate the switch will
		// never use. Only the caller that expired it cancels, once; a bank that cannot be
		// reached is logged. The mandate cannot be used through the switch either way.
		if won && !before.ValidFrom.IsZero() {
			if bank, account, err := s.bankFor(ctx, before.PayerVPA); err == nil {
				s.cancelAtBank(ctx, bank, account, before.ID)
			}
		}
	case m.State == Active && !now.Before(m.ValidUntil):
		m, _, _ = s.store.Transition(ctx, m.ID, Active, func(x *Mandate) { x.State = Expired })
	}
	return m
}

// Revoke ends a mandate. Only the payer's PSP may call it. The bank is told
// first, so a revoked mandate cannot be used even if this record lags.
func (s *Service) Revoke(ctx context.Context, req *openupiv1.RevokeMandateRequest) (*openupiv1.RevokeMandateResponse, error) {
	h := req.GetHeader()
	id, err := s.parseID(h.GetTxnId(), h.GetMsgId())
	if err != nil {
		return nil, err
	}
	reply := func(m Mandate, code openupiv1.ResponseCode) *openupiv1.RevokeMandateResponse {
		return &openupiv1.RevokeMandateResponse{Header: s.header(id, h.GetMsgId()), Code: code, State: protoState(m.State)}
	}
	m, err := s.store.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return reply(Mandate{}, openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID), nil
	}
	if err != nil {
		return nil, err
	}
	if psp, ok := s.psps.PSPFor(m.PayerVPA); !ok || psp != h.GetParticipantId() {
		return reply(Mandate{}, openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID), nil
	}
	if m.State == Revoked {
		return reply(m, openupiv1.ResponseCode_RESPONSE_CODE_OK), nil
	}
	if m.State == Active {
		bank, account, err := s.bankFor(ctx, m.PayerVPA)
		if err != nil {
			return reply(m, openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE), nil
		}
		resp, berr := bank.CancelMandate(ctx, &openupiv1.CancelMandateRequest{Header: s.header(id, "cancel-"+h.GetMsgId()), AccountRef: account, MandateId: id})
		if berr != nil || resp.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_OK {
			return reply(m, openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE), nil
		}
	}
	for _, from := range []State{Active, Pending} {
		if m2, won, _ := s.store.Transition(ctx, id, from, func(x *Mandate) { x.State = Revoked }); won {
			return reply(m2, openupiv1.ResponseCode_RESPONSE_CODE_OK), nil
		}
	}
	m, _ = s.store.Get(ctx, id)
	if m.State == Revoked {
		return reply(m, openupiv1.ResponseCode_RESPONSE_CODE_OK), nil
	}
	return reply(m, openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_NOT_PENDING), nil
}

// Status returns a mandate to the PSP that created it or the payer's PSP.
func (s *Service) Status(ctx context.Context, req *openupiv1.GetMandateRequest) (*openupiv1.GetMandateResponse, error) {
	h := req.GetHeader()
	id, err := s.normaliseID(h.GetTxnId())
	if err != nil {
		return nil, err
	}
	m, err := s.store.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return &openupiv1.GetMandateResponse{Header: s.header(id, h.GetMsgId()), Code: openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID}, nil
	}
	if err != nil {
		return nil, err
	}
	payerPSP, _ := s.psps.PSPFor(m.PayerVPA)
	if p := h.GetParticipantId(); p != m.RequesterPSP && p != payerPSP {
		return &openupiv1.GetMandateResponse{Header: s.header(id, h.GetMsgId()), Code: openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID}, nil
	}
	m = s.refresh(ctx, m)
	return &openupiv1.GetMandateResponse{
		Header: s.header(id, h.GetMsgId()), Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, State: protoState(m.State),
		MaxAmount: m.Max, Frequency: m.Frequency, ValidUntil: timestamppb.New(m.ValidUntil),
	}, nil
}

// Sweep expires requests nobody answered and mandates whose time has passed,
// and re-sends notifications the payer's PSP has not acknowledged.
func (s *Service) Sweep(ctx context.Context) (expired, renotified int, err error) {
	live, err := s.store.Live(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, m := range live {
		if after := s.refresh(ctx, m); after.State == Expired {
			expired++
			continue
		}
		if m.State == Pending && !m.Notified {
			s.tell(ctx, m)
			renotified++
		}
	}
	return expired, renotified, nil
}

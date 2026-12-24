// Package collect is the collect (pull payment) service: a payee asks a payer
// for money, the payer approves or declines, and an approval starts an
// ordinary push payment (ADR-015). It has its own small state machine and
// never touches transaction state itself.
package collect

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// State of a collect request.
type State string

const (
	Pending  State = "PENDING"
	Approved State = "APPROVED"
	Declined State = "DECLINED"
	Expired  State = "EXPIRED"
)

// Collect is one request for money.
type Collect struct {
	ID           string // txnId-format id chosen by the requester's PSP
	MsgID        string // message id of the creating request
	PayerVPA     string
	PayeeVPA     string
	Amount       *openupiv1.Amount
	Note         string
	RequesterPSP string
	State        State
	ExpiresAt    time.Time
	CreatedAt    time.Time
	Notified     bool // the payer's PSP has been told

	// ApprovedAt is when the latest approval won; the zero time when none has.
	// A collect that stays APPROVED with no payment behind it (the switch died
	// between the approval and the payment) is found by its age.
	ApprovedAt time.Time
	// PaymentTxnID is the payment started by the latest approval.
	PaymentTxnID string
	// LastMsgID and LastCode remember the latest response, so a retry of it
	// returns the same answer instead of starting a second payment.
	LastMsgID string
	LastCode  openupiv1.ResponseCode
}

var (
	// ErrBadRequest is returned for a request that is malformed.
	ErrBadRequest = errors.New("collect: bad request")
	// ErrNotFound is returned for an unknown collect id.
	ErrNotFound = errors.New("collect: not found")
)

// Store keeps collects. Transition must be atomic: it is what makes the first
// answer win.
type Store interface {
	// Create stores c, or returns the existing collect with the same id.
	Create(ctx context.Context, c Collect) (existing Collect, created bool, err error)
	Get(ctx context.Context, id string) (Collect, error)
	// Transition applies change to the collect only if it is in state from. It
	// reports whether it did, and returns the collect as it stands afterwards.
	Transition(ctx context.Context, id string, from State, change func(*Collect)) (Collect, bool, error)
	// Open lists collects still PENDING, oldest first.
	Open(ctx context.Context) ([]Collect, error)
	// Approved lists collects in APPROVED, oldest approval first.
	Approved(ctx context.Context) ([]Collect, error)
}

// Memory is an in-memory Store.
type Memory struct {
	mu sync.Mutex
	m  map[string]Collect
}

func NewMemory() *Memory { return &Memory{m: map[string]Collect{}} }

func (s *Memory) Create(_ context.Context, c Collect) (Collect, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.m[c.ID]; ok {
		return old, false, nil
	}
	s.m[c.ID] = c
	return c, true, nil
}

func (s *Memory) Get(_ context.Context, id string) (Collect, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.m[id]
	if !ok {
		return Collect{}, ErrNotFound
	}
	return c, nil
}

func (s *Memory) Transition(_ context.Context, id string, from State, change func(*Collect)) (Collect, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.m[id]
	if !ok {
		return Collect{}, false, ErrNotFound
	}
	if c.State != from {
		return c, false, nil
	}
	change(&c)
	s.m[id] = c
	return c, true, nil
}

func (s *Memory) Open(_ context.Context) ([]Collect, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Collect
	for _, c := range s.m {
		if c.State == Pending {
			out = append(out, c)
		}
	}
	// Oldest first, id as the tiebreak, so a sweep is deterministic.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && (out[j].CreatedAt.Before(out[j-1].CreatedAt) ||
			out[j].CreatedAt.Equal(out[j-1].CreatedAt) && out[j].ID < out[j-1].ID); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

func (s *Memory) Approved(_ context.Context) ([]Collect, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Collect
	for _, c := range s.m {
		if c.State == Approved {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ApprovedAt.Equal(out[j].ApprovedAt) {
			return out[i].ApprovedAt.Before(out[j].ApprovedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Payer starts the payment an approval leads to. *orchestrator.Orchestrator
// satisfies it.
type Payer interface {
	Pay(ctx context.Context, req *openupiv1.PayRequest) (*openupiv1.PayResponse, error)
	GetTxnStatus(ctx context.Context, req *openupiv1.GetTxnStatusRequest) (*openupiv1.GetTxnStatusResponse, error)
}

// Notifier tells a PSP that someone is asking one of its customers for money.
type Notifier interface {
	NotifyCollect(ctx context.Context, psp string, n *openupiv1.NotifyCollectRequest) error
}

// PSPs says which PSP serves a VPA.
type PSPs interface {
	PSPFor(vpa string) (string, bool)
}

// Config tunes the service.
type Config struct {
	Cell          txnid.Cell
	ParticipantID string
	DefaultTTL    time.Duration // when the request names none
	MinTTL        time.Duration
	MaxTTL        time.Duration
	// ApprovalGrace is how long an approval may sit with no payment behind it
	// before it is treated as lost. It must be longer than a payment call can
	// take, or a payment still starting would be mistaken for one that never did.
	ApprovalGrace time.Duration
}

// Service is the collect service.
type Service struct {
	cfg   Config
	store Store
	vpa   orchestrator.VPAResolver
	pay   Payer
	note  Notifier
	psps  PSPs
	now   func() time.Time
	log   *slog.Logger
}

// New builds the service. A nil clock means time.Now; a nil logger discards.
func New(cfg Config, store Store, vpa orchestrator.VPAResolver, pay Payer, note Notifier, psps PSPs, now func() time.Time, log *slog.Logger) *Service {
	if cfg.DefaultTTL == 0 {
		cfg.DefaultTTL = 30 * time.Minute
	}
	if cfg.MinTTL == 0 {
		cfg.MinTTL = time.Minute
	}
	if cfg.MaxTTL == 0 {
		cfg.MaxTTL = 24 * time.Hour
	}
	if cfg.ApprovalGrace == 0 {
		cfg.ApprovalGrace = 2 * time.Minute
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
	return &Service{cfg: cfg, store: store, vpa: vpa, pay: pay, note: note, psps: psps, now: now, log: log}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

func (s *Service) header(id, msg string) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: "v1", TxnId: id, MsgId: msg, ParticipantId: s.cfg.ParticipantID, SentAt: timestamppb.New(s.now())}
}

func protoState(st State) openupiv1.CollectState {
	switch st {
	case Pending:
		return openupiv1.CollectState_COLLECT_STATE_PENDING
	case Approved:
		return openupiv1.CollectState_COLLECT_STATE_APPROVED
	case Declined:
		return openupiv1.CollectState_COLLECT_STATE_DECLINED
	case Expired:
		return openupiv1.CollectState_COLLECT_STATE_EXPIRED
	}
	return openupiv1.CollectState_COLLECT_STATE_UNSPECIFIED
}

func (s *Service) parseID(h *openupiv1.Header) (string, error) {
	id, err := txnid.Parse(h.GetTxnId())
	if err != nil || h.GetMsgId() == "" {
		return "", fmt.Errorf("%w: bad txn_id or msg_id", ErrBadRequest)
	}
	if id.Cell() != s.cfg.Cell {
		return "", fmt.Errorf("%w: wrong cell", ErrBadRequest)
	}
	return id.String(), nil
}

// Create records a collect request and tells the payer's PSP. A retry with the
// same (txn_id, msg_id) returns the stored result; the same txn_id with a new
// msg_id is DUPLICATE.
func (s *Service) Create(ctx context.Context, req *openupiv1.CollectRequest) (*openupiv1.CollectResponse, error) {
	h := req.GetHeader()
	id, err := s.parseID(h)
	if err != nil {
		return nil, err
	}
	amt := req.GetAmount().GetMinorUnits()
	if amt <= 0 || req.GetPayerVpa() == "" || req.GetPayeeVpa() == "" || req.GetPayerVpa() == req.GetPayeeVpa() {
		return nil, fmt.Errorf("%w: need two different VPAs and a positive amount", ErrBadRequest)
	}
	ttl := time.Duration(req.GetTtlSeconds()) * time.Second
	if ttl == 0 {
		ttl = s.cfg.DefaultTTL
	}
	if ttl < s.cfg.MinTTL || ttl > s.cfg.MaxTTL {
		return nil, fmt.Errorf("%w: ttl must be between %s and %s", ErrBadRequest, s.cfg.MinTTL, s.cfg.MaxTTL)
	}
	for _, v := range []string{req.GetPayerVpa(), req.GetPayeeVpa()} {
		if _, err := s.vpa.Resolve(ctx, v); err != nil {
			return &openupiv1.CollectResponse{Header: s.header(id, h.GetMsgId()), Code: openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA}, nil
		}
	}

	now := s.now()
	c := Collect{
		ID: id, MsgID: h.GetMsgId(), PayerVPA: req.GetPayerVpa(), PayeeVPA: req.GetPayeeVpa(), Amount: req.GetAmount(),
		Note: req.GetNote(), RequesterPSP: h.GetParticipantId(), State: Pending, ExpiresAt: now.Add(ttl), CreatedAt: now,
	}
	existing, created, err := s.store.Create(ctx, c)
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
	s.tell(ctx, c)
	return s.createResponse(c, h.GetMsgId(), openupiv1.ResponseCode_RESPONSE_CODE_OK), nil
}

func (s *Service) createResponse(c Collect, msg string, code openupiv1.ResponseCode) *openupiv1.CollectResponse {
	return &openupiv1.CollectResponse{Header: s.header(c.ID, msg), Code: code, State: protoState(c.State), ExpiresAt: timestamppb.New(c.ExpiresAt)}
}

// tell sends the notification once and records that it was delivered.
func (s *Service) tell(ctx context.Context, c Collect) {
	psp, ok := s.psps.PSPFor(c.PayerVPA)
	if !ok {
		s.log.Warn("collect: no PSP for payer; it will be retried", "collect", c.ID)
		return
	}
	err := s.note.NotifyCollect(ctx, psp, &openupiv1.NotifyCollectRequest{
		Header: s.header(c.ID, "n1"), PayerVpa: c.PayerVPA, PayeeVpa: c.PayeeVPA, Amount: c.Amount, Note: c.Note,
		ExpiresAt: timestamppb.New(c.ExpiresAt),
	})
	if err != nil {
		s.log.Warn("collect: notifying the payer's PSP failed; it will be retried", "collect", c.ID, "psp", psp, "err", err.Error())
		return
	}
	s.store.Transition(ctx, c.ID, Pending, func(x *Collect) { x.Notified = true })
}

// Respond records the payer's answer. Declining ends the collect. Approving
// starts a payment; if that payment definitely fails the collect goes back to
// PENDING so the payer can try again until it expires.
func (s *Service) Respond(ctx context.Context, req *openupiv1.RespondCollectRequest) (*openupiv1.RespondCollectResponse, error) {
	h := req.GetHeader()
	id, err := s.parseID(h)
	if err != nil {
		return nil, err
	}
	c, err := s.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// Only the PSP of the payer may answer for the payer. Any signed participant that
	// knows an id (the requester's PSP always does) could otherwise decline it, or try PINs.
	if psp, ok := s.psps.PSPFor(c.PayerVPA); !ok || psp != h.GetParticipantId() {
		return nil, ErrNotFound
	}
	if c.LastMsgID == h.GetMsgId() { // a retry of the last answer
		return s.respondResponse(ctx, c, h.GetMsgId(), c.LastCode), nil
	}
	if c.State == Pending && !s.now().Before(c.ExpiresAt) {
		c, _, _ = s.store.Transition(ctx, id, Pending, func(x *Collect) { x.State = Expired })
	}
	if c.State == Expired {
		return s.respondResponse(ctx, c, h.GetMsgId(), openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_EXPIRED), nil
	}
	if c.State != Pending {
		return s.respondResponse(ctx, c, h.GetMsgId(), openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_NOT_PENDING), nil
	}

	if !req.GetApprove() {
		code := openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_DECLINED
		c, won, err := s.store.Transition(ctx, id, Pending, func(x *Collect) { x.State, x.LastMsgID, x.LastCode = Declined, h.GetMsgId(), code })
		if err != nil {
			return nil, err
		}
		if !won {
			code = openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_NOT_PENDING
		}
		return s.respondResponse(ctx, c, h.GetMsgId(), code), nil
	}
	if len(req.GetEncryptedPinBlock()) == 0 {
		return nil, fmt.Errorf("%w: approving needs a PIN", ErrBadRequest)
	}

	// The first approval wins: only one caller moves PENDING to APPROVED.
	payID, err := txnid.New(s.cfg.Cell, s.now(), rand.Reader)
	if err != nil {
		return nil, err
	}
	c, won, err := s.store.Transition(ctx, id, Pending, func(x *Collect) {
		x.State, x.PaymentTxnID, x.LastMsgID, x.ApprovedAt = Approved, payID.String(), h.GetMsgId(), s.now()
		x.LastCode = openupiv1.ResponseCode_RESPONSE_CODE_UNSPECIFIED // not known until the payment answers
	})
	if err != nil {
		return nil, err
	}
	if !won {
		return s.respondResponse(ctx, c, h.GetMsgId(), openupiv1.ResponseCode_RESPONSE_CODE_COLLECT_NOT_PENDING), nil
	}

	resp, perr := s.pay.Pay(ctx, &openupiv1.PayRequest{
		Header:   &openupiv1.Header{ApiVersion: "v1", TxnId: c.PaymentTxnID, MsgId: "p1", ParticipantId: h.GetParticipantId(), SentAt: timestamppb.New(s.now())},
		PayerVpa: c.PayerVPA, PayeeVpa: c.PayeeVPA, Amount: c.Amount, EncryptedPinBlock: req.GetEncryptedPinBlock(), Note: c.Note,
	})
	code := openupiv1.ResponseCode_RESPONSE_CODE_OK
	switch {
	case errors.Is(perr, orchestrator.ErrBusy):
		// The switch refused to start the payment, and this was the only call with
		// its id, so there is no payment. The payer may approve again (ADR-107).
		if _, _, err := s.store.Transition(ctx, id, Approved, func(x *Collect) {
			x.State, x.PaymentTxnID, x.ApprovedAt = Pending, "", time.Time{}
		}); err != nil {
			return nil, err // stays APPROVED; the sweep finds that the payment never started
		}
		return nil, perr
	case perr != nil:
		// No answer is not a failure: the payment may be running. It stays
		// APPROVED and its state is read through GetCollectStatus.
		s.log.Warn("collect: payment call returned an error", "collect", id, "payment", c.PaymentTxnID, "err", perr.Error())
		code = openupiv1.ResponseCode_RESPONSE_CODE_DEEMED
	case definitelyFailed(resp.GetState()):
		// The payment ended without taking money (wrong PIN, no funds, a
		// limit). The payer may try again, so the collect goes back to PENDING;
		// the failed payment stays in the switch's records under its own id.
		code = resp.GetCode()
		c, _, _ = s.store.Transition(ctx, id, Approved, func(x *Collect) {
			x.State, x.PaymentTxnID, x.LastCode, x.ApprovedAt = Pending, "", code, time.Time{}
		})
		return s.respondResponse(ctx, c, h.GetMsgId(), code), nil
	default:
		code = resp.GetCode()
	}
	c, _, _ = s.store.Transition(ctx, id, Approved, func(x *Collect) { x.LastCode = code })
	return s.respondResponse(ctx, c, h.GetMsgId(), code), nil
}

// definitelyFailed reports a payment state that is final and moved no money.
// DEEMED is not one of them: its outcome is unknown, so the collect stays APPROVED.
func definitelyFailed(st openupiv1.TxnState) bool {
	switch st {
	case openupiv1.TxnState_TXN_STATE_DECLINED, openupiv1.TxnState_TXN_STATE_FAILED, openupiv1.TxnState_TXN_STATE_REVERSED:
		return true
	}
	return false
}

func (s *Service) respondResponse(ctx context.Context, c Collect, msg string, code openupiv1.ResponseCode) *openupiv1.RespondCollectResponse {
	out := &openupiv1.RespondCollectResponse{Header: s.header(c.ID, msg), Code: code, State: protoState(c.State), PaymentTxnId: c.PaymentTxnID}
	out.PaymentState = s.paymentState(ctx, c)
	return out
}

func (s *Service) paymentState(ctx context.Context, c Collect) openupiv1.TxnState {
	if c.PaymentTxnID == "" {
		return openupiv1.TxnState_TXN_STATE_UNSPECIFIED
	}
	r, err := s.pay.GetTxnStatus(ctx, &openupiv1.GetTxnStatusRequest{Header: s.header(c.PaymentTxnID, "s1")})
	if err != nil {
		return openupiv1.TxnState_TXN_STATE_UNSPECIFIED
	}
	return r.GetState()
}

// Status returns a collect and, once approved, the state of its payment.
func (s *Service) Status(ctx context.Context, req *openupiv1.GetCollectStatusRequest) (*openupiv1.GetCollectStatusResponse, error) {
	id, err := s.parseID(&openupiv1.Header{TxnId: req.GetHeader().GetTxnId(), MsgId: "x"})
	if err != nil {
		return nil, err
	}
	c, err := s.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.State == Pending && !s.now().Before(c.ExpiresAt) {
		c, _, _ = s.store.Transition(ctx, id, Pending, func(x *Collect) { x.State = Expired })
	}
	if c.State == Approved && s.releaseLost(ctx, c) {
		c, _ = s.store.Get(ctx, id)
	}
	pay := s.paymentState(ctx, c)
	if c.State == Approved && definitelyFailed(pay) {
		// The payment was in doubt when it was approved and has since ended without
		// moving money (DEEMED, then failed or reversed). Without this the collect would
		// stay APPROVED for ever and the payer could never try again.
		failed := c
		if back, won, _ := s.store.Transition(ctx, id, Approved, func(x *Collect) {
			x.State, x.PaymentTxnID, x.LastCode, x.ApprovedAt = Pending, "", openupiv1.ResponseCode_RESPONSE_CODE_UNSPECIFIED, time.Time{}
		}); won {
			c, pay = back, openupiv1.TxnState_TXN_STATE_UNSPECIFIED
			s.log.Info("collect: the approved payment ended without moving money; the collect is pending again", "collect", id, "payment", failed.PaymentTxnID)
		}
	}
	return &openupiv1.GetCollectStatusResponse{
		Header: s.header(c.ID, req.GetHeader().GetMsgId()), State: protoState(c.State), Code: c.LastCode,
		PaymentTxnId: c.PaymentTxnID, PaymentState: pay,
	}, nil
}

// Sweep expires overdue collects and re-sends notifications the payer's PSP
// has not acknowledged. Run it on a timer; it is safe to run from many workers.
func (s *Service) Sweep(ctx context.Context) (expired, renotified int, err error) {
	open, err := s.store.Open(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, c := range open {
		if !s.now().Before(c.ExpiresAt) {
			if _, won, _ := s.store.Transition(ctx, c.ID, Pending, func(x *Collect) { x.State = Expired }); won {
				expired++
			}
			continue
		}
		if !c.Notified {
			s.tell(ctx, c)
			renotified++
		}
	}
	// An approval whose payment never started cannot be completed (the PIN is
	// gone), so it goes back to PENDING and the payer approves again.
	stuck, err := s.store.Approved(ctx)
	if err != nil {
		return expired, renotified, err
	}
	for _, c := range stuck {
		s.releaseLost(ctx, c)
	}
	return expired, renotified, nil
}

// releaseLost returns an APPROVED collect to PENDING when its payment does not
// exist at all and the approval is older than the grace period. A payment that
// exists, in any state, is never touched here: only the switch's own record of
// it (Status) decides what a started payment became. An unreadable answer is
// not "does not exist": on any error other than a clean not-found nothing changes.
func (s *Service) releaseLost(ctx context.Context, c Collect) bool {
	if c.State != Approved || c.PaymentTxnID == "" || s.now().Sub(c.ApprovedAt) < s.cfg.ApprovalGrace {
		return false
	}
	_, err := s.pay.GetTxnStatus(ctx, &openupiv1.GetTxnStatusRequest{Header: s.header(c.PaymentTxnID, "s1")})
	if !errors.Is(err, orchestrator.ErrNotFound) {
		return false
	}
	changed := false
	_, won, _ := s.store.Transition(ctx, c.ID, Approved, func(x *Collect) {
		if x.PaymentTxnID != c.PaymentTxnID { // approved again meanwhile: not the one we looked at
			return
		}
		changed = true
		x.State, x.PaymentTxnID, x.LastCode, x.ApprovedAt = Pending, "", openupiv1.ResponseCode_RESPONSE_CODE_UNSPECIFIED, time.Time{}
	})
	won = won && changed
	if won {
		s.log.Warn("collect: the approval's payment never started; the collect is pending again", "collect", c.ID, "payment", c.PaymentTxnID)
	}
	return won
}

// HandlePSPs maps a VPA handle (the part after @) to a PSP id.
type HandlePSPs map[string]string

func (h HandlePSPs) PSPFor(vpa string) (string, bool) {
	_, handle, ok := strings.Cut(vpa, "@")
	if !ok {
		return "", false
	}
	psp, ok := h[handle]
	return psp, ok
}

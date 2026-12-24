// Package bank is the sample bank server: the BankService the switch calls,
// backed by the ledger. One image serves many banks; a Profile makes a bank
// slow, flaky or duplicate-happy.
package bank

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank/ledger"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// PINVerifier checks an encrypted PIN block for an account. The sample uses a
// static PIN; a SoftHSM-backed verifier replaces it behind this port.
type PINVerifier interface {
	Verify(ctx context.Context, accountRef string, block []byte) bool
}

// StaticPIN accepts one fixed PIN for every account. For tests and the demo.
type StaticPIN string

func (p StaticPIN) Verify(_ context.Context, _ string, block []byte) bool {
	return string(block) == string(p)
}

// DropMode says what happens to a reply the profile drops.
type DropMode int

const (
	// DropBefore: the request is ignored and the caller times out.
	DropBefore DropMode = iota + 1
	// DropAfter: the request is processed, then the reply is lost. This is the
	// dangerous case: the bank did the work and the switch cannot tell.
	DropAfter
	// DelayLate: the caller times out, but the request is still processed
	// later. This is a request delayed in the network: the switch has given up
	// and may already have decided the transaction failed when it lands.
	DelayLate
)

// Op names the bank operations, for fault profiles.
const (
	OpValAdd          = "valadd"
	OpDebit           = "debit"
	OpCredit          = "credit"
	OpCapture         = "capture"
	OpReversal        = "reversal"
	OpCheckTxn        = "checktxn"
	OpRegisterMandate = "regmandate"
	OpCancelMandate   = "cancelmandate"
	OpLite            = "lite"
)

// Profile is a bank's failure behaviour. The zero value is a healthy bank.
type Profile struct {
	Name string
	// Delay is added before every reply.
	Delay time.Duration
	// Drop loses the reply of an operation.
	Drop map[string]DropMode
	// RejectCredit makes every credit fail with this code when non-zero.
	RejectCredit openupiv1.ResponseCode
	// Chaos adds random faults on top of the fixed ones. Nil means none.
	Chaos *Chaos
}

// Chaos injects random faults, decided per request from a seeded generator so a
// failing run can be repeated. Rates are probabilities between 0 and 1.
type Chaos struct {
	Seed         int64
	DropBefore   float64 // request ignored
	DropAfter    float64 // processed, reply lost
	Late         float64 // processed after the caller gave up
	LateBy       time.Duration
	RejectCredit float64 // credit refused
}

// Service implements the bank side of the protocol.
type Service struct {
	bankID string
	ledger *ledger.Ledger
	pin    PINVerifier

	mu      sync.Mutex
	profile Profile
	rng     *rand.Rand
	replies map[string]any // (txn_id, msg_id) → stored response

	journal *journal // nil keeps everything in memory only
}

// New builds a Service.
func New(bankID string, l *ledger.Ledger, pin PINVerifier, p Profile) *Service {
	s := &Service{bankID: bankID, ledger: l, pin: pin, replies: map[string]any{}}
	s.SetProfile(p)
	return s
}

// SetProfile replaces the failure behaviour. Tests use it to heal a bank.
func (s *Service) SetProfile(p Profile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profile = p
	s.rng = nil
	if p.Chaos != nil {
		s.rng = rand.New(rand.NewSource(p.Chaos.Seed))
	}
}

// faults is what applies to one request, decided once so the answer is stable.
type faults struct {
	mode   DropMode
	late   time.Duration
	delay  time.Duration
	reject openupiv1.ResponseCode // a credit is refused with this code; unspecified is not refused
}

func (s *Service) roll(op string) faults {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := faults{mode: s.profile.Drop[op], delay: s.profile.Delay, reject: s.profile.RejectCredit}
	if c := s.profile.Chaos; c != nil && s.rng != nil {
		r := s.rng.Float64()
		if f.mode == 0 {
			switch {
			case r < c.DropBefore:
				f.mode = DropBefore
			case r < c.DropBefore+c.DropAfter:
				f.mode = DropAfter
			case r < c.DropBefore+c.DropAfter+c.Late:
				f.mode = DelayLate
				f.late = time.Duration(float64(c.LateBy) * (0.2 + 0.8*s.rng.Float64()))
			}
		}
		if s.rng.Float64() < c.RejectCredit && f.reject == openupiv1.ResponseCode_RESPONSE_CODE_UNSPECIFIED {
			f.reject = openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED
		}
	}
	return f
}

// Ledger exposes the ledger for tests and the demo.
func (s *Service) Ledger() *ledger.Ledger { return s.ledger }

func (s *Service) hdr(h *openupiv1.Header) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: h.GetApiVersion(), TxnId: h.GetTxnId(), MsgId: h.GetMsgId(), ParticipantId: s.bankID}
}

// serve applies the profile and the idempotency cache around one operation.
// do runs at most once per (txn_id, msg_id); a retry gets the stored reply.
func serve[T proto.Message](ctx context.Context, s *Service, op string, r request, do func() T) (T, error) {
	return serveF(ctx, s, s.roll(op), r, func(faults) T { return do() })
}

// ErrBadHeader is returned for a request with no transaction or message id: the
// pair is the idempotency key, so without it nothing can be done safely.
var ErrBadHeader = errors.New("bank: a request needs a txn_id and a msg_id")

func serveF[T proto.Message](ctx context.Context, s *Service, f faults, r request, do func(faults) T) (T, error) {
	var zero T
	h := r.GetHeader()
	if h.GetTxnId() == "" || h.GetMsgId() == "" {
		return zero, ErrBadHeader
	}
	if f.mode == DropBefore {
		<-ctx.Done()
		return zero, ctx.Err()
	}
	// The operation is part of the key, so a message id reused by mistake for a
	// different operation cannot be answered with the wrong kind of reply.
	key := fmt.Sprintf("%T/%s/%s", zero, h.GetTxnId(), h.GetMsgId())
	if f.mode == DelayLate {
		go func() {
			time.Sleep(f.late)
			_, _ = exec(s, key, f, r, do)
		}()
		<-ctx.Done()
		return zero, ctx.Err()
	}
	resp, err := exec(s, key, f, r, do)
	if err != nil {
		return zero, err
	}
	if err := wait(ctx, f); err != nil {
		return zero, err
	}
	return resp, nil
}

// request is any message of the bank protocol.
type request interface {
	proto.Message
	GetHeader() *openupiv1.Header
}

// exec runs do at most once per key and returns the stored reply on a repeat.
// With a journal, the reply is given only once the operation is on disk; an
// error means the caller must treat the outcome as unknown.
func exec[T proto.Message](s *Service, key string, f faults, r request, do func(faults) T) (T, error) {
	var zero T
	if s.journal != nil {
		s.journal.mu.Lock()
		defer s.journal.mu.Unlock()
		if err := s.journal.failed; err != nil {
			return zero, err
		}
	}
	s.mu.Lock()
	if v, ok := s.replies[key]; ok {
		s.mu.Unlock()
		return v.(T), nil
	}
	s.mu.Unlock()
	var resp T
	run := func() proto.Message { resp = do(f); return resp }
	if s.journal != nil && !readOnly(r) {
		if err := s.journal.record(s, f.reject, r, run); err != nil {
			return zero, err
		}
	} else {
		run()
	}
	s.mu.Lock()
	s.replies[key] = resp
	s.mu.Unlock()
	return resp, nil
}

func wait(ctx context.Context, f faults) error {
	if f.mode == DropAfter {
		<-ctx.Done()
		return ctx.Err()
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *Service) ValAdd(ctx context.Context, r *openupiv1.ValAddRequest) (*openupiv1.ValAddResponse, error) {
	return serve(ctx, s, OpValAdd, r, func() *openupiv1.ValAddResponse {
		name, ok := s.ledger.Name(r.GetAccountRef())
		code := openupiv1.ResponseCode_RESPONSE_CODE_OK
		if !ok {
			code = openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
		}
		return &openupiv1.ValAddResponse{Header: s.hdr(r.GetHeader()), Code: code, PayeeName: name}
	})
}

func (s *Service) Debit(ctx context.Context, r *openupiv1.DebitRequest) (*openupiv1.DebitResponse, error) {
	return serve(ctx, s, OpDebit, r, func() *openupiv1.DebitResponse {
		ref := r.GetAccountRef()
		resp := &openupiv1.DebitResponse{Header: s.hdr(r.GetHeader())}
		if r.GetReserveId() != "" {
			// No PIN: an AI agent's payment from its reserve, which the ledger checks (ADR-087).
			resp.HoldRef, resp.Code = s.ledger.HoldReserve(r.GetHeader().GetTxnId(), ref, r.GetReserveId(), r.GetAgentId(), r.GetPayeeVpa(), r.GetAmount().GetMinorUnits())
			return resp
		}
		if r.GetLite() {
			// No PIN: a Lite payment, from the Lite balance, within limits the ledger enforces (ADR-059).
			resp.HoldRef, resp.Code = s.ledger.HoldLite(r.GetHeader().GetTxnId(), ref, r.GetAmount().GetMinorUnits())
			return resp
		}
		if r.GetMandateId() != "" {
			// No PIN: the mandate is the authority, and the ledger enforces it.
			resp.HoldRef, resp.Code = s.ledger.HoldUnderMandate(r.GetHeader().GetTxnId(), r.GetMandateId(), ref, r.GetPayeeVpa(), r.GetAmount().GetMinorUnits())
			return resp
		}
		if !s.verifyPIN(ctx, ref, r.GetEncryptedPinBlock()) {
			resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN
			if s.ledger.RecordBadPIN(ref) {
				resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_PIN_ATTEMPTS_EXCEEDED
			}
			return resp
		}
		s.ledger.ClearBadPINs(ref)
		resp.HoldRef, resp.Code = s.ledger.Hold(r.GetHeader().GetTxnId(), ref, r.GetAmount().GetMinorUnits())
		return resp
	})
}

func (s *Service) Credit(ctx context.Context, r *openupiv1.CreditRequest) (*openupiv1.CreditResponse, error) {
	return s.credit(ctx, r, s.roll(OpCredit))
}

func (s *Service) credit(ctx context.Context, r *openupiv1.CreditRequest, f faults) (*openupiv1.CreditResponse, error) {
	return serveF(ctx, s, f, r, func(f faults) *openupiv1.CreditResponse {
		if f.reject != openupiv1.ResponseCode_RESPONSE_CODE_UNSPECIFIED {
			return &openupiv1.CreditResponse{Header: s.hdr(r.GetHeader()), Code: f.reject}
		}
		ref, code := s.ledger.Credit(r.GetHeader().GetTxnId(), r.GetAccountRef(), r.GetAmount().GetMinorUnits())
		return &openupiv1.CreditResponse{Header: s.hdr(r.GetHeader()), Code: code, CreditRef: ref}
	})
}

func (s *Service) Capture(ctx context.Context, r *openupiv1.CaptureRequest) (*openupiv1.CaptureResponse, error) {
	return serve(ctx, s, OpCapture, r, func() *openupiv1.CaptureResponse {
		return &openupiv1.CaptureResponse{Header: s.hdr(r.GetHeader()), Code: s.ledger.Capture(r.GetHoldRef())}
	})
}

func (s *Service) Reversal(ctx context.Context, r *openupiv1.ReversalRequest) (*openupiv1.ReversalResponse, error) {
	return serve(ctx, s, OpReversal, r, func() *openupiv1.ReversalResponse {
		return &openupiv1.ReversalResponse{Header: s.hdr(r.GetHeader()), Code: s.ledger.Release(r.GetHoldRef())}
	})
}

func (s *Service) CheckTxn(ctx context.Context, r *openupiv1.CheckTxnRequest) (*openupiv1.CheckTxnResponse, error) {
	// CheckTxn is a read, so it is never cached: the answer can change.
	f := s.roll(OpCheckTxn)
	if f.mode != 0 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := wait(ctx, f); err != nil {
		return nil, err
	}
	if s.journal == nil {
		return s.checkTxn(r), nil
	}
	s.journal.mu.Lock()
	defer s.journal.mu.Unlock()
	if err := s.journal.failed; err != nil {
		return nil, err
	}
	if !r.GetFence() {
		return s.checkTxn(r), nil
	}
	// A fence is a promise that a late debit or credit will be refused, so it must survive a restart.
	var resp *openupiv1.CheckTxnResponse
	err := s.journal.record(s, 0, r, func() proto.Message { resp = s.checkTxn(r); return resp })
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (s *Service) checkTxn(r *openupiv1.CheckTxnRequest) *openupiv1.CheckTxnResponse {
	txn := r.GetHeader().GetTxnId()
	st := s.ledger.Status(txn)
	if r.GetFence() {
		st = s.ledger.Fence(txn)
	}
	return &openupiv1.CheckTxnResponse{
		Header: s.hdr(r.GetHeader()), Code: openupiv1.ResponseCode_RESPONSE_CODE_OK,
		HoldPlaced: st.HoldPlaced, CreditPosted: st.CreditPosted, Captured: st.Captured, Reversed: st.Reversed, HoldRef: st.HoldRef,
	}
}

// Report implements the bank's end-of-period report for reconciliation.
func (s *Service) Report(ctx context.Context, r *openupiv1.ReportRequest) (*openupiv1.ReportResponse, error) {
	f := s.roll(OpCheckTxn)
	if f.mode != 0 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := wait(ctx, f); err != nil {
		return nil, err
	}
	if s.journal != nil {
		s.journal.mu.Lock()
		defer s.journal.mu.Unlock()
		if err := s.journal.failed; err != nil {
			return nil, err
		}
	}
	resp := &openupiv1.ReportResponse{Header: s.hdr(r.GetHeader()), Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}
	for _, e := range s.ledger.Report(r.GetFrom().AsTime(), r.GetTo().AsTime()) {
		resp.Entries = append(resp.Entries, &openupiv1.ReportEntry{
			TxnId: e.TxnID, HoldPlaced: e.HoldPlaced, CreditPosted: e.CreditPosted, Captured: e.Captured, Reversed: e.Reversed,
			HoldMinor: e.HoldMinor, CreditMinor: e.CreditMinor, FirstSeen: timestamppb.New(e.FirstSeen),
		})
	}
	return resp, nil
}

// RegisterMandate checks the payer's PIN once and records the mandate.
func (s *Service) RegisterMandate(ctx context.Context, r *openupiv1.RegisterMandateRequest) (*openupiv1.RegisterMandateResponse, error) {
	return serve(ctx, s, OpRegisterMandate, r, func() *openupiv1.RegisterMandateResponse {
		ref := r.GetAccountRef()
		resp := &openupiv1.RegisterMandateResponse{Header: s.hdr(r.GetHeader())}
		if !s.verifyPIN(ctx, ref, r.GetEncryptedPinBlock()) {
			resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN
			if s.ledger.RecordBadPIN(ref) {
				resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_PIN_ATTEMPTS_EXCEEDED
			}
			return resp
		}
		s.ledger.ClearBadPINs(ref)
		resp.Code = s.ledger.RegisterMandate(ledger.Mandate{
			ID: r.GetMandateId(), Account: ref, PayeeVPA: r.GetPayeeVpa(), Max: r.GetMaxAmount().GetMinorUnits(),
			ValidFrom: r.GetValidFrom().AsTime(), ValidUntil: r.GetValidUntil().AsTime(),
			MinInterval: time.Duration(r.GetMinIntervalSeconds()) * time.Second,
		})
		return resp
	})
}

// CancelMandate revokes a mandate. It needs no PIN: ending an authorisation
// can only protect the payer.
func (s *Service) CancelMandate(ctx context.Context, r *openupiv1.CancelMandateRequest) (*openupiv1.CancelMandateResponse, error) {
	return serve(ctx, s, OpCancelMandate, r, func() *openupiv1.CancelMandateResponse {
		return &openupiv1.CancelMandateResponse{Header: s.hdr(r.GetHeader()), Code: s.ledger.CancelMandate(r.GetAccountRef(), r.GetMandateId())}
	})
}

func inr(minor int64) *openupiv1.Amount { return &openupiv1.Amount{MinorUnits: minor, Currency: "INR"} }

// LiteTopUp checks the PIN and moves money into the account's Lite balance (ADR-059).
func (s *Service) LiteTopUp(ctx context.Context, r *openupiv1.LiteTopUpRequest) (*openupiv1.LiteTopUpResponse, error) {
	return serve(ctx, s, OpLite, r, func() *openupiv1.LiteTopUpResponse {
		ref := r.GetAccountRef()
		resp := &openupiv1.LiteTopUpResponse{Header: s.hdr(r.GetHeader())}
		if r.GetAmount().GetCurrency() != "INR" {
			resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_INTERNAL
			return resp
		}
		if !s.verifyPIN(ctx, ref, r.GetEncryptedPinBlock()) {
			resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN
			if s.ledger.RecordBadPIN(ref) {
				resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_PIN_ATTEMPTS_EXCEEDED
			}
			return resp
		}
		s.ledger.ClearBadPINs(ref)
		bal, code := s.ledger.LiteTopUp(r.GetHeader().GetTxnId(), ref, r.GetAmount().GetMinorUnits())
		resp.Code, resp.Balance = code, inr(bal)
		return resp
	})
}

// LiteWithdraw moves the Lite balance back to the account. No PIN: it can only protect the payer.
func (s *Service) LiteWithdraw(ctx context.Context, r *openupiv1.LiteWithdrawRequest) (*openupiv1.LiteWithdrawResponse, error) {
	return serve(ctx, s, OpLite, r, func() *openupiv1.LiteWithdrawResponse {
		moved, code := s.ledger.LiteWithdraw(r.GetHeader().GetTxnId(), r.GetAccountRef())
		return &openupiv1.LiteWithdrawResponse{Header: s.hdr(r.GetHeader()), Code: code, Withdrawn: inr(moved)}
	})
}

// LiteBalance reports the Lite balance and today's Lite spending.
func (s *Service) LiteBalance(ctx context.Context, r *openupiv1.LiteBalanceRequest) (*openupiv1.LiteBalanceResponse, error) {
	return serve(ctx, s, OpLite, r, func() *openupiv1.LiteBalanceResponse {
		bal, spent, code := s.ledger.LiteBalance(r.GetAccountRef())
		return &openupiv1.LiteBalanceResponse{Header: s.hdr(r.GetHeader()), Code: code, Balance: inr(bal), SpentToday: inr(spent)}
	})
}

// ReserveCreate checks the PIN and blocks money for one AI agent (ADR-087).
func (s *Service) ReserveCreate(ctx context.Context, r *openupiv1.ReserveCreateRequest) (*openupiv1.ReserveCreateResponse, error) {
	return serve(ctx, s, OpLite, r, func() *openupiv1.ReserveCreateResponse {
		ref := r.GetAccountRef()
		resp := &openupiv1.ReserveCreateResponse{Header: s.hdr(r.GetHeader())}
		if !s.verifyPIN(ctx, ref, r.GetEncryptedPinBlock()) {
			resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN
			if s.ledger.RecordBadPIN(ref) {
				resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_PIN_ATTEMPTS_EXCEEDED
			}
			return resp
		}
		s.ledger.ClearBadPINs(ref)
		left, code := s.ledger.ReserveCreate(r.GetHeader().GetTxnId(), ref, r.GetReserveId(), r.GetAgentId(), r.GetAmount().GetMinorUnits(),
			r.GetPerPayment().GetMinorUnits(), time.Unix(r.GetExpiresAtUnix(), 0), r.GetPayees())
		resp.Code, resp.Remaining = code, inr(left)
		return resp
	})
}

// ReserveRelease ends a reserve and returns what is left. No PIN: it can only protect the payer.
func (s *Service) ReserveRelease(ctx context.Context, r *openupiv1.ReserveReleaseRequest) (*openupiv1.ReserveReleaseResponse, error) {
	return serve(ctx, s, OpLite, r, func() *openupiv1.ReserveReleaseResponse {
		moved, code := s.ledger.ReserveRelease(r.GetHeader().GetTxnId(), r.GetAccountRef(), r.GetReserveId())
		return &openupiv1.ReserveReleaseResponse{Header: s.hdr(r.GetHeader()), Code: code, Released: inr(moved)}
	})
}

// ReserveStatus reports a reserve.
func (s *Service) ReserveStatus(ctx context.Context, r *openupiv1.ReserveStatusRequest) (*openupiv1.ReserveStatusResponse, error) {
	return serve(ctx, s, OpLite, r, func() *openupiv1.ReserveStatusResponse {
		st, code := s.ledger.ReserveStatus(r.GetAccountRef(), r.GetReserveId())
		resp := &openupiv1.ReserveStatusResponse{Header: s.hdr(r.GetHeader()), Code: code}
		if code == openupiv1.ResponseCode_RESPONSE_CODE_OK {
			resp.Remaining, resp.Spent, resp.PerPayment = inr(st.Remaining), inr(st.Spent), inr(st.PerPayment)
			resp.ExpiresAtUnix, resp.AgentId, resp.Payees, resp.Status = st.Expires.Unix(), st.AgentID, st.Payees, st.Status
		}
		return resp
	})
}

// Package lite forwards a payer's Lite requests to their bank (ADR-059). The Lite balance is
// an account at the payer's bank; the switch resolves the address, passes the request on and
// keeps nothing, so it never holds a balance. Top-up needs the PIN, which only the bank sees.
package lite

import (
	"context"
	"errors"
	"fmt"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

// Bank is a bank that offers Lite.
type Bank interface {
	LiteTopUp(context.Context, *openupiv1.LiteTopUpRequest) (*openupiv1.LiteTopUpResponse, error)
	LiteWithdraw(context.Context, *openupiv1.LiteWithdrawRequest) (*openupiv1.LiteWithdrawResponse, error)
	LiteBalance(context.Context, *openupiv1.LiteBalanceRequest) (*openupiv1.LiteBalanceResponse, error)
}

// ErrBadRequest is a request that cannot be a Lite request: the sender's bug, not a decline.
var ErrBadRequest = errors.New("lite: bad request")

// ErrNotOffered is a payer whose bank does not offer Lite.
var ErrNotOffered = errors.New("lite: the payer's bank does not offer Lite")

// Service forwards Lite requests.
type Service struct {
	vpa   orchestrator.VPAResolver
	banks orchestrator.Router
}

// New builds a Service.
func New(vpa orchestrator.VPAResolver, banks orchestrator.Router) *Service {
	return &Service{vpa: vpa, banks: banks}
}

const maxField, maxPinBlock = 256, 512

func check(h *openupiv1.Header, vpa string) error {
	if h.GetTxnId() == "" || h.GetMsgId() == "" || len(h.GetMsgId()) > 64 {
		return fmt.Errorf("%w: the header needs a txn_id and a msg_id", ErrBadRequest)
	}
	if vpa == "" || len(vpa) > maxField {
		return fmt.Errorf("%w: payer_vpa", ErrBadRequest)
	}
	return nil
}

// errUnknownPayer is an address the directory does not know; it is answered as INVALID_VPA,
// as the orchestrator answers it for a payment.
var errUnknownPayer = errors.New("lite: unknown payer address")

const invalidVPA = openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA

// bankFor finds the payer's bank and account.
func (s *Service) bankFor(ctx context.Context, payerVPA string) (Bank, string, error) {
	acct, err := s.vpa.Resolve(ctx, payerVPA)
	if err != nil {
		return nil, "", errUnknownPayer
	}
	b, err := s.banks.Bank(ctx, acct.BankID)
	if err != nil {
		return nil, "", err
	}
	lb, ok := b.(Bank)
	if !ok {
		return nil, "", ErrNotOffered
	}
	return lb, acct.AccountRef, nil
}

// TopUp moves money into the payer's Lite balance, after their bank checks the PIN.
func (s *Service) TopUp(ctx context.Context, req *openupiv1.TopUpLiteRequest) (*openupiv1.TopUpLiteResponse, error) {
	if err := check(req.GetHeader(), req.GetPayerVpa()); err != nil {
		return nil, err
	}
	a := req.GetAmount()
	if a.GetCurrency() != "INR" || a.GetMinorUnits() <= 0 || len(req.GetEncryptedPinBlock()) > maxPinBlock {
		return nil, fmt.Errorf("%w: a top-up is a positive INR amount with a PIN block", ErrBadRequest)
	}
	b, ref, err := s.bankFor(ctx, req.GetPayerVpa())
	if errors.Is(err, errUnknownPayer) {
		return &openupiv1.TopUpLiteResponse{Header: req.GetHeader(), Code: invalidVPA}, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := b.LiteTopUp(ctx, &openupiv1.LiteTopUpRequest{Header: req.GetHeader(), AccountRef: ref, Amount: a, EncryptedPinBlock: req.GetEncryptedPinBlock()})
	if err != nil {
		return nil, err
	}
	return &openupiv1.TopUpLiteResponse{Header: req.GetHeader(), Code: r.GetCode(), Balance: r.GetBalance()}, nil
}

// Withdraw moves the payer's whole Lite balance back to their account.
func (s *Service) Withdraw(ctx context.Context, req *openupiv1.WithdrawLiteRequest) (*openupiv1.WithdrawLiteResponse, error) {
	if err := check(req.GetHeader(), req.GetPayerVpa()); err != nil {
		return nil, err
	}
	b, ref, err := s.bankFor(ctx, req.GetPayerVpa())
	if errors.Is(err, errUnknownPayer) {
		return &openupiv1.WithdrawLiteResponse{Header: req.GetHeader(), Code: invalidVPA}, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := b.LiteWithdraw(ctx, &openupiv1.LiteWithdrawRequest{Header: req.GetHeader(), AccountRef: ref})
	if err != nil {
		return nil, err
	}
	return &openupiv1.WithdrawLiteResponse{Header: req.GetHeader(), Code: r.GetCode(), Withdrawn: r.GetWithdrawn()}, nil
}

// Balance reads the payer's Lite balance from their bank.
func (s *Service) Balance(ctx context.Context, req *openupiv1.GetLiteBalanceRequest) (*openupiv1.GetLiteBalanceResponse, error) {
	if err := check(req.GetHeader(), req.GetPayerVpa()); err != nil {
		return nil, err
	}
	b, ref, err := s.bankFor(ctx, req.GetPayerVpa())
	if errors.Is(err, errUnknownPayer) {
		return &openupiv1.GetLiteBalanceResponse{Header: req.GetHeader(), Code: invalidVPA}, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := b.LiteBalance(ctx, &openupiv1.LiteBalanceRequest{Header: req.GetHeader(), AccountRef: ref})
	if err != nil {
		return nil, err
	}
	return &openupiv1.GetLiteBalanceResponse{Header: req.GetHeader(), Code: r.GetCode(), Balance: r.GetBalance(), SpentToday: r.GetSpentToday()}, nil
}

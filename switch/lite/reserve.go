package lite

import (
	"context"
	"errors"
	"fmt"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

// Agent reserves (ADR-087) travel the same way as Lite: the switch resolves the payer's address,
// passes the request to their bank and keeps nothing. The bank holds the reserve and decides
// every payment from it; creating one needs the PIN, which only the bank sees.

// ReserveBank is a bank that offers agent reserves.
type ReserveBank interface {
	ReserveCreate(context.Context, *openupiv1.ReserveCreateRequest) (*openupiv1.ReserveCreateResponse, error)
	ReserveRelease(context.Context, *openupiv1.ReserveReleaseRequest) (*openupiv1.ReserveReleaseResponse, error)
	ReserveStatus(context.Context, *openupiv1.ReserveStatusRequest) (*openupiv1.ReserveStatusResponse, error)
}

// ErrReserveNotOffered is a payer whose bank does not offer agent reserves.
var ErrReserveNotOffered = errors.New("lite: the payer's bank does not offer agent reserves")

func (s *Service) reserveBankFor(ctx context.Context, payerVPA string) (ReserveBank, string, error) {
	acct, err := s.vpa.Resolve(ctx, payerVPA)
	if err != nil {
		return nil, "", errUnknownPayer
	}
	b, err := s.banks.Bank(ctx, acct.BankID)
	if err != nil {
		return nil, "", err
	}
	rb, ok := b.(ReserveBank)
	if !ok {
		return nil, "", ErrReserveNotOffered
	}
	return rb, acct.AccountRef, nil
}

func checkReserveID(id string) error {
	if id == "" || len(id) > 64 {
		return fmt.Errorf("%w: reserve_id", ErrBadRequest)
	}
	return nil
}

// CreateReserve blocks money for one agent at the payer's bank, which checks the PIN.
func (s *Service) CreateReserve(ctx context.Context, req *openupiv1.CreateAgentReserveRequest) (*openupiv1.CreateAgentReserveResponse, error) {
	if err := check(req.GetHeader(), req.GetPayerVpa()); err != nil {
		return nil, err
	}
	if err := checkReserveID(req.GetReserveId()); err != nil {
		return nil, err
	}
	a, p := req.GetAmount(), req.GetPerPayment()
	switch {
	case a.GetCurrency() != "INR" || p.GetCurrency() != "INR" || a.GetMinorUnits() <= 0 || p.GetMinorUnits() <= 0:
		return nil, fmt.Errorf("%w: a reserve is a positive INR amount with a per-payment cap", ErrBadRequest)
	case req.GetAgentId() == "" || len(req.GetAgentId()) > 64 || len(req.GetPayees()) > 20 || len(req.GetEncryptedPinBlock()) > maxPinBlock:
		return nil, fmt.Errorf("%w: agent_id, payees or the PIN block", ErrBadRequest)
	}
	for _, p := range req.GetPayees() {
		if len(p) > maxField {
			return nil, fmt.Errorf("%w: a payee is too long", ErrBadRequest)
		}
	}
	b, ref, err := s.reserveBankFor(ctx, req.GetPayerVpa())
	if errors.Is(err, errUnknownPayer) {
		return &openupiv1.CreateAgentReserveResponse{Header: req.GetHeader(), Code: invalidVPA}, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := b.ReserveCreate(ctx, &openupiv1.ReserveCreateRequest{Header: req.GetHeader(), AccountRef: ref, ReserveId: req.GetReserveId(), AgentId: req.GetAgentId(),
		Amount: a, PerPayment: p, ExpiresAtUnix: req.GetExpiresAtUnix(), Payees: req.GetPayees(), EncryptedPinBlock: req.GetEncryptedPinBlock()})
	if err != nil {
		return nil, err
	}
	return &openupiv1.CreateAgentReserveResponse{Header: req.GetHeader(), Code: r.GetCode(), Remaining: r.GetRemaining()}, nil
}

// ReleaseReserve ends a reserve at the payer's bank.
func (s *Service) ReleaseReserve(ctx context.Context, req *openupiv1.ReleaseAgentReserveRequest) (*openupiv1.ReleaseAgentReserveResponse, error) {
	if err := check(req.GetHeader(), req.GetPayerVpa()); err != nil {
		return nil, err
	}
	if err := checkReserveID(req.GetReserveId()); err != nil {
		return nil, err
	}
	b, ref, err := s.reserveBankFor(ctx, req.GetPayerVpa())
	if errors.Is(err, errUnknownPayer) {
		return &openupiv1.ReleaseAgentReserveResponse{Header: req.GetHeader(), Code: invalidVPA}, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := b.ReserveRelease(ctx, &openupiv1.ReserveReleaseRequest{Header: req.GetHeader(), AccountRef: ref, ReserveId: req.GetReserveId()})
	if err != nil {
		return nil, err
	}
	return &openupiv1.ReleaseAgentReserveResponse{Header: req.GetHeader(), Code: r.GetCode(), Released: r.GetReleased()}, nil
}

// GetReserve reads a reserve from the payer's bank.
func (s *Service) GetReserve(ctx context.Context, req *openupiv1.GetAgentReserveRequest) (*openupiv1.GetAgentReserveResponse, error) {
	if err := check(req.GetHeader(), req.GetPayerVpa()); err != nil {
		return nil, err
	}
	if err := checkReserveID(req.GetReserveId()); err != nil {
		return nil, err
	}
	b, ref, err := s.reserveBankFor(ctx, req.GetPayerVpa())
	if errors.Is(err, errUnknownPayer) {
		return &openupiv1.GetAgentReserveResponse{Header: req.GetHeader(), Code: invalidVPA}, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := b.ReserveStatus(ctx, &openupiv1.ReserveStatusRequest{Header: req.GetHeader(), AccountRef: ref, ReserveId: req.GetReserveId()})
	if err != nil {
		return nil, err
	}
	return &openupiv1.GetAgentReserveResponse{Header: req.GetHeader(), Code: r.GetCode(), Remaining: r.GetRemaining(), Spent: r.GetSpent(),
		PerPayment: r.GetPerPayment(), ExpiresAtUnix: r.GetExpiresAtUnix(), AgentId: r.GetAgentId(), Payees: r.GetPayees(), Status: r.GetStatus()}, nil
}

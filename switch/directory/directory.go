// Package directory holds the switch's participant data for the skeleton:
// VPA mapping, bank routing and static risk limits. All three are in memory
// and sit behind the orchestrator's ports.
package directory

import (
	"context"
	"sync"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

// VPAs is an in-memory vpa-mapper.
type VPAs struct {
	mu sync.RWMutex
	m  map[string]orchestrator.Account
}

func NewVPAs() *VPAs { return &VPAs{m: map[string]orchestrator.Account{}} }

func (v *VPAs) Register(vpa string, a orchestrator.Account) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.m[vpa] = a
}

func (v *VPAs) Resolve(_ context.Context, vpa string) (orchestrator.Account, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	a, ok := v.m[vpa]
	if !ok {
		return orchestrator.Account{}, orchestrator.ErrNotFound
	}
	return a, nil
}

// Banks is an in-memory routing-service.
type Banks struct {
	mu sync.RWMutex
	m  map[string]orchestrator.Bank
}

func NewBanks() *Banks { return &Banks{m: map[string]orchestrator.Bank{}} }

func (b *Banks) Register(bankID string, bank orchestrator.Bank) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.m[bankID] = bank
}

func (b *Banks) Bank(_ context.Context, bankID string) (orchestrator.Bank, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	bank, ok := b.m[bankID]
	if !ok {
		return nil, orchestrator.ErrNotFound
	}
	return bank, nil
}

// Limits is a static risk-limits: a per-transaction cap and a self-pay block.
type Limits struct {
	// MaxPerTxn is the cap in minor units. Zero means no cap.
	MaxPerTxn int64
}

func (l Limits) Check(_ context.Context, in orchestrator.RiskInput) openupiv1.ResponseCode {
	amt := in.Amount.GetMinorUnits()
	if amt <= 0 || in.PayerVPA == in.PayeeVPA {
		return openupiv1.ResponseCode_RESPONSE_CODE_RISK_DECLINED
	}
	if l.MaxPerTxn > 0 && amt > l.MaxPerTxn {
		return openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED
	}
	return openupiv1.ResponseCode_RESPONSE_CODE_OK
}

package ledger

import (
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

// Mandate is a payer's standing authorisation, held by the payer's bank
// (ADR-016). The bank enforces it on every debit made under it.
type Mandate struct {
	ID          string
	Account     string
	PayeeVPA    string
	Max         int64 // most one debit may be, in minor units
	ValidFrom   time.Time
	ValidUntil  time.Time
	MinInterval time.Duration // minimum time between debits; zero means none
	Revoked     bool

	uses []mandateUse
}

type mandateUse struct {
	holdRef string
	at      time.Time
}

func (m *Mandate) sameTerms(o Mandate) bool {
	return m.Account == o.Account && m.PayeeVPA == o.PayeeVPA && m.Max == o.Max &&
		m.ValidFrom.Equal(o.ValidFrom) && m.ValidUntil.Equal(o.ValidUntil) && m.MinInterval == o.MinInterval
}

// RegisterMandate stores a mandate. Registering the same terms again is
// harmless; the same id with different terms, or a revoked mandate, is refused.
// The caller has already checked the payer's PIN.
func (l *Ledger) RegisterMandate(m Mandate) openupiv1.ResponseCode {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.accts[m.Account]
	if !ok {
		return openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
	}
	if a.blocked {
		return openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED
	}
	if m.ID == "" || m.PayeeVPA == "" || m.Max <= 0 || !m.ValidUntil.After(m.ValidFrom) || m.MinInterval < 0 {
		return openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
	}
	if old, ok := l.mandates[m.ID]; ok {
		if old.Revoked || !old.sameTerms(m) {
			return openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
		}
		return openupiv1.ResponseCode_RESPONSE_CODE_OK
	}
	m.Revoked, m.uses = false, nil
	l.mandates[m.ID] = &m
	return openupiv1.ResponseCode_RESPONSE_CODE_OK
}

// CancelMandate revokes a mandate. Repeating it is harmless.
func (l *Ledger) CancelMandate(account, id string) openupiv1.ResponseCode {
	l.mu.Lock()
	defer l.mu.Unlock()
	m, ok := l.mandates[id]
	if !ok || m.Account != account {
		return openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
	}
	m.Revoked = true
	return openupiv1.ResponseCode_RESPONSE_CODE_OK
}

// HoldUnderMandate places a hold with no PIN, but only if the mandate allows
// this debit: it belongs to the account, is not revoked, is inside its window,
// names this payee, is not exceeded by the amount, and no live hold under it is
// more recent than its minimum interval. A hold that was released (a payment
// that failed) does not count, so a failed attempt can be retried at once.
// Like Hold, it is idempotent per transaction.
func (l *Ledger) HoldUnderMandate(txn, mandateID, account, payeeVPA string, amount int64) (string, openupiv1.ResponseCode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rec := l.txns[txn]; rec != nil && rec.holdRef != "" {
		return rec.holdRef, openupiv1.ResponseCode_RESPONSE_CODE_OK
	}
	m, ok := l.mandates[mandateID]
	if !ok || m.Account != account || m.Revoked || m.PayeeVPA != payeeVPA {
		return "", openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
	}
	now := l.now()
	if now.Before(m.ValidFrom) || !now.Before(m.ValidUntil) {
		return "", openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
	}
	if amount > m.Max {
		return "", openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_LIMIT_EXCEEDED
	}
	for _, u := range m.uses {
		if h := l.holds[u.holdRef]; h != nil && !h.released && now.Sub(u.at) < m.MinInterval {
			return "", openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_TOO_SOON
		}
	}
	ref, code := l.holdLocked(txn, account, amount)
	if code == openupiv1.ResponseCode_RESPONSE_CODE_OK {
		m.uses = append(m.uses, mandateUse{holdRef: ref, at: now})
	}
	return ref, code
}

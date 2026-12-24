package ledger

import (
	"slices"
	"strings"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

// Agent reserves (ADR-087): money a payer blocks, with the PIN, for one AI agent to spend, in
// the manner of UPI Reserve Pay. Like Lite, the reserve is an account at this bank next to the
// payer's own, so every payment's hold, capture and release rules apply unchanged and the
// switch never holds a balance. The bank alone decides each debit: the agent, the payee, the
// per-payment cap, the expiry and what is left. Amounts are minor units (paise).
const (
	ReserveMax       = 1000000 // ₹10,000 blocked for one agent at most
	ReserveMaxActive = 5       // reserves open on one account at a time
)

// Reserve statuses, as ReserveStatus reports them.
const (
	ReserveActive   = "ACTIVE"
	ReserveExpired  = "EXPIRED"
	ReserveReleased = "RELEASED"
)

// Reserve is one agent's reserve on an account.
type Reserve struct {
	ID         string
	Ref        string // the payer's account
	AgentID    string
	PerPayment int64
	Expires    time.Time
	Payees     []string // empty: any payee
	Released   bool
}

// reserveRef names the account that holds a reserve's money.
func reserveRef(ref, id string) string { return ref + "#reserve:" + id }

func (l *Ledger) reserveKey(ref, id string) string { return ref + "\x00" + id }

// ReserveCreate blocks amount of account ref for agent, after the caller has checked the PIN.
// Idempotent on txn: a repeat returns the first answer and moves nothing.
func (l *Ledger) ReserveCreate(txn, ref, id, agent string, amount, perPayment int64, expires time.Time, payees []string) (remaining int64, code openupiv1.ResponseCode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if op, ok := l.liteOps[txn]; ok {
		return op.amount, op.code
	}
	defer func() { l.liteOps[txn] = liteOp{code: code, amount: remaining} }() // a refusal is remembered too
	a, ok := l.accts[ref]
	switch {
	case !ok:
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
	case a.blocked:
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED
	case id == "" || agent == "" || amount <= 0 || perPayment <= 0 || perPayment > amount || !expires.After(l.now()):
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_INTERNAL
	case amount > ReserveMax:
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED
	case l.reserves[l.reserveKey(ref, id)] != nil:
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_DUPLICATE
	case l.activeReservesLocked(ref) >= ReserveMaxActive:
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED
	case a.balance-a.held < amount:
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS
	}
	clean := make([]string, 0, len(payees))
	for _, p := range payees {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" && !slices.Contains(clean, p) {
			clean = append(clean, p)
		}
	}
	l.reserves[l.reserveKey(ref, id)] = &Reserve{ID: id, Ref: ref, AgentID: agent, PerPayment: perPayment, Expires: expires, Payees: clean}
	l.accts[reserveRef(ref, id)] = &account{name: a.name, balance: amount}
	a.balance -= amount
	l.post(txn, ref, -amount, "reserve-create")
	l.post(txn, reserveRef(ref, id), amount, "reserve-create")
	return amount, openupiv1.ResponseCode_RESPONSE_CODE_OK
}

func (l *Ledger) activeReservesLocked(ref string) int {
	n := 0
	for _, r := range l.reserves {
		if r.Ref == ref && !r.Released && r.Expires.After(l.now()) {
			n++
		}
	}
	return n
}

// ReserveRelease ends a reserve and moves what is free in it back to the account. A payment in
// flight keeps its hold: if it is reversed, the money returns to the reserve and a second release
// moves it. Idempotent on txn.
func (l *Ledger) ReserveRelease(txn, ref, id string) (moved int64, code openupiv1.ResponseCode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if op, ok := l.liteOps[txn]; ok {
		return op.amount, op.code
	}
	defer func() { l.liteOps[txn] = liteOp{code: code, amount: moved} }()
	r := l.reserves[l.reserveKey(ref, id)]
	a := l.accts[ref]
	if r == nil || a == nil {
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
	}
	r.Released = true
	if res := l.accts[reserveRef(ref, id)]; res != nil {
		if moved = res.balance - res.held; moved > 0 {
			res.balance -= moved
			a.balance += moved
			l.post(txn, reserveRef(ref, id), -moved, "reserve-release")
			l.post(txn, ref, moved, "reserve-release")
		}
	}
	return moved, openupiv1.ResponseCode_RESPONSE_CODE_OK
}

// ReserveState is what ReserveStatus reports.
type ReserveState struct {
	Reserve
	Remaining, Spent int64
	Status           string
}

// ReserveStatus reads a reserve.
func (l *Ledger) ReserveStatus(ref, id string) (ReserveState, openupiv1.ResponseCode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.reserves[l.reserveKey(ref, id)]
	if r == nil {
		return ReserveState{}, openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
	}
	st := ReserveState{Reserve: *r, Status: ReserveActive}
	st.Payees = slices.Clone(r.Payees)
	if res := l.accts[reserveRef(ref, id)]; res != nil {
		st.Remaining = res.balance - res.held
	}
	for _, h := range l.holds {
		if h.account == reserveRef(ref, id) && !h.released {
			st.Spent += h.amount
		}
	}
	switch {
	case r.Released:
		st.Status = ReserveReleased
	case !r.Expires.After(l.now()):
		st.Status = ReserveExpired
	}
	return st, openupiv1.ResponseCode_RESPONSE_CODE_OK
}

// HoldReserve places a payment's hold on a reserve, with no PIN, after the bank's own checks.
// Idempotent per transaction, like Hold.
func (l *Ledger) HoldReserve(txn, ref, id, agent, payee string, amount int64) (string, openupiv1.ResponseCode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rec := l.txns[txn]; rec != nil && rec.holdRef != "" {
		return rec.holdRef, openupiv1.ResponseCode_RESPONSE_CODE_OK
	}
	r := l.reserves[l.reserveKey(ref, id)]
	a := l.accts[ref]
	switch {
	case r == nil || a == nil:
		return "", openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
	case a.blocked: // a locked account cannot spend through its reserves either
		return "", openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED
	case agent == "" || agent != r.AgentID, r.Released, !r.Expires.After(l.now()):
		return "", openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
	case len(r.Payees) > 0 && !slices.Contains(r.Payees, strings.ToLower(strings.TrimSpace(payee))):
		return "", openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
	case amount > r.PerPayment:
		return "", openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED
	}
	return l.holdLocked(txn, reserveRef(ref, id), amount)
}

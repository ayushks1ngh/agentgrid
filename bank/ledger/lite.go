package ledger

import (
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

// Lite (ADR-059): a small balance a payer moves out of their account, with the PIN, so that
// small payments from it need no PIN. It is an account at this bank, next to the payer's own,
// so the hold, capture and release rules of every payment apply to it unchanged, and the
// switch never holds a balance. The limits are the owner's choice, in minor units (paise).
const (
	LiteMaxBalance = 200000 // ₹2,000 in the Lite balance at most
	LiteMaxPayment = 50000  // ₹500 per Lite payment at most
	LiteMaxPerDay  = 400000 // ₹4,000 of Lite payments in one bank day at most
)

// liteSuffix names the Lite account of an account.
const liteSuffix = "#lite"

// LiteRef is the Lite account of account ref.
func LiteRef(ref string) string { return ref + liteSuffix }

// bankZone is the bank's day for the daily limit.
var bankZone = time.FixedZone("IST", 5*3600+1800)

type liteOp struct {
	code   openupiv1.ResponseCode
	amount int64 // the balance after a top-up, or what a withdrawal moved
}

// LiteTopUp moves amount from account ref into its Lite balance, opening the Lite account
// the first time. The caller has checked the PIN. It is idempotent on txn: a repeat returns
// the first answer and moves nothing.
func (l *Ledger) LiteTopUp(txn, ref string, amount int64) (balance int64, code openupiv1.ResponseCode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if op, ok := l.liteOps[txn]; ok {
		return op.amount, op.code
	}
	a, ok := l.accts[ref]
	switch {
	case !ok:
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
	case a.blocked:
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED
	case amount <= 0:
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_INTERNAL
	}
	lite := l.accts[LiteRef(ref)]
	if lite == nil {
		lite = &account{name: a.name}
		l.accts[LiteRef(ref)] = lite
	}
	switch {
	case lite.balance+amount > LiteMaxBalance:
		code = openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED
	case a.balance-a.held < amount:
		code = openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS
	default:
		a.balance -= amount
		lite.balance += amount
		l.post(txn, ref, -amount, "lite-topup")
		l.post(txn, LiteRef(ref), amount, "lite-topup")
		code = openupiv1.ResponseCode_RESPONSE_CODE_OK
	}
	// A refusal is remembered too, so a retry cannot succeed after the balance changes.
	l.liteOps[txn] = liteOp{code: code, amount: lite.balance}
	return lite.balance, code
}

// LiteWithdraw moves everything in ref's Lite balance that is not on hold back to the account.
// Idempotent on txn.
func (l *Ledger) LiteWithdraw(txn, ref string) (moved int64, code openupiv1.ResponseCode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if op, ok := l.liteOps[txn]; ok {
		return op.amount, op.code
	}
	a, ok := l.accts[ref]
	if !ok {
		return 0, openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
	}
	if lite := l.accts[LiteRef(ref)]; lite != nil {
		moved = lite.balance - lite.held // a payment in flight keeps its hold
		if moved > 0 {
			lite.balance -= moved
			a.balance += moved
			l.post(txn, LiteRef(ref), -moved, "lite-withdraw")
			l.post(txn, ref, moved, "lite-withdraw")
		}
	}
	l.liteOps[txn] = liteOp{code: openupiv1.ResponseCode_RESPONSE_CODE_OK, amount: moved}
	return moved, openupiv1.ResponseCode_RESPONSE_CODE_OK
}

// LiteBalance is ref's Lite balance (what is free to spend) and today's Lite spending.
func (l *Ledger) LiteBalance(ref string) (balance, spentToday int64, code openupiv1.ResponseCode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.accts[ref]; !ok {
		return 0, 0, openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
	}
	if lite := l.accts[LiteRef(ref)]; lite != nil {
		balance = lite.balance - lite.held
	}
	return balance, l.liteSpentTodayLocked(ref), openupiv1.ResponseCode_RESPONSE_CODE_OK
}

// HoldLite places a payment's hold on ref's Lite balance, with no PIN. The bank, not the
// switch, checks the Lite limits. Idempotent per transaction, like Hold.
func (l *Ledger) HoldLite(txn, ref string, amount int64) (string, openupiv1.ResponseCode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rec := l.txns[txn]; rec != nil && rec.holdRef != "" {
		return rec.holdRef, openupiv1.ResponseCode_RESPONSE_CODE_OK
	}
	a, ok := l.accts[ref]
	switch {
	case !ok:
		return "", openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
	case a.blocked: // a locked account cannot spend through its Lite balance either
		return "", openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED
	case amount > LiteMaxPayment, l.liteSpentTodayLocked(ref)+amount > LiteMaxPerDay:
		return "", openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED
	case l.accts[LiteRef(ref)] == nil:
		return "", openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS
	}
	return l.holdLocked(txn, LiteRef(ref), amount)
}

// liteSpentTodayLocked adds up today's Lite holds that were not released.
func (l *Ledger) liteSpentTodayLocked(ref string) int64 {
	y, m, d := l.now().In(bankZone).Date()
	var sum int64
	for _, h := range l.holds {
		if h.account != LiteRef(ref) || h.released {
			continue
		}
		if hy, hm, hd := h.at.In(bankZone).Date(); hy == y && hm == m && hd == d {
			sum += h.amount
		}
	}
	return sum
}

// Package ledger is the sample bank's core banking: accounts, holds and a
// double-entry journal. Every posting has a matching entry against the bank's
// suspense account, so the journal always sums to zero.
package ledger

import (
	"errors"
	"sort"
	"strconv"
	"sync"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

// Suspense is the counter-account for every customer posting.
const Suspense = "SUSPENSE"

// MaxPINAttempts locks an account after this many wrong PINs in a row.
const MaxPINAttempts = 3

var (
	ErrNoAccount = errors.New("ledger: no such account")
	ErrNoHold    = errors.New("ledger: no such hold")
)

// Entry is one journal line. Delta is in minor units.
type Entry struct {
	Txn     string
	Account string
	Delta   int64
	Kind    string
}

type account struct {
	name    string
	balance int64
	held    int64
	blocked bool
	badPINs int
}

type hold struct {
	txn      string
	account  string
	amount   int64
	captured bool
	released bool
	at       time.Time // when it was placed; Lite's daily limit counts by it
}

type txnRecord struct {
	firstSeen time.Time
	holdRef   string
	credit    struct {
		account string
		amount  int64
	}
	credited bool
	fenced   bool
}

// Ledger is safe for concurrent use.
type Ledger struct {
	mu      sync.Mutex
	now     func() time.Time
	prefix  string
	seq     int
	accts   map[string]*account
	holds   map[string]*hold
	txns    map[string]*txnRecord
	entries []Entry

	mandates map[string]*Mandate
	liteOps  map[string]liteOp   // Lite top-ups and withdrawals, and reserve changes, done, by transaction id
	reserves map[string]*Reserve // agent reserves (ADR-087), by account and reserve id
}

// New creates an empty ledger. prefix makes hold references unique per bank.
func New(prefix string) *Ledger {
	return &Ledger{now: time.Now, prefix: prefix, accts: map[string]*account{}, holds: map[string]*hold{}, txns: map[string]*txnRecord{}, mandates: map[string]*Mandate{}, liteOps: map[string]liteOp{}, reserves: map[string]*Reserve{}}
}

// SetClock replaces the time source, for tests.
func (l *Ledger) SetClock(now func() time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.now = now
}

// Clock returns the time source.
func (l *Ledger) Clock() func() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.now
}

// Open creates an account with an opening balance in minor units.
func (l *Ledger) Open(ref, name string, balance int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accts[ref] = &account{name: name, balance: balance}
}

// Name returns the account holder's display name.
func (l *Ledger) Name(ref string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.accts[ref]
	if !ok {
		return "", false
	}
	return a.name, true
}

// Balance returns balance and amount on hold.
func (l *Ledger) Balance(ref string) (balance, held int64, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.accts[ref]
	if !ok {
		return 0, 0, ErrNoAccount
	}
	return a.balance, a.held, nil
}

// Entries returns a copy of the journal.
func (l *Ledger) Entries() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Entry(nil), l.entries...)
}

// RecordBadPIN counts a wrong PIN and reports whether the account is now locked.
func (l *Ledger) RecordBadPIN(ref string) (locked bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.accts[ref]
	if !ok {
		return false
	}
	a.badPINs++
	if a.badPINs >= MaxPINAttempts {
		a.blocked = true
	}
	return a.blocked
}

// ClearBadPINs resets the counter after a correct PIN.
func (l *Ledger) ClearBadPINs(ref string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a, ok := l.accts[ref]; ok && !a.blocked {
		a.badPINs = 0
	}
}

// Hold reserves amount on an account for a transaction. It is idempotent per
// transaction: a second call returns the first hold.
func (l *Ledger) Hold(txn, ref string, amount int64) (string, openupiv1.ResponseCode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.holdLocked(txn, ref, amount)
}

func (l *Ledger) holdLocked(txn, ref string, amount int64) (string, openupiv1.ResponseCode) {
	if rec := l.txns[txn]; rec != nil && rec.holdRef != "" {
		return rec.holdRef, openupiv1.ResponseCode_RESPONSE_CODE_OK
	}
	if rec := l.txns[txn]; rec != nil && rec.fenced {
		return "", openupiv1.ResponseCode_RESPONSE_CODE_TXN_CANCELLED
	}
	a, ok := l.accts[ref]
	if !ok {
		return "", openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
	}
	if a.blocked {
		return "", openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED
	}
	if amount <= 0 || a.balance-a.held < amount {
		return "", openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS
	}
	l.seq++
	hr := l.prefix + "-H" + strconv.Itoa(l.seq)
	a.held += amount
	l.holds[hr] = &hold{txn: txn, account: ref, amount: amount, at: l.now()}
	l.rec(txn).holdRef = hr
	return hr, openupiv1.ResponseCode_RESPONSE_CODE_OK
}

// Capture turns a hold into a debit. Repeating it is harmless.
func (l *Ledger) Capture(holdRef string) openupiv1.ResponseCode {
	l.mu.Lock()
	defer l.mu.Unlock()
	h, ok := l.holds[holdRef]
	if !ok || h.released {
		return openupiv1.ResponseCode_RESPONSE_CODE_INTERNAL
	}
	if h.captured {
		return openupiv1.ResponseCode_RESPONSE_CODE_OK
	}
	a := l.accts[h.account]
	a.held -= h.amount
	a.balance -= h.amount
	h.captured = true
	l.post(h.txn, h.account, -h.amount, "capture")
	return openupiv1.ResponseCode_RESPONSE_CODE_OK
}

// Release frees a hold, or refunds a captured debit. Repeating it is harmless.
func (l *Ledger) Release(holdRef string) openupiv1.ResponseCode {
	l.mu.Lock()
	defer l.mu.Unlock()
	h, ok := l.holds[holdRef]
	if !ok {
		return openupiv1.ResponseCode_RESPONSE_CODE_INTERNAL
	}
	if h.released {
		return openupiv1.ResponseCode_RESPONSE_CODE_OK
	}
	a := l.accts[h.account]
	if h.captured {
		a.balance += h.amount
		l.post(h.txn, h.account, h.amount, "refund")
	} else {
		a.held -= h.amount
	}
	h.released = true
	return openupiv1.ResponseCode_RESPONSE_CODE_OK
}

// Credit posts funds to an account. It is idempotent per transaction.
func (l *Ledger) Credit(txn, ref string, amount int64) (string, openupiv1.ResponseCode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec := l.rec(txn)
	if rec.credited {
		return l.prefix + "-C-" + txn, openupiv1.ResponseCode_RESPONSE_CODE_OK
	}
	if rec.fenced {
		return "", openupiv1.ResponseCode_RESPONSE_CODE_TXN_CANCELLED
	}
	a, ok := l.accts[ref]
	if !ok {
		return "", openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA
	}
	if a.blocked {
		return "", openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED
	}
	if amount <= 0 {
		return "", openupiv1.ResponseCode_RESPONSE_CODE_INTERNAL
	}
	a.balance += amount
	rec.credited = true
	rec.credit.account, rec.credit.amount = ref, amount
	l.post(txn, ref, amount, "credit")
	return l.prefix + "-C-" + txn, openupiv1.ResponseCode_RESPONSE_CODE_OK
}

// Status is what the bank did for a transaction, for CheckTxn.
type Status struct {
	HoldPlaced, CreditPosted, Captured, Reversed bool
	HoldRef                                      string
}

func (l *Ledger) Status(txn string) Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.statusLocked(txn)
}

// Fence reports the status and, in the same atomic step, refuses any hold or
// credit for the transaction that has not happened yet. A request that was
// delayed in the network and arrives later gets TXN_CANCELLED, so the caller
// can act on the returned status knowing it will not change underneath it.
func (l *Ledger) Fence(txn string) Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rec(txn).fenced = true
	return l.statusLocked(txn)
}

func (l *Ledger) statusLocked(txn string) Status {
	rec := l.txns[txn]
	if rec == nil {
		return Status{}
	}
	s := Status{CreditPosted: rec.credited}
	if h := l.holds[rec.holdRef]; h != nil {
		s.HoldPlaced, s.Captured, s.Reversed, s.HoldRef = true, h.captured, h.released, rec.holdRef
	}
	return s
}

func (l *Ledger) rec(txn string) *txnRecord {
	r := l.txns[txn]
	if r == nil {
		r = &txnRecord{firstSeen: l.now().UTC()}
		l.txns[txn] = r
	}
	return r
}

// post writes a customer entry and its counter-entry. Caller holds the lock.
func (l *Ledger) post(txn, ref string, delta int64, kind string) {
	l.entries = append(l.entries,
		Entry{Txn: txn, Account: ref, Delta: delta, Kind: kind},
		Entry{Txn: txn, Account: Suspense, Delta: -delta, Kind: kind})
}

// ReportEntry is the bank's record of one transaction.
type ReportEntry struct {
	TxnID                                        string
	HoldPlaced, CreditPosted, Captured, Reversed bool
	HoldMinor, CreditMinor                       int64
	FirstSeen                                    time.Time
}

// Report lists transactions first seen in [from, to), ordered by id.
func (l *Ledger) Report(from, to time.Time) []ReportEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []ReportEntry
	for txn, rec := range l.txns {
		if rec.firstSeen.Before(from) || !rec.firstSeen.Before(to) {
			continue
		}
		st := l.statusLocked(txn)
		e := ReportEntry{TxnID: txn, HoldPlaced: st.HoldPlaced, CreditPosted: st.CreditPosted, Captured: st.Captured, Reversed: st.Reversed,
			CreditMinor: rec.credit.amount, FirstSeen: rec.firstSeen}
		if h := l.holds[rec.holdRef]; h != nil {
			e.HoldMinor = h.amount
		}
		if st.HoldPlaced || st.CreditPosted { // a fence alone is not a transaction
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TxnID < out[j].TxnID })
	return out
}

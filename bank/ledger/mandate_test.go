package ledger

import (
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

const (
	invalid = openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
	capped  = openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_LIMIT_EXCEEDED
	soon    = openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_TOO_SOON
)

var m0 = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

// mandateLedger has Alice (a) with 1000, a clock the test moves, and a mandate
// for Gym: at most 300 a debit, at least a day apart, valid for 30 days.
func mandateLedger(t *testing.T) (*Ledger, *time.Time) {
	t.Helper()
	l := newLedger()
	now := m0
	l.SetClock(func() time.Time { return now })
	if c := l.RegisterMandate(Mandate{ID: "m1", Account: "a", PayeeVPA: "gym@pay", Max: 300,
		ValidFrom: m0, ValidUntil: m0.Add(30 * 24 * time.Hour), MinInterval: 24 * time.Hour}); c != okc {
		t.Fatalf("register: %v", c)
	}
	return l, &now
}

func TestADebitInsideTheMandateIsHeldWithNoPIN(t *testing.T) {
	l, _ := mandateLedger(t)
	ref, code := l.HoldUnderMandate("t1", "m1", "a", "gym@pay", 300)
	if code != okc || ref == "" {
		t.Fatalf("%v %q", code, ref)
	}
	if b, h := bal(t, l, "a"); b != 1000 || h != 300 {
		t.Fatalf("balance %d held %d", b, h)
	}
	// Retrying the same transaction returns the same hold, not a second one.
	if again, code := l.HoldUnderMandate("t1", "m1", "a", "gym@pay", 300); code != okc || again != ref {
		t.Fatalf("retry: %v %q", code, again)
	}
	if _, h := bal(t, l, "a"); h != 300 {
		t.Fatalf("held %d after retry", h)
	}
}

func TestTheBankRefusesWhatTheMandateDoesNotAllow(t *testing.T) {
	l, now := mandateLedger(t)
	for name, c := range map[string]struct {
		txn, mandate, account, payee string
		amount                       int64
		want                         openupiv1.ResponseCode
	}{
		"over the cap":     {"t1", "m1", "a", "gym@pay", 301, capped},
		"wrong payee":      {"t2", "m1", "a", "shop@pay", 100, invalid},
		"wrong account":    {"t3", "m1", "b", "gym@pay", 100, invalid},
		"unknown mandate":  {"t4", "nope", "a", "gym@pay", 100, invalid},
		"empty mandate id": {"t5", "", "a", "gym@pay", 100, invalid},
	} {
		if ref, code := l.HoldUnderMandate(c.txn, c.mandate, c.account, c.payee, c.amount); code != c.want || ref != "" {
			t.Errorf("%s: %v %q, want %v", name, code, ref, c.want)
		}
	}
	if _, h := bal(t, l, "a"); h != 0 {
		t.Fatalf("a refused debit left %d on hold", h)
	}
	*now = m0.Add(-time.Second)
	if _, code := l.HoldUnderMandate("t6", "m1", "a", "gym@pay", 100); code != invalid {
		t.Errorf("before the window: %v", code)
	}
	*now = m0.Add(30 * 24 * time.Hour)
	if _, code := l.HoldUnderMandate("t7", "m1", "a", "gym@pay", 100); code != invalid {
		t.Errorf("at the end of the window: %v", code)
	}
}

func TestMinimumIntervalCountsLiveHoldsOnly(t *testing.T) {
	l, now := mandateLedger(t)
	ref, _ := l.HoldUnderMandate("t1", "m1", "a", "gym@pay", 100)
	*now = m0.Add(time.Hour)
	if _, code := l.HoldUnderMandate("t2", "m1", "a", "gym@pay", 100); code != soon {
		t.Fatalf("an hour later: %v", code)
	}
	// The first payment failed and its hold was released: the slot is free.
	l.Release(ref)
	if _, code := l.HoldUnderMandate("t3", "m1", "a", "gym@pay", 100); code != okc {
		t.Fatalf("after a released hold: %v", code)
	}
	// A captured debit still counts.
	*now = m0.Add(2 * time.Hour)
	if _, code := l.HoldUnderMandate("t4", "m1", "a", "gym@pay", 100); code != soon {
		t.Fatalf("while t3 is live: %v", code)
	}
	*now = m0.Add(25 * time.Hour)
	if _, code := l.HoldUnderMandate("t5", "m1", "a", "gym@pay", 100); code != okc {
		t.Fatalf("a day later: %v", code)
	}
}

func TestRevokedMandateCannotBeUsedAndCannotBeRegisteredAgain(t *testing.T) {
	l, _ := mandateLedger(t)
	if c := l.CancelMandate("a", "m1"); c != okc {
		t.Fatalf("cancel: %v", c)
	}
	if c := l.CancelMandate("a", "m1"); c != okc {
		t.Fatalf("cancel twice: %v", c)
	}
	if _, code := l.HoldUnderMandate("t1", "m1", "a", "gym@pay", 100); code != invalid {
		t.Fatalf("after revoke: %v", code)
	}
	if c := l.RegisterMandate(Mandate{ID: "m1", Account: "a", PayeeVPA: "gym@pay", Max: 300,
		ValidFrom: m0, ValidUntil: m0.Add(30 * 24 * time.Hour), MinInterval: 24 * time.Hour}); c != invalid {
		t.Fatalf("re-registering a revoked mandate: %v", c)
	}
	if c := l.CancelMandate("b", "m1"); c != invalid {
		t.Fatalf("someone else cancelling: %v", c)
	}
}

func TestRegisteringIsIdempotentAndRefusesChangedTerms(t *testing.T) {
	l, _ := mandateLedger(t)
	same := Mandate{ID: "m1", Account: "a", PayeeVPA: "gym@pay", Max: 300, ValidFrom: m0, ValidUntil: m0.Add(30 * 24 * time.Hour), MinInterval: 24 * time.Hour}
	if c := l.RegisterMandate(same); c != okc {
		t.Fatalf("same terms: %v", c)
	}
	bigger := same
	bigger.Max = 3000
	if c := l.RegisterMandate(bigger); c != invalid {
		t.Fatalf("a changed cap under an existing id: %v", c)
	}
	// And the cap in force is still the original.
	if _, code := l.HoldUnderMandate("t1", "m1", "a", "gym@pay", 301); code != capped {
		t.Fatalf("cap changed: %v", code)
	}
	for name, m := range map[string]Mandate{
		"no id":      {Account: "a", PayeeVPA: "x", Max: 1, ValidFrom: m0, ValidUntil: m0.Add(time.Hour)},
		"zero cap":   {ID: "z", Account: "a", PayeeVPA: "x", ValidFrom: m0, ValidUntil: m0.Add(time.Hour)},
		"backwards":  {ID: "z", Account: "a", PayeeVPA: "x", Max: 1, ValidFrom: m0, ValidUntil: m0},
		"no payee":   {ID: "z", Account: "a", Max: 1, ValidFrom: m0, ValidUntil: m0.Add(time.Hour)},
		"neg gap":    {ID: "z", Account: "a", PayeeVPA: "x", Max: 1, ValidFrom: m0, ValidUntil: m0.Add(time.Hour), MinInterval: -1},
		"no account": {ID: "z", Account: "ghost", PayeeVPA: "x", Max: 1, ValidFrom: m0, ValidUntil: m0.Add(time.Hour)},
	} {
		if c := l.RegisterMandate(m); c == okc {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestAMandateDebitStillNeedsFundsAndAnOpenAccount(t *testing.T) {
	l, _ := mandateLedger(t)
	l.RegisterMandate(Mandate{ID: "big", Account: "a", PayeeVPA: "gym@pay", Max: 5000, ValidFrom: m0, ValidUntil: m0.Add(time.Hour)})
	if _, code := l.HoldUnderMandate("t1", "big", "a", "gym@pay", 2000); code != noMon {
		t.Fatalf("no funds: %v", code)
	}
	l.Fence("t2")
	if _, code := l.HoldUnderMandate("t2", "m1", "a", "gym@pay", 100); code != gone {
		t.Fatalf("a fenced transaction: %v", code)
	}
}

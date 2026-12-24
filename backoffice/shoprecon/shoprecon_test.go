package shoprecon

import (
	"context"
	"errors"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/gatewayops"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
)

var t0 = time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)

type fakeOrders struct{ res []gatewayops.PSPOrders }

func (f *fakeOrders) Orders(context.Context, time.Time) []gatewayops.PSPOrders { return f.res }

type fakeSwitch map[string]reconciliation.View

func (f fakeSwitch) Get(id string) (reconciliation.View, bool) { v, ok := f[id]; return v, ok }

type brokenSettle struct{}

func (brokenSettle) Lookup(context.Context, string) (settlement.Entry, bool, error) {
	return settlement.Entry{}, false, errors.New("settlement store down")
}

type world struct {
	r      *Reconciler
	orders *fakeOrders
	sw     fakeSwitch
	settle *settlement.Memory
	store  *reconciliation.MemoryStore
	now    time.Time
}

func newWorld() *world {
	w := &world{orders: &fakeOrders{}, sw: fakeSwitch{}, settle: settlement.NewMemory(), store: reconciliation.NewMemoryStore(), now: t0.Add(24 * time.Hour)}
	w.r = &Reconciler{Orders: w.orders, Switch: w.sw, Settle: w.settle, Store: w.store, Now: func() time.Time { return w.now }}
	return w
}

func order(ref, txn, state string, amount int64, status string, created time.Time) gatewayops.Order {
	return gatewayops.Order{ID: "order_" + ref, MerchantID: "shop-1", Merchant: "Corner Shop", OrderRef: ref, AmountPaise: amount, Status: status, CreatedAt: created,
		Payments: []gatewayops.Payment{{TxnID: txn, State: state}}}
}

func (w *world) put(orders ...gatewayops.Order) {
	w.orders.res = []gatewayops.PSPOrders{{PSP: "psp-alpha", Orders: orders}}
}

func (w *world) view(txn string, state openupiv1.TxnState, amount int64, at time.Time) {
	w.sw[txn] = reconciliation.View{TxnID: txn, State: state, Amount: amount, UpdatedAt: at}
}

func (w *world) open(t *testing.T) map[reconciliation.Kind]reconciliation.Exception {
	t.Helper()
	list, _ := w.store.List(context.Background(), reconciliation.StatusOpen)
	out := map[reconciliation.Kind]reconciliation.Exception{}
	for _, e := range list {
		out[e.Kind] = e
	}
	return out
}

func (w *world) run(t *testing.T) Summary {
	t.Helper()
	s, err := w.r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const success = openupiv1.TxnState_TXN_STATE_SUCCESS

func TestAnOrderThatAgreesEverywhereRaisesNothing(t *testing.T) {
	w := newWorld()
	w.put(order("A1", "tx1", "SUCCESS", 49900, "PAID", t0))
	w.view("tx1", success, 49900, t0)
	w.settle.Record(context.Background(), settlement.Entry{TxnID: "tx1", CycleID: "c1", Amount: 49900})
	if s := w.run(t); s.Orders != 1 || s.Raised != 0 || len(w.open(t)) != 0 {
		t.Fatalf("%+v %v", s, w.open(t))
	}
}

func TestEachKindOfDisagreementIsRaisedOnceWithWhatIsWrong(t *testing.T) {
	cases := map[string]struct {
		kind  reconciliation.Kind
		setup func(w *world) gatewayops.Order
		want  string
	}{
		"the switch has no record": {KindPaidUnknownToSwitch, func(w *world) gatewayops.Order { return order("A1", "tx1", "SUCCESS", 100, "PAID", t0) }, "no record"},
		"the switch says deemed": {KindPaidSwitchDisagrees, func(w *world) gatewayops.Order {
			w.view("tx1", openupiv1.TxnState_TXN_STATE_DEEMED, 100, t0)
			return order("A1", "tx1", "SUCCESS", 100, "PAID", t0)
		}, "DEEMED"},
		"the switch says reversed": {KindPaidSwitchDisagrees, func(w *world) gatewayops.Order {
			w.view("tx1", openupiv1.TxnState_TXN_STATE_REVERSED, 100, t0)
			return order("A1", "tx1", "SUCCESS", 100, "PAID", t0)
		}, "REVERSED"},
		"the amounts differ": {KindAmountMismatch, func(w *world) gatewayops.Order {
			w.view("tx1", success, 90, t0)
			return order("A1", "tx1", "SUCCESS", 100, "PAID", t0)
		}, "1.00 and the switch moved 0.90"},
		"the customer was charged and the order is unpaid": {KindMoneyMovedOrderUnpaid, func(w *world) gatewayops.Order {
			w.view("tx1", success, 100, t0)
			return order("A1", "tx1", "ABANDONED", 100, "FAILED", t0)
		}, "succeeded and the PSP has it as ABANDONED"},
		"settlement is missing": {KindNotSettled, func(w *world) gatewayops.Order {
			w.view("tx1", success, 100, t0)
			return order("A1", "tx1", "SUCCESS", 100, "PAID", t0)
		}, "in no settlement cycle"},
		"settlement disagrees": {KindSettledAmountMismatch, func(w *world) gatewayops.Order {
			w.view("tx1", success, 100, t0)
			w.settle.Record(context.Background(), settlement.Entry{TxnID: "tx1", CycleID: "c9", Amount: 99})
			return order("A1", "tx1", "SUCCESS", 100, "PAID", t0)
		}, "cycle c9 settled 0.99"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld()
			w.put(c.setup(w))
			s := w.run(t)
			ex, ok := w.open(t)[c.kind]
			if !ok || len(w.open(t)) != 1 || s.Raised != 1 {
				t.Fatalf("want exactly %s, got %+v and %d raised", c.kind, w.open(t), s.Raised)
			}
			if ex.TxnID != "tx1" || ex.Action != reconciliation.ActionInvestigate || ex.Bank != "shop:shop-1" || !contains(ex.Detail, c.want) || !contains(ex.Detail, "A1") || !contains(ex.Detail, "Corner Shop") {
				t.Fatalf("%+v", ex)
			}
			// Running again updates the same exception: it is not duplicated.
			w.run(t)
			if list, _ := w.store.List(context.Background(), ""); len(list) != 1 {
				t.Fatalf("a second run made %d exceptions", len(list))
			}
		})
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestRefundsThatDisagreeAreRaisedInBothDirections(t *testing.T) {
	w := newWorld()
	o1 := order("A1", "tx1", "SUCCESS", 1000, "PAID", t0)
	w.view("tx1", success, 1000, t0)
	w.settle.Record(context.Background(), settlement.Entry{TxnID: "tx1", CycleID: "c1", Amount: 1000})
	o1.Refunds = []gatewayops.Refund{{RefundID: "R1", TxnID: "rf1", AmountPaise: 400, Status: "PROCESSED"}, {RefundID: "R2", TxnID: "rf2", AmountPaise: 300, Status: "FAILED"}, {RefundID: "R3", TxnID: "rf3", AmountPaise: 100, Status: "PROCESSED"}}
	w.view("rf2", success, 300, t0) // the switch paid it; the PSP thinks it failed
	w.view("rf3", success, 100, t0) // agrees
	w.put(o1)
	w.run(t)
	list, _ := w.store.List(context.Background(), reconciliation.StatusOpen)
	got := map[string]bool{}
	for _, e := range list {
		got[e.TxnID] = e.Kind == KindRefundDisagrees
	}
	if len(list) != 2 || !got["rf1"] || !got["rf2"] {
		t.Fatalf("a PROCESSED refund the switch does not know, and a FAILED one it paid, must be raised; an agreeing one must not: %+v", list)
	}
}

// Events and callbacks arrive a moment apart: something that heals itself in seconds is not a finding.
func TestNewOrdersAndRecentSuccessesAreGivenTheirGrace(t *testing.T) {
	w := newWorld()
	w.now = t0.Add(5 * time.Minute)
	w.put(order("A1", "tx1", "SUCCESS", 100, "PAID", t0)) // 5 minutes old: still inside the 10-minute grace
	if s := w.run(t); s.Raised != 0 {
		t.Fatalf("an order inside the grace was judged: %v", w.open(t))
	}
	// A payment the switch completed 2 minutes ago, not yet known paid by the PSP.
	w.now = t0.Add(time.Hour)
	w.put(order("A2", "tx2", "SENDING", 100, "PROCESSING", t0))
	w.view("tx2", success, 100, w.now.Add(-2*time.Minute))
	if s := w.run(t); s.Raised != 0 {
		t.Fatalf("a callback that is two minutes late was raised: %v", w.open(t))
	}
	w.now = w.now.Add(20 * time.Minute)
	if s := w.run(t); s.Raised != 1 || w.open(t)[KindMoneyMovedOrderUnpaid].TxnID != "tx2" {
		t.Fatalf("after the grace it must be raised: %v", w.open(t))
	}
	// Settlement gets its own, longer, grace.
	w2 := newWorld()
	w2.now = t0.Add(time.Hour)
	w2.put(order("A1", "tx1", "SUCCESS", 100, "PAID", t0))
	w2.view("tx1", success, 100, t0.Add(30*time.Minute)) // succeeded half an hour ago
	if s := w2.run(t); s.Raised != 0 {
		t.Fatalf("a payment inside the settlement grace was raised: %v", w2.open(t))
	}
}

func TestWhenTheProblemIsFixedItIsClearedAndTheBankReconciliationIsLeftAlone(t *testing.T) {
	w := newWorld()
	w.put(order("A1", "tx1", "SUCCESS", 100, "PAID", t0))
	w.run(t) // the switch has no record: raised
	if _, ok := w.open(t)[KindPaidUnknownToSwitch]; !ok {
		t.Fatal("not raised")
	}
	// One that belongs to the bank reconciliation, about a payment the shop reconciler also sees.
	w.store.Upsert(context.Background(), reconciliation.Exception{ID: "tx1/MISSING_CAPTURE/bank-a", TxnID: "tx1", Kind: reconciliation.KindMissingCapture, Bank: "bank-a"})

	w.view("tx1", success, 100, t0)
	w.settle.Record(context.Background(), settlement.Entry{TxnID: "tx1", CycleID: "c1", Amount: 100})
	s := w.run(t)
	if s.Cleared != 1 {
		t.Fatalf("%+v", s)
	}
	open := w.open(t)
	if _, still := open[KindPaidUnknownToSwitch]; still {
		t.Fatal("the fixed exception stayed open")
	}
	if _, ok := open[reconciliation.KindMissingCapture]; !ok {
		t.Fatal("an exception the bank reconciliation raised was resolved by the shop reconciler")
	}
}

// If a PSP could not be read the reconciler saw only part of the picture; a problem that is absent from
// what it saw has not gone away.
func TestAnUnreadablePSPClearsNothing(t *testing.T) {
	w := newWorld()
	w.put(order("A1", "tx1", "SUCCESS", 100, "PAID", t0))
	w.run(t)
	if len(w.open(t)) != 1 {
		t.Fatal("setup")
	}
	w.orders.res = []gatewayops.PSPOrders{{PSP: "psp-alpha", Error: "could not be reached"}}
	s := w.run(t)
	if len(s.Unreadable) != 1 || s.Unreadable[0] != "psp-alpha" || s.Cleared != 0 || len(w.open(t)) != 1 {
		t.Fatalf("%+v %v", s, w.open(t))
	}
	// A problem on a PSP that was read is still raised while another is down.
	w.orders.res = []gatewayops.PSPOrders{{PSP: "psp-alpha", Error: "x"}, {PSP: "psp-beta", Orders: []gatewayops.Order{order("B1", "tx9", "SUCCESS", 100, "PAID", t0)}}}
	if s := w.run(t); s.Raised != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestASettlementStoreThatCannotAnswerRaisesNothingAboutThePayment(t *testing.T) {
	w := newWorld()
	w.r.Settle = brokenSettle{}
	w.put(order("A1", "tx1", "SUCCESS", 100, "PAID", t0))
	w.view("tx1", success, 100, t0)
	if s := w.run(t); s.Raised != 0 {
		t.Fatalf("not knowing is not a finding: %v", w.open(t))
	}
}

// The conservative rule, pinned: while any PSP cannot be read nothing is cleared, even a problem on a PSP
// that was read and is now fixed. It is cleared on the next run that sees every PSP.
func TestWhileAnyPSPIsUnreadableEvenAFixedProblemIsLeftOpen(t *testing.T) {
	w := newWorld()
	w.put(order("A1", "tx1", "SUCCESS", 100, "PAID", t0))
	w.run(t) // raised: the switch has no record
	w.view("tx1", success, 100, t0)
	w.settle.Record(context.Background(), settlement.Entry{TxnID: "tx1", CycleID: "c1", Amount: 100})
	w.orders.res = []gatewayops.PSPOrders{
		{PSP: "psp-alpha", Orders: []gatewayops.Order{order("A1", "tx1", "SUCCESS", 100, "PAID", t0)}},
		{PSP: "psp-beta", Error: "could not be reached"},
	}
	if s := w.run(t); s.Cleared != 0 || len(w.open(t)) != 1 {
		t.Fatalf("%+v %v", s, w.open(t))
	}
	w.orders.res = w.orders.res[:1]
	if s := w.run(t); s.Cleared != 1 || len(w.open(t)) != 0 {
		t.Fatalf("with every PSP readable the fixed problem is cleared: %+v %v", s, w.open(t))
	}
}

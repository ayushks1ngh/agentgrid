package app_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/psp/app"
)

func multiCellApp(t *testing.T, cells []uint) (*app.App, *fakeSwitch) {
	t.Helper()
	f := &fakeSwitch{reply: func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(r), nil }}
	f.mrespond, f.execute = activeResp, charged
	f.respond = func(*openupiv1.RespondCollectRequest) *openupiv1.RespondCollectResponse { return approved() }
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(f))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	a := app.New(app.Config{ID: "psp-test", Cell: 1, Cells: cells, Timeout: 300 * time.Millisecond},
		openupiv1connect.NewSwitchServiceClient(http.DefaultClient, srv.URL), nil)
	return a, f
}

func cellOf(t *testing.T, id string) uint {
	t.Helper()
	p, err := txnid.Parse(id)
	if err != nil {
		t.Fatal(err)
	}
	return uint(p.Cell())
}

func payAs(a *app.App, payer string) {
	in := good
	in.From = payer
	a.Pay(context.Background(), in)
}

func TestDifferentPayersSpreadOverTheConfiguredCells(t *testing.T) {
	a, f := multiCellApp(t, []uint{3, 4})
	for i := 0; i < 80; i++ {
		payAs(a, fmt.Sprintf("payer%d@alpha", i))
	}
	seen := map[uint]int{}
	for _, r := range f.seen {
		seen[cellOf(t, r.Header.TxnId)]++
	}
	if len(seen) != 2 || seen[3] < 20 || seen[4] < 20 || seen[1] != 0 {
		t.Fatalf("payers by cell: %v (want a fair share in each of 3 and 4, none in 1)", seen)
	}
}

// One payer's attempts must all reach one cell: their velocity counters and
// limits live where their payments are seen, so splitting them would let them
// exceed a limit by spreading out.
func TestOnePayerIsAlwaysServedByTheSameCell(t *testing.T) {
	a, f := multiCellApp(t, []uint{3, 4})
	for i := 0; i < 40; i++ {
		payAs(a, "alice@alpha")
	}
	seen := map[uint]int{}
	for _, r := range f.seen {
		seen[cellOf(t, r.Header.TxnId)]++
	}
	if len(seen) != 1 {
		t.Fatalf("one payer's payments went to several cells: %v", seen)
	}
}

func TestTheChoiceOfCellDoesNotDependOnTheOrderTheyAreConfigured(t *testing.T) {
	a1, f1 := multiCellApp(t, []uint{3, 4})
	a2, f2 := multiCellApp(t, []uint{4, 3})
	for i := 0; i < 20; i++ {
		p := fmt.Sprintf("payer%d@alpha", i)
		payAs(a1, p)
		payAs(a2, p)
	}
	for i := range f1.seen {
		if cellOf(t, f1.seen[i].Header.TxnId) != cellOf(t, f2.seen[i].Header.TxnId) {
			t.Fatalf("payer %d is served by different cells depending on configuration order", i)
		}
	}
}

func TestCollectsAndMandatesLiveInThePayersCell(t *testing.T) {
	a, f := multiCellApp(t, []uint{3, 4})
	for i := 0; i < 20; i++ {
		payer := fmt.Sprintf("payer%d@alpha", i)
		want := cellOf(t, payAndCell(t, a, f, payer))
		c, err := a.RequestMoney(context.Background(), app.CollectInput{Payee: "bob@beta", Payer: payer, Amount: "5"})
		if err != nil {
			t.Fatal(err)
		}
		m, err := a.RequestMandate(context.Background(), app.MandateInput{Payee: "bob@beta", Payer: payer, Max: "5", Frequency: "daily", Days: 3})
		if err != nil {
			t.Fatal(err)
		}
		if cellOf(t, c.ID) != want || cellOf(t, m.ID) != want {
			t.Fatalf("%s: payment in cell %d, collect in %d, mandate in %d", payer, want, cellOf(t, c.ID), cellOf(t, m.ID))
		}
	}
}

func payAndCell(t *testing.T, a *app.App, f *fakeSwitch, payer string) string {
	t.Helper()
	before := len(f.seen)
	payAs(a, payer)
	return f.seen[before].Header.TxnId
}

func TestWithNoCellListTheSingleConfiguredCellIsUsed(t *testing.T) {
	a, f := multiCellApp(t, nil)
	for i := 0; i < 5; i++ {
		a.Pay(context.Background(), good)
	}
	for _, r := range f.seen {
		if c := cellOf(t, r.Header.TxnId); c != 1 {
			t.Fatalf("cell %d, want 1", c)
		}
	}
}

func TestARetryKeepsItsCell(t *testing.T) {
	a, f := multiCellApp(t, []uint{3, 4})
	f.reply = func(n int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		if n == 1 {
			time.Sleep(600 * time.Millisecond)
		}
		return ok(r), nil
	}
	p, _ := a.Pay(context.Background(), good)
	a.Retry(context.Background(), p.TxnID)
	if len(f.seen) != 2 || f.seen[0].Header.TxnId != f.seen[1].Header.TxnId {
		t.Fatalf("retry changed the id: %v", f.seen)
	}
}

// A mandate lives in one cell, so a charge under it must be taken in that cell.
func TestAChargeIsTakenInTheCellOfItsMandate(t *testing.T) {
	a, f := multiCellApp(t, []uint{3, 4})
	for i := 0; i < 12; i++ {
		it, err := a.RequestMandate(context.Background(), gym)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.Charge(context.Background(), it.Key, "10", ""); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.execs) != 12 {
		t.Fatalf("%d executions", len(f.execs))
	}
	for i, e := range f.execs {
		if cellOf(t, e.Header.TxnId) != cellOf(t, e.MandateId) {
			t.Fatalf("execution %d: payment in cell %d, mandate in cell %d", i, cellOf(t, e.Header.TxnId), cellOf(t, e.MandateId))
		}
	}
}

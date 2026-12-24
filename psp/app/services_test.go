package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/psp/app"
)

// clock is a settable time, so a scheduled payment can be made due without waiting.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func svcSetup(t *testing.T, reply func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error)) (*app.App, *fakeSwitch, *clock) {
	t.Helper()
	f := &fakeSwitch{reply: reply, mrespond: activeResp, execute: charged}
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(f))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	clk := &clock{t: time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)}
	a := app.New(app.Config{ID: "psp-test", Cell: 1, Timeout: 300 * time.Millisecond,
		Users: []app.User{{VPA: "alice@alpha", Name: "Alice"}}},
		openupiv1connect.NewSwitchServiceClient(http.DefaultClient, srv.URL), clk.now)
	return a, f, clk
}

func payOK(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(r), nil }

func reply(state openupiv1.TxnState, code openupiv1.ResponseCode) func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
	return func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		return &openupiv1.PayResponse{State: state, Code: code}, nil
	}
}

var bill = app.ServicePayInput{From: "alice@alpha", PIN: "1234", BillerID: "sunrise-power", Identifier: "123456789"}

func TestCatalogueIsConsistent(t *testing.T) {
	cats, billers := app.Catalogue()
	byCat := map[string]int{}
	ids, vpas := map[string]bool{}, map[string]bool{}
	for _, c := range cats {
		if c.Name == "" || c.IDLabel == "" || c.Pattern == "" || (c.Kind != "bill" && c.Kind != "plan" && c.Kind != "topup") {
			t.Errorf("category %+v is incomplete", c)
		}
	}
	for _, b := range billers {
		byCat[b.Category]++
		if ids[b.ID] || vpas[b.VPA] {
			t.Errorf("duplicate biller %s / %s", b.ID, b.VPA)
		}
		ids[b.ID], vpas[b.VPA] = true, true
		if !b.Demo || !strings.HasSuffix(b.VPA, "@"+app.BillerHandle) || b.Name == "" || b.IDLabel == "" {
			t.Errorf("biller %+v", b)
		}
		if (b.Kind == "plan") != (len(b.Plans) > 0) {
			t.Errorf("biller %s: plans do not match its kind", b.ID)
		}
		for _, p := range b.Plans {
			if p.Amount <= 0 || p.Amount > 200000 || p.ID == "" {
				t.Errorf("plan %+v", p)
			}
		}
	}
	for _, want := range []string{"electricity", "gas", "water", "broadband", "mobile", "dth", "creditcard", "fastag"} {
		if byCat[want] < 3 {
			t.Errorf("%s has %d billers, want several", want, byCat[want])
		}
	}
}

// The switch and the banks are configured separately from the table; a biller missing there would
// fail every payment with "invalid VPA".
func TestEveryBillerIsInTheDeploymentConfiguration(t *testing.T) {
	vpas, accounts := app.BillerAccounts()
	for _, f := range []string{"../../platform/compose/docker-compose.yml", "../../platform/compose/cells.yml", "../../platform/k8s/cell/switch.yaml"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range vpas {
			if !strings.Contains(string(b), v) {
				t.Errorf("%s lacks %s", f, v)
			}
		}
	}
	for _, f := range []string{"../../platform/compose/docker-compose.yml", "../../platform/k8s/base/banks.yaml"} {
		b, _ := os.ReadFile(f)
		for _, a := range accounts {
			if !strings.Contains(string(b), a) {
				t.Errorf("%s lacks %s", f, a)
			}
		}
	}
}

func TestIdentifiersAreValidated(t *testing.T) {
	good := map[string]string{"sunrise-power": "12345678", "cityflame-gas": "123456789012", "fibernet-home": "ab12cd34", "zing-mobile": "9876543210",
		"dishview-dth": "12345678901", "alpha-card": "4242", "tollpass-fastag": "ka 01-ab 1234"}
	for biller, id := range good {
		if _, _, _, err := app.LookupBiller(biller, id); err != nil {
			t.Errorf("%s %q: %v", biller, id, err)
		}
	}
	bad := map[string]string{"sunrise-power": "1234", "cityflame-gas": "12345678x", "zing-mobile": "5876543210", "dishview-dth": "123", "alpha-card": "42421",
		"tollpass-fastag": "KA01", "fibernet-home": "ab-1", "nobody": "12345678"}
	for biller, id := range bad {
		if _, _, _, err := app.LookupBiller(biller, id); err == nil {
			t.Errorf("%s %q accepted", biller, id)
		}
	}
}

func TestBillLookupIsDeterministicAndClearlySimulated(t *testing.T) {
	a, err := app.FetchBill("sunrise-power", "123456789")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := app.FetchBill("sunrise-power", " 123456789 ")
	if a != b {
		t.Fatalf("same input, different bill: %+v %+v", a, b)
	}
	if !a.Simulated || !strings.Contains(a.Note, "Demo biller") || a.Amount < 24000 || a.Amount > 185099 {
		t.Fatalf("%+v", a)
	}
	seen := map[int64]bool{}
	for i := 0; i < 20; i++ {
		x, _ := app.FetchBill("sunrise-power", "1234567"+string(rune('0'+i%10))+string(rune('0'+i/10)))
		seen[x.Amount] = true
	}
	if len(seen) < 10 {
		t.Fatalf("only %d distinct amounts for 20 customers", len(seen))
	}
	if c, _ := app.FetchBill("metro-electric", "123456789"); c.Amount == a.Amount && c.Customer == a.Customer {
		t.Error("two billers gave the same bill")
	}
	if _, err := app.FetchBill("zing-mobile", "9876543210"); err == nil {
		t.Error("a prepaid number has no bill")
	}
}

func TestPayingABillUsesTheOrdinaryPaymentPath(t *testing.T) {
	a, f, _ := svcSetup(t, payOK)
	due, _ := app.FetchBill("sunrise-power", "123456789")
	p, err := a.PayService(context.Background(), bill)
	if err != nil || p.State != "SUCCESS" {
		t.Fatalf("%+v %v", p, err)
	}
	r := f.seen[0]
	if r.PayeeVpa != "sunrise-power@beta" || r.PayerVpa != "alice@alpha" || r.Amount.MinorUnits != due.Amount || string(r.EncryptedPinBlock) != "1234" ||
		r.Header.TxnId != p.TxnID || r.Header.MsgId != "m1" || !strings.Contains(r.Note, "Electricity") || !strings.Contains(r.Note, "123456789") {
		t.Fatalf("request: %+v", r)
	}
	if l := a.List(); len(l) != 1 || l[0].TxnID != p.TxnID {
		t.Fatalf("the payment is not in the ordinary list: %+v", l)
	}
	// A retry of this payment is the ordinary retry, same ids.
	if _, err := a.Retry(context.Background(), p.TxnID); err != nil || f.seen[1].Header.TxnId != p.TxnID || f.seen[1].Header.MsgId != "m1" {
		t.Fatalf("retry: %v", err)
	}
}

func TestRechargeCardAndFASTagPayTheirBillersTheRightAmount(t *testing.T) {
	a, f, _ := svcSetup(t, payOK)
	ctx := context.Background()
	if _, err := a.PayService(ctx, app.ServicePayInput{From: "alice@alpha", PIN: "1234", BillerID: "zing-mobile", Identifier: "9876543210", PlanID: "p299"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.PayService(ctx, app.ServicePayInput{From: "alice@alpha", PIN: "1234", BillerID: "tollpass-fastag", Identifier: "KA01AB1234", Amount: "500"}); err != nil {
		t.Fatal(err)
	}
	due, _ := app.FetchBill("alpha-card", "4242")
	if _, err := a.PayService(ctx, app.ServicePayInput{From: "alice@alpha", PIN: "1234", BillerID: "alpha-card", Identifier: "4242", Amount: "100"}); err != nil {
		t.Fatal(err)
	}
	if f.seen[0].Amount.MinorUnits != 29900 || f.seen[0].PayeeVpa != "zing-mobile@beta" || !strings.Contains(f.seen[0].Note, "9876543210") ||
		f.seen[1].Amount.MinorUnits != 50000 || f.seen[2].Amount.MinorUnits != 10000 || due.Amount < 10000 {
		t.Fatalf("%+v", f.seen)
	}
}

func TestInvalidServicePaymentsNeverReachTheSwitch(t *testing.T) {
	a, f, _ := svcSetup(t, payOK)
	due, _ := app.FetchBill("sunrise-power", "123456789")
	over := minorRupees(due.Amount + 100)
	for name, in := range map[string]app.ServicePayInput{
		"bad id":          {From: "alice@alpha", PIN: "1", BillerID: "sunrise-power", Identifier: "12"},
		"unknown biller":  {From: "alice@alpha", PIN: "1", BillerID: "nobody", Identifier: "123456789"},
		"more than due":   {From: "alice@alpha", PIN: "1", BillerID: "sunrise-power", Identifier: "123456789", Amount: over},
		"no pin":          {From: "alice@alpha", BillerID: "sunrise-power", Identifier: "123456789"},
		"no plan":         {From: "alice@alpha", PIN: "1", BillerID: "zing-mobile", Identifier: "9876543210"},
		"plan of another": {From: "alice@alpha", PIN: "1", BillerID: "zing-mobile", Identifier: "9876543210", PlanID: "d250"},
		"topup too small": {From: "alice@alpha", PIN: "1", BillerID: "tollpass-fastag", Identifier: "KA01AB1234", Amount: "5"},
		"topup too large": {From: "alice@alpha", PIN: "1", BillerID: "tollpass-fastag", Identifier: "KA01AB1234", Amount: "99999"},
		"topup no amount": {From: "alice@alpha", PIN: "1", BillerID: "tollpass-fastag", Identifier: "KA01AB1234"},
	} {
		if _, err := a.PayService(context.Background(), in); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if len(f.seen) != 0 {
		t.Fatalf("%d requests reached the switch", len(f.seen))
	}
}

func minorRupees(m int64) string {
	b, _ := json.Marshal(float64(m) / 100)
	return string(b)
}

func TestWrongPINIsDeclinedInWordsAndEarnsNothing(t *testing.T) {
	a, _, _ := svcSetup(t, reply(openupiv1.TxnState_TXN_STATE_DECLINED, openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN))
	p, err := a.PayService(context.Background(), bill)
	if err != nil || p.State != "DECLINED" || p.Message != "Wrong PIN." {
		t.Fatalf("%+v %v", p, err)
	}
	if r := a.RewardsFor("alice@alpha"); r.Balance != 0 || len(r.History) != 0 {
		t.Fatalf("a declined payment earned %+v", r)
	}
}

func TestADeemedServicePaymentStaysPendingAndEarnsNothingUntilItSucceeds(t *testing.T) {
	a, _, _ := svcSetup(t, reply(openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED))
	p, err := a.PayService(context.Background(), bill)
	if err != nil || p.State != "DEEMED" || !strings.Contains(p.Message, "Pending") {
		t.Fatalf("%+v %v", p, err)
	}
	if r := a.RewardsFor("alice@alpha"); r.Balance != 0 {
		t.Fatalf("a pending payment earned %+v", r)
	}
	// The switch later confirms it: now, and only once, it earns.
	a.NotifyStatus(context.Background(), connect.NewRequest(&openupiv1.NotifyStatusRequest{
		Header: &openupiv1.Header{TxnId: p.TxnID, MsgId: "n1"}, Seq: 5, State: openupiv1.TxnState_TXN_STATE_SUCCESS, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}))
	var r app.Rewards
	for i := 0; i < 3; i++ {
		r = a.RewardsFor("alice@alpha")
	}
	if len(r.History) != 1 || r.Balance != r.History[0].Points || r.Balance < 1 {
		t.Fatalf("after success: %+v", r)
	}
}

func TestRewardsAreIdempotentPerTransactionAndFollowTheRuleTable(t *testing.T) {
	a, _, _ := svcSetup(t, payOK)
	p, _ := a.PayService(context.Background(), app.ServicePayInput{From: "alice@alpha", PIN: "1234", BillerID: "zing-mobile", Identifier: "9876543210", PlanID: "p719"})
	first := a.RewardsFor("alice@alpha")
	// The same payment seen again many ways (status refresh, retry, repeated reads) earns once.
	a.Refresh(context.Background(), p.TxnID)
	a.Retry(context.Background(), p.TxnID)
	for i := 0; i < 5; i++ {
		a.RewardsFor("alice@alpha")
	}
	got := a.RewardsFor("alice@alpha")
	if want := int64(719 * 3 / 100); first.Balance != want || got.Balance != want || len(got.History) != 1 || got.History[0].TxnID != p.TxnID {
		t.Fatalf("want %d once, got %+v", want, got)
	}
	if other := a.RewardsFor("bob@beta"); other.Balance != 0 {
		t.Fatalf("another customer has points: %+v", other)
	}
	if !strings.Contains(got.Note, "not money") {
		t.Error("points must say they are not money")
	}
}

func TestAPaymentThatFailsOrIsReversedEarnsNothing(t *testing.T) {
	for _, st := range []openupiv1.TxnState{openupiv1.TxnState_TXN_STATE_FAILED, openupiv1.TxnState_TXN_STATE_REVERSED, openupiv1.TxnState_TXN_STATE_DECLINED} {
		a, _, _ := svcSetup(t, reply(st, openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS))
		if _, err := a.PayService(context.Background(), bill); err != nil {
			t.Fatal(err)
		}
		if r := a.RewardsFor("alice@alpha"); r.Balance != 0 {
			t.Errorf("%v earned %+v", st, r)
		}
	}
}

// ---- scheduled payments

var rent = app.ScheduleInput{From: "alice@alpha", To: "bob@beta", Amount: "250", PIN: "1234", Note: "Rent share"}

func schedule(t *testing.T, a *app.App, clk *clock, in app.ScheduleInput, after time.Duration) app.Scheduled {
	t.Helper()
	in.DueAt = clk.now().Add(after).Format(time.RFC3339)
	s, err := a.Schedule(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSchedulingTakesTheMandateWithThePINNowAndKeepsNoPIN(t *testing.T) {
	a, f, clk := svcSetup(t, payOK)
	s := schedule(t, a, clk, rent, 48*time.Hour)
	if s.State != "SCHEDULED" || s.Amount != 25000 {
		t.Fatalf("%+v", s)
	}
	m := f.mandates[0]
	if m.PayerVpa != "alice@alpha" || m.PayeeVpa != "bob@beta" || m.MaxAmount.MinorUnits != 25000 || m.ValidUntil.AsTime().Before(clk.now().Add(48*time.Hour)) {
		t.Fatalf("mandate: %+v", m)
	}
	if len(f.mresp) != 1 || !f.mresp[0].Approve || string(f.mresp[0].EncryptedPinBlock) != "1234" {
		t.Fatalf("the payer's approval: %+v", f.mresp)
	}
	if b, _ := json.Marshal(a.ListScheduled("alice@alpha")); strings.Contains(string(b), "1234") {
		t.Fatal("the PIN is in what the API shows")
	}
	clk.add(49 * time.Hour)
	a.RunDueScheduled(context.Background())
	for _, e := range f.execs {
		if strings.Contains(e.String(), "1234") {
			t.Fatal("the PIN was sent again at execution")
		}
	}
}

func TestAScheduledPaymentExecutesOnceWhenDueAndNeverTwice(t *testing.T) {
	a, f, clk := svcSetup(t, payOK)
	s := schedule(t, a, clk, rent, time.Hour)
	if n := a.RunDueScheduled(context.Background()); n != 0 || len(f.execs) != 0 {
		t.Fatalf("ran before it was due: %d", n)
	}
	clk.add(61 * time.Minute)
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for i := 0; i < 8; i++ { // eight tickers at once
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := a.RunDueScheduled(context.Background())
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	clk.add(time.Hour)
	total += a.RunDueScheduled(context.Background())
	if total != 1 || len(f.execs) != 1 {
		t.Fatalf("ran %d times, the switch saw %d executions", total, len(f.execs))
	}
	if e := f.execs[0]; e.Amount.MinorUnits != 25000 || e.Header.MsgId != "e1" {
		t.Fatalf("execution: %+v", e)
	}
	v := a.ListScheduled("alice@alpha")[0]
	if v.ID != s.ID || v.State != "PAID" || v.PaymentTxnID == "" || len(f.revokes) != 1 {
		t.Fatalf("after: %+v, revokes %d", v, len(f.revokes))
	}
	if pay := a.List(); len(pay) != 1 || pay[0].State != "SUCCESS" {
		t.Fatalf("the payment is not in the ordinary list: %+v", pay)
	}
}

func TestACancelledScheduledPaymentNeverRuns(t *testing.T) {
	a, f, clk := svcSetup(t, payOK)
	s := schedule(t, a, clk, rent, time.Hour)
	c, err := a.CancelScheduled(context.Background(), s.ID)
	if err != nil || c.State != "CANCELLED" || len(f.revokes) != 1 {
		t.Fatalf("%+v %v revokes %d", c, err, len(f.revokes))
	}
	clk.add(2 * time.Hour)
	if n := a.RunDueScheduled(context.Background()); n != 0 || len(f.execs) != 0 {
		t.Fatalf("a cancelled payment ran")
	}
	if _, err := a.CancelScheduled(context.Background(), s.ID); err == nil {
		t.Error("cancelled twice")
	}
	if _, err := a.CancelScheduled(context.Background(), "sch-nope"); err != app.ErrNotFound {
		t.Errorf("unknown: %v", err)
	}
}

func TestAPaymentThatAlreadyRanCannotBeCancelled(t *testing.T) {
	a, f, clk := svcSetup(t, payOK)
	s := schedule(t, a, clk, rent, time.Hour)
	clk.add(2 * time.Hour)
	a.RunDueScheduled(context.Background())
	if _, err := a.CancelScheduled(context.Background(), s.ID); err == nil || len(f.revokes) != 1 {
		t.Fatalf("cancel after running: %v, revokes %d", err, len(f.revokes))
	}
}

func TestAFailedScheduledPaymentIsRecordedAndShown(t *testing.T) {
	a, f, clk := svcSetup(t, payOK)
	f.execute = func(*openupiv1.ExecuteMandateRequest) *openupiv1.ExecuteMandateResponse {
		return &openupiv1.ExecuteMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS}
	}
	schedule(t, a, clk, rent, time.Hour)
	clk.add(2 * time.Hour)
	a.RunDueScheduled(context.Background())
	v := a.ListScheduled("alice@alpha")[0]
	if v.State != "FAILED" || !strings.Contains(v.Message, "Not enough money") || v.Error == "" {
		t.Fatalf("%+v", v)
	}
	if n := a.RunDueScheduled(context.Background()); n != 0 || len(f.execs) != 1 {
		t.Fatalf("a failed payment ran again: %d, execs %d", n, len(f.execs))
	}
}

func TestAScheduledPaymentWithNoAnswerIsPendingNotFailed(t *testing.T) {
	a, f, clk := svcSetup(t, payOK)
	f.execute = func(*openupiv1.ExecuteMandateRequest) *openupiv1.ExecuteMandateResponse {
		return &openupiv1.ExecuteMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_DEEMED, State: openupiv1.TxnState_TXN_STATE_DEEMED}
	}
	schedule(t, a, clk, rent, time.Hour)
	clk.add(2 * time.Hour)
	a.RunDueScheduled(context.Background())
	v := a.ListScheduled("alice@alpha")[0]
	if v.State != "PENDING" || !strings.Contains(v.Message, "Pending") || v.PaymentTxnID == "" {
		t.Fatalf("%+v", v)
	}
}

func TestSchedulingWithAWrongPINSchedulesNothing(t *testing.T) {
	a, f, clk := svcSetup(t, payOK)
	f.mrespond = func(r *openupiv1.RespondMandateRequest) *openupiv1.RespondMandateResponse {
		if r.Approve {
			return &openupiv1.RespondMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN, State: openupiv1.MandateState_MANDATE_STATE_PENDING}
		}
		return &openupiv1.RespondMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, State: openupiv1.MandateState_MANDATE_STATE_DECLINED}
	}
	in := rent
	in.DueAt = clk.now().Add(time.Hour).Format(time.RFC3339)
	if _, err := a.Schedule(context.Background(), in); err == nil || !strings.Contains(err.Error(), "Wrong PIN") {
		t.Fatalf("%v", err)
	}
	if len(a.ListScheduled("")) != 0 {
		t.Fatal("a scheduled payment exists without an approval")
	}
	clk.add(2 * time.Hour)
	if a.RunDueScheduled(context.Background()) != 0 || len(f.execs) != 0 {
		t.Fatal("ran")
	}
}

func TestBadScheduledPaymentsNeverLeaveThePSP(t *testing.T) {
	a, f, clk := svcSetup(t, payOK)
	for name, mut := range map[string]func(*app.ScheduleInput){
		"in the past": func(s *app.ScheduleInput) { s.DueAt = clk.now().Add(-time.Hour).Format(time.RFC3339) },
		"too far":     func(s *app.ScheduleInput) { s.DueAt = clk.now().Add(400 * 24 * time.Hour).Format(time.RFC3339) },
		"no date":     func(s *app.ScheduleInput) { s.DueAt = "" },
		"no pin":      func(s *app.ScheduleInput) { s.PIN = "" },
		"to self":     func(s *app.ScheduleInput) { s.To = s.From },
		"zero":        func(s *app.ScheduleInput) { s.Amount = "0" },
		"not a vpa":   func(s *app.ScheduleInput) { s.To = "bob" },
	} {
		in := rent
		in.DueAt = clk.now().Add(time.Hour).Format(time.RFC3339)
		mut(&in)
		if _, err := a.Schedule(context.Background(), in); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if len(f.mandates) != 0 {
		t.Fatalf("%d requests reached the switch", len(f.mandates))
	}
}

// ---- over HTTP

func TestTheServicesEndpointsAndPage(t *testing.T) {
	a, f, _ := svcSetup(t, payOK)
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	get := func(path string) (int, string) {
		r, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}
	if code, body := get("/services"); code != 200 || !strings.Contains(body, "Demo biller") && !strings.Contains(body, "demo biller") {
		t.Fatalf("/services: %d", code)
	}
	if code, body := get("/api/services/billers"); code != 200 || !strings.Contains(body, "sunrise-power@beta") {
		t.Fatalf("billers: %d", code)
	}
	if code, body := get("/api/services/bill?biller=sunrise-power&identifier=123456789"); code != 200 || !strings.Contains(body, `"simulated":true`) {
		t.Fatalf("bill: %d %s", code, body)
	}
	if code, _ := get("/api/services/bill?biller=sunrise-power&identifier=1"); code != 400 {
		t.Fatalf("bad id: %d", code)
	}
	body, _ := json.Marshal(bill)
	resp, err := http.Post(srv.URL+"/api/services/pay", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	var p app.Payment
	json.NewDecoder(resp.Body).Decode(&p)
	resp.Body.Close()
	if resp.StatusCode != 200 || p.State != "SUCCESS" || len(f.seen) != 1 {
		t.Fatalf("pay: %d %+v", resp.StatusCode, p)
	}
	if code, body := get("/api/services/rewards?user=alice@alpha"); code != 200 || !strings.Contains(body, `"balance":`) || strings.Contains(body, `"balance":0`) {
		t.Fatalf("rewards: %d %s", code, body)
	}
	if code, body := get("/api/services/scheduled?user=alice@alpha"); code != 200 || strings.TrimSpace(body) != "[]" {
		t.Fatalf("scheduled: %d %s", code, body)
	}
}

// The services page: static, no framework, no outside requests, every user-supplied string is text.
func TestTheServicesPageIsSelfContainedAndSafe(t *testing.T) {
	b, err := webFS.ReadFile("web/services.html")
	if err != nil {
		t.Fatal(err)
	}
	page := withScripts(t, string(b))
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "http://", "https://", "src=\"//"} {
		if strings.Contains(page, bad) {
			t.Errorf("the page contains %q", bad)
		}
	}
	// One stylesheet is allowed: the shared design tokens (ADR-079), served by this PSP; and the site's own icon.
	if n := strings.Count(page, "<link"); n != strings.Count(page, `<link rel="stylesheet" href="/tokens.css">`)+strings.Count(page, `<link rel="icon" href="/favicon.svg" type="image/svg+xml">`) {
		t.Errorf("the page links a file other than /tokens.css and /favicon.svg")
	}
	// Its scripts are this PSP's own: the shared start-up, the payer's device lock (ADR-058) and the page.
	for _, m := range regexp.MustCompile(`<script src="([^"]+)"`).FindAllStringSubmatch(string(b), -1) {
		if m[1] != "/page.js" && m[1] != "/device.js" && m[1] != "/services.js" {
			t.Errorf("the page loads %s", m[1])
		}
	}
	for _, want := range []string{`href="/app"`, "demo biller", "--accent-2", "var(--radius)", "var(--radius-sm)", "min-height: 48px", "linear-gradient(135deg, var(--accent), var(--accent-2))",
		"prefers-color-scheme: dark", "max-width: 520px", "font-size: 16px", "position: sticky", `id="payas-user"`,
		`id="bills"`, `id="recharge"`, `id="cards"`, `id="fastag"`, `id="sched"`, `id="rewards"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
}

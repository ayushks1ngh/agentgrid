package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/psp/app"
)

// What the PSP knows must outlive it (ADR-109). cutStore refuses every write after the first
// `left`: to the store that is a crash at that point, and to the PSP it is what a leader sees once
// another copy has taken over. Trying every point is how these tests look for a payment made twice.
type cutStore struct {
	*app.MemoryOrderStore
	left atomic.Int64
	n    atomic.Int64
}

var errCutOff = errors.New("another copy leads now")

func newCut(st *app.MemoryOrderStore, left int) *cutStore {
	c := &cutStore{MemoryOrderStore: st}
	c.left.Store(int64(left))
	return c
}

func (c *cutStore) write() error {
	c.n.Add(1)
	if c.left.Add(-1) < 0 {
		return errCutOff
	}
	return nil
}

func (c *cutStore) Save(ctx context.Context, r app.OrderRecord) error {
	if err := c.write(); err != nil {
		return err
	}
	return c.MemoryOrderStore.Save(ctx, r)
}

func (c *cutStore) SaveDoc(ctx context.Context, kind, id string, doc []byte) error {
	return c.SaveDocUntil(ctx, kind, id, doc, time.Time{})
}

func (c *cutStore) SaveDocUntil(ctx context.Context, kind, id string, doc []byte, until time.Time) error {
	if err := c.write(); err != nil {
		return err
	}
	return c.MemoryOrderStore.SaveDocUntil(ctx, kind, id, doc, until)
}

const uncut = 1 << 30

type stateWorld struct {
	f   *fakeSwitch
	url string
	clk *clock
}

// newStateWorld has a switch that, like the real one, knows exactly the payments it was sent.
func newStateWorld(t *testing.T) *stateWorld {
	t.Helper()
	f := &fakeSwitch{reply: payOK, mrespond: activeResp, execute: charged}
	f.status = func(txn string) (*openupiv1.GetTxnStatusResponse, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, r := range f.seen {
			if r.Header.TxnId == txn {
				return &openupiv1.GetTxnStatusResponse{State: openupiv1.TxnState_TXN_STATE_SUCCESS, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}, nil
			}
		}
		for _, r := range f.execs {
			if r.Header.TxnId == txn {
				return &openupiv1.GetTxnStatusResponse{State: openupiv1.TxnState_TXN_STATE_SUCCESS, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}, nil
			}
		}
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no such transaction"))
	}
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(f))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &stateWorld{f: f, url: srv.URL, clk: &clock{t: time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)}}
}

func (w *stateWorld) psp(t *testing.T, st app.OrderStore) *app.App {
	t.Helper()
	a := app.New(app.Config{ID: "psp-test", Cell: 1, Timeout: 300 * time.Millisecond, Device: app.DeviceConfig{RPID: devRP, Origin: devOrigin},
		Gateway: app.GatewayConfig{Store: st, OpsToken: "ops", Merchants: []app.Merchant{{ID: "m1", Name: "Shop", VPA: "shop@beta", KeySHA256: strings.Repeat("0", 64)}}}},
		openupiv1connect.NewSwitchServiceClient(http.DefaultClient, w.url), w.clk.now)
	if err := a.LoadOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	return a
}

// taken is how many different payments the switch was asked to make.
func (w *stateWorld) taken() int {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	ids := map[string]bool{}
	for _, r := range w.f.seen {
		ids[r.Header.TxnId] = true
	}
	for _, r := range w.f.execs {
		ids[r.Header.TxnId] = true
	}
	return len(ids)
}

func TestPaymentsRequestsAndPointsSurviveARestartWithoutThePIN(t *testing.T) {
	w, st, ctx := newStateWorld(t), app.NewMemoryOrderStore(), context.Background()
	a := w.psp(t, st)
	p, err := a.Pay(ctx, good)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.PayService(ctx, bill); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RequestMandate(ctx, gym); err != nil {
		t.Fatal(err)
	}
	if _, err := a.NotifyCollect(ctx, connect.NewRequest(&openupiv1.NotifyCollectRequest{Header: &openupiv1.Header{TxnId: "c1", MsgId: "n1"},
		PayerVpa: "alice@alpha", PayeeVpa: "bob@beta", Amount: &openupiv1.Amount{MinorUnits: 500, Currency: "INR"}})); err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal([]any{a.List(), a.ListMandates(), a.ListCollects(), a.RewardsFor("alice@alpha")})
	kinds := []string{"payment", "collect", "mandate", "service_record", "reward", "scheduled"}
	for _, k := range kinds {
		docs, _ := st.LoadDocs(ctx, k)
		for id, d := range docs {
			if strings.Contains(string(d), `"1234"`) || strings.Contains(string(d), "MTIzNA") {
				t.Fatalf("a PIN was stored in %s %s: %s", k, id, d)
			}
		}
	}

	b := w.psp(t, st)
	after, _ := json.Marshal([]any{b.List(), b.ListMandates(), b.ListCollects(), b.RewardsFor("alice@alpha")})
	if string(before) != string(after) {
		t.Fatalf("a restart changed what customers see:\n%s\n%s", before, after)
	}
	if q, err := b.Retry(ctx, p.TxnID); err != nil || q.State != "SUCCESS" || w.taken() != 2 {
		t.Fatalf("retry after a restart: %+v %v, %d payments", q, err, w.taken())
	}
}

func TestNothingIsSentWhenItCannotBeStored(t *testing.T) {
	w, ctx := newStateWorld(t), context.Background()
	a := w.psp(t, newCut(app.NewMemoryOrderStore(), 0))
	if _, err := a.Pay(ctx, good); err == nil {
		t.Fatal("a payment that was not stored was reported as made")
	}
	if w.taken() != 0 || len(a.List()) != 0 {
		t.Fatalf("%d payments reached the switch, %d are listed", w.taken(), len(a.List()))
	}
}

// An unanswered payment is settled by asking the switch, never by sending it again without its PIN.
func TestARestoredPaymentInDoubtIsAskedAboutNotResent(t *testing.T) {
	w, st, ctx := newStateWorld(t), app.NewMemoryOrderStore(), context.Background()
	w.f.reply = func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("lost"))
	}
	p, err := w.psp(t, st).Pay(ctx, good)
	if err != nil || p.State != "UNKNOWN" {
		t.Fatalf("%+v %v", p, err)
	}
	b := w.psp(t, st)
	if q, err := b.Retry(ctx, p.TxnID); err != nil || q.State != "SUCCESS" || len(w.f.seen) != 1 {
		t.Fatalf("%+v %v, sent %d times", q, err, len(w.f.seen))
	}
}

func TestAScheduledPaymentIsMadeOnceWhereverTheProcessStops(t *testing.T) {
	ctx := context.Background()
	for cut := 0; ; cut++ {
		w, st := newStateWorld(t), app.NewMemoryOrderStore()
		schedule(t, w.psp(t, st), w.clk, rent, time.Hour)
		w.clk.add(2 * time.Hour)
		c := newCut(st, cut)
		w.psp(t, c).RunDueScheduled(ctx)

		b := w.psp(t, st)
		w.clk.add(10 * time.Minute)
		for range 3 {
			b.RunDueScheduled(ctx)
			for _, p := range b.List() {
				b.Refresh(ctx, p.TxnID)
			}
		}
		v := b.ListScheduled("alice@alpha")
		if w.taken() > 1 {
			t.Fatalf("stopped after %d writes: paid %d times", cut, w.taken())
		}
		// Stored but never sent is the one case that ends unpaid, and it must say so.
		if len(v) != 1 || !(v[0].State == "PAID" && w.taken() == 1 || v[0].State == "FAILED" && w.taken() == 0) {
			t.Fatalf("stopped after %d writes: %+v with %d payments", cut, v, w.taken())
		}
		if len(w.f.revokes) == 0 {
			t.Fatalf("stopped after %d writes: the single-use mandate was left open", cut)
		}
		if c.left.Load() >= 0 { // the run needed no more writes than this
			if cut < 3 {
				t.Fatalf("only %d writes: the claim is not stored before the payment", cut)
			}
			return
		}
	}
}

func TestACheckoutIsPaidOnceWhereverTheProcessStops(t *testing.T) {
	ctx := context.Background()
	for cut := 0; ; cut++ {
		w, st := newStateWorld(t), app.NewMemoryOrderStore()
		m := app.Merchant{ID: "m1", Name: "Shop", VPA: "shop@beta"}
		o, err := w.psp(t, st).CreateOrder(m, app.OrderInput{OrderID: "R1", Amount: "10", TTL: 3600})
		if err != nil {
			t.Fatal(err)
		}
		in := app.Input{From: "alice@alpha", PIN: "1234"}
		c := newCut(st, cut)
		w.psp(t, c).CheckoutPay(ctx, o.ID, in)

		b := w.psp(t, st)
		b.GatewayTick(ctx)
		b.CheckoutPay(ctx, o.ID, in) // the customer tries again at once
		w.clk.add(10 * time.Minute)
		b.GatewayTick(ctx)
		b.CheckoutPay(ctx, o.ID, in) // and once more later
		got, _ := b.GetOrder(o.ID)
		if w.taken() != 1 || got.Status != "PAID" {
			t.Fatalf("stopped after %d writes: %s after %d payments", cut, got.Status, w.taken())
		}
		if c.left.Load() >= 0 {
			return
		}
	}
}

// The process stops after storing a payment and before the switch receives it. The order must not be
// paid again while the call could still arrive, and must not wait for ever.
func TestAPaymentThatNeverReachedTheSwitchFreesItsOrderAfterTheGrace(t *testing.T) {
	w, st, ctx := newStateWorld(t), app.NewMemoryOrderStore(), context.Background()
	live := w.url
	w.url = "http://127.0.0.1:1"
	a, m, in := w.psp(t, st), app.Merchant{ID: "m1", Name: "Shop", VPA: "shop@beta"}, app.Input{From: "alice@alpha", PIN: "1234"}
	o, err := a.CreateOrder(m, app.OrderInput{OrderID: "R1", Amount: "10", TTL: 3600})
	if err != nil {
		t.Fatal(err)
	}
	a.CheckoutPay(ctx, o.ID, in)
	w.url = live
	b := w.psp(t, st)
	b.GatewayTick(ctx)
	if _, err := b.CheckoutPay(ctx, o.ID, in); err == nil || w.taken() != 0 {
		t.Fatalf("paid again while the first call could still arrive: %v", err)
	}
	w.clk.add(3 * time.Minute)
	b.GatewayTick(ctx)
	if got, err := b.CheckoutPay(ctx, o.ID, in); err != nil || got.Status != "PAID" || w.taken() != 1 {
		t.Fatalf("after the grace: %+v %v, %d payments", got, err, w.taken())
	}
}

func TestADeviceLockAndAnOperatorsNoticeSurviveARestart(t *testing.T) {
	w, st := newStateWorld(t), app.NewMemoryOrderStore()
	serve := func() *httptest.Server {
		srv := httptest.NewServer(w.psp(t, st).Handler())
		t.Cleanup(srv.Close)
		return srv
	}
	srv, p := serve(), newPhone(true)
	if c, b := bind(t, srv, p, ""); c != 200 {
		t.Fatalf("bind: %d %s", c, b)
	}
	req, _ := http.NewRequest("POST", srv.URL+"/gw/ops/status", strings.NewReader(`{"part":"payments","state":"degraded","message":"A bank is slow."}`))
	req.Header.Set("Authorization", "Bearer ops")
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != 200 {
		t.Fatalf("notice: %v %v", r, err)
	}

	srv = serve()
	const body = `{"from":"alice@alpha","to":"bob@beta","amount":"10","pin":"1234"}`
	if c, b := post(t, srv, "/api/payments", body, ""); c == 200 || w.taken() != 0 {
		t.Fatalf("after a restart a locked address paid without its device: %d %s", c, b)
	}
	if c, b := post(t, srv, "/api/payments", body, p.proof(t, srv)); c != 200 {
		t.Fatalf("with its device: %d %s", c, b)
	}
	if s := fmt.Sprint(w.psp(t, st).Status()); !strings.Contains(s, "A bank is slow.") {
		t.Fatalf("the notice is gone: %s", s)
	}
}

func TestTheStatusPageSaysWhenNothingCanBeSaved(t *testing.T) {
	w, st := newStateWorld(t), app.NewMemoryOrderStore()
	st.Fail = errors.New("down")
	a := app.New(app.Config{ID: "psp-test", Gateway: app.GatewayConfig{Store: st}}, openupiv1connect.NewSwitchServiceClient(http.DefaultClient, w.url), nil)
	if s := a.Status(); s["state"] != "outage" {
		t.Fatalf("%v", s)
	}
}

// One shop that answers slowly must not hold up another's webhooks.
func TestASlowShopDoesNotDelayTheOthers(t *testing.T) {
	w := newStateWorld(t)
	release := make(chan struct{})
	var slow, fast atomic.Int32
	slowSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { slow.Add(1); <-release }))
	fastSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { fast.Add(1) }))
	t.Cleanup(slowSrv.Close)
	t.Cleanup(fastSrv.Close)
	t.Cleanup(func() { close(release) }) // runs first
	ms := []app.Merchant{{ID: "slow", Name: "Slow", VPA: "slow@beta", KeySHA256: strings.Repeat("1", 64), WebhookURL: slowSrv.URL, WebhookSecret: "s"},
		{ID: "fast", Name: "Fast", VPA: "fast@beta", KeySHA256: strings.Repeat("2", 64), WebhookURL: fastSrv.URL, WebhookSecret: "s"}}
	a := app.New(app.Config{ID: "psp-test", Cell: 1, Timeout: time.Second, Gateway: app.GatewayConfig{Merchants: ms}},
		openupiv1connect.NewSwitchServiceClient(http.DefaultClient, w.url), nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.RunGateway(ctx, 50*time.Millisecond); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	const each = 100
	for i := range each {
		for _, m := range ms {
			o, err := a.CreateOrder(m, app.OrderInput{OrderID: fmt.Sprint("o", i), Amount: "1"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.CheckoutPay(ctx, o.ID, app.Input{From: "alice@alpha", PIN: "1234"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for end := time.Now().Add(4 * time.Second); fast.Load() < each; time.Sleep(5 * time.Millisecond) { // the slow shop's calls time out only after 5 s
		if time.Now().After(end) {
			t.Fatalf("the fast shop has %d of %d webhooks while the slow one holds %d", fast.Load(), each, slow.Load())
		}
	}
	if n := slow.Load(); n > 8 {
		t.Fatalf("%d calls at once to one receiver", n)
	}
}

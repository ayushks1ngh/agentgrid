package e2e

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/ayushks1ngh/npci/api/connectsign"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/trace"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/switch/cellrouter"
	"github.com/ayushks1ngh/npci/switch/connectx"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

// One payment, PSP -> router -> switch -> both banks, over real HTTP: every
// hop must land in the same trace, each server span must be the child of the
// client span that called it, and the transaction id must be findable.
func TestOnePaymentIsOneTrace(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	mem := &trace.Memory{}
	tr := func(name string) *trace.Tracer { return trace.New(name, mem, 1) }
	opt := connect.WithInterceptors(connectsign.TraceHeader())

	serveBank := func(svc *bank.Service, name string) string {
		mux := http.NewServeMux()
		mux.Handle(openupiv1connect.NewBankServiceHandler(bank.Handler(svc), opt))
		s := httptest.NewServer(tr(name).Handler(mux))
		t.Cleanup(s.Close)
		return s.URL
	}
	aURL, bURL := serveBank(w.bankA, "bank-a"), serveBank(w.bankB, "bank-b")

	swTr := tr("switch")
	store := memstore.New()
	banks := directory.NewBanks()
	banks.Register("bank-a", connectx.NewBankClient(&http.Client{Transport: swTr.Transport(nil)}, aURL))
	banks.Register("bank-b", connectx.NewBankClient(&http.Client{Transport: swTr.Transport(nil)}, bURL))
	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"})
	vpas.Register("bob@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob"})
	o := orchestrator.New(orchestrator.Config{ParticipantID: "switch-7", Cell: cell, LegTimeout: 2 * time.Second},
		vpas, banks, directory.Limits{MaxPerTxn: 200_000}, store, nil)
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(connectx.SwitchHandler(o, slog.New(slog.NewTextHandler(io.Discard, nil))), opt))
	sw := httptest.NewServer(swTr.Handler(mux))
	t.Cleanup(sw.Close)

	rTr := tr("router")
	router, err := cellrouter.New(map[txnid.Cell]string{cell: sw.URL}, rTr.Transport(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	rs := httptest.NewServer(rTr.Handler(router))
	t.Cleanup(rs.Close)

	pspTr := tr("psp")
	client := openupiv1connect.NewSwitchServiceClient(&http.Client{Transport: pspTr.Transport(nil)}, rs.URL)
	id := w.newTxn()
	ctx, root := pspTr.Start(context.Background(), "pay", trace.Internal)
	req := payReq(id, "m1", "alice@alpha", "bob@beta", 5_000, pin)
	resp, err := client.Pay(ctx, connect.NewRequest(req))
	root.End()
	if err != nil || resp.Msg.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("%v %v", resp, err)
	}

	spans := mem.Spans()
	byID := map[trace.SpanID]trace.SpanData{}
	for _, s := range spans {
		byID[s.Context.Span] = s
		if s.Context.Trace != root.Context().Trace {
			t.Fatalf("span %s/%s is outside the payment's trace", s.Service, s.Name)
		}
	}
	// Servers: router, switch, bank-a (hold + capture), bank-b (credit). Each
	// server span's parent must be a client span of the previous hop.
	servers := map[string]int{}
	for _, s := range spans {
		if s.Kind != trace.Server {
			continue
		}
		servers[s.Service]++
		p, ok := byID[s.Parent]
		if !ok || p.Kind != trace.Client {
			t.Fatalf("server span %s/%s has no client-span parent", s.Service, s.Name)
		}
	}
	if servers["router"] != 1 || servers["switch"] != 1 || servers["bank-a"] < 1 || servers["bank-b"] < 1 {
		t.Fatalf("hops seen: %v", servers)
	}
	found := false
	for _, s := range spans {
		if s.Service == "switch" && s.Kind == trace.Server && s.Attrs["txn_id"] == id.String() {
			found = true
		}
	}
	if !found {
		t.Fatal("the switch span does not carry the txn_id")
	}

	// The events the payment wrote reach a consumer (the back office) with the
	// trace they came from, so its processing is a span of the same trace,
	// parented on a span the switch recorded.
	bus := eventbus.NewMemory()
	if _, err := (&orchestrator.Relay{Outbox: store, Bus: bus}).Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	boTr := tr("backoffice")
	handled := 0
	h := eventbus.Traced(boTr, "txn.events reconciliation", func(context.Context, eventbus.Message) error { handled++; return nil })
	for _, m := range bus.Messages(eventbus.TopicTxnEvents) {
		if err := h(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	if handled == 0 {
		t.Fatal("no events were relayed")
	}
	consumed := 0
	for _, s := range mem.Spans() {
		if s.Service != "backoffice" {
			continue
		}
		consumed++
		p, ok := byID[s.Parent]
		if s.Context.Trace != root.Context().Trace || !ok || p.Service != "switch" {
			t.Fatalf("consumer span is not in the payment's trace under a switch span: %+v (parent %+v)", s, p)
		}
	}
	if consumed != handled {
		t.Fatalf("%d consumer spans for %d events", consumed, handled)
	}
}

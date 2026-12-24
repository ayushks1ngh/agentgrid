package e2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/bank/ledger"
	"github.com/ayushks1ngh/npci/core/audit"
	"github.com/ayushks1ngh/npci/switch/connectx"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"google.golang.org/protobuf/proto"
)

// netWorld is the same network as world, but over real HTTP: a PSP client
// calls the switch, and the switch calls both banks through ConnectRPC.
func netWorld(t *testing.T, profileB bank.Profile) (openupiv1connect.SwitchServiceClient, *ledger.Ledger, *ledger.Ledger, *world) {
	t.Helper()
	w := newWorld(t, bank.Profile{}, profileB) // reuse ids, ledgers and helpers
	serve := func(svc *bank.Service) string {
		mux := http.NewServeMux()
		mux.Handle(openupiv1connect.NewBankServiceHandler(bank.Handler(svc)))
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)
		return s.URL
	}
	banks := directory.NewBanks()
	banks.Register("bank-a", connectx.NewBankClient(http.DefaultClient, serve(w.bankA)))
	banks.Register("bank-b", connectx.NewBankClient(http.DefaultClient, serve(w.bankB)))
	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"})
	vpas.Register("bob@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob"})
	o := orchestrator.New(orchestrator.Config{ParticipantID: "switch-1", Cell: cell, LegTimeout: 200 * time.Millisecond},
		vpas, banks, directory.Limits{MaxPerTxn: 200_000}, memstore.New(), nil)

	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(connectx.SwitchHandler(o, slog.New(slog.NewTextHandler(io.Discard, nil)))))
	sw := httptest.NewServer(mux)
	t.Cleanup(sw.Close)
	return openupiv1connect.NewSwitchServiceClient(http.DefaultClient, sw.URL), w.bankA.Ledger(), w.bankB.Ledger(), w
}

func TestOverTheWire(t *testing.T) {
	client, la, lb, w := netWorld(t, bank.Profile{})
	id := w.newTxn()
	req := connect.NewRequest(payReq(id, "m1", "alice@alpha", "bob@beta", 40_000, pin))

	resp, err := client.Pay(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.State != openupiv1.TxnState_TXN_STATE_SUCCESS || resp.Msg.Code != ok {
		t.Fatalf("got %s/%s", resp.Msg.State, resp.Msg.Code)
	}
	if a, _, _ := la.Balance("acct-alice"); a != 60_000 {
		t.Fatalf("alice %d", a)
	}
	if b, _, _ := lb.Balance("acct-bob"); b != 45_000 {
		t.Fatalf("bob %d", b)
	}

	// A retry over the wire is answered from the stored result.
	again, err := client.Pay(context.Background(), connect.NewRequest(payReq(id, "m1", "alice@alpha", "bob@beta", 40_000, pin)))
	if err != nil || again.Msg.State != resp.Msg.State {
		t.Fatalf("retry: %v %v", again, err)
	}
	if a, _, _ := la.Balance("acct-alice"); a != 60_000 {
		t.Fatalf("retry moved money again: alice %d", a)
	}

	st, err := client.GetTxnStatus(context.Background(), connect.NewRequest(&openupiv1.GetTxnStatusRequest{Header: resp.Msg.Header}))
	if err != nil || st.Msg.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("status: %v %v", st, err)
	}
}

func TestOverTheWireLostReply(t *testing.T) {
	client, _, lb, w := netWorld(t, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropAfter}})
	resp, err := client.Pay(context.Background(), connect.NewRequest(payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 1_000, pin)))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.State != openupiv1.TxnState_TXN_STATE_DEEMED {
		t.Fatalf("got %s, want DEEMED", resp.Msg.State)
	}
	if b, _, _ := lb.Balance("acct-bob"); b != 6_000 {
		t.Fatalf("the credit was posted despite the lost reply: bob %d", b)
	}
}

func TestOverTheWireErrors(t *testing.T) {
	client, _, _, w := netWorld(t, bank.Profile{})
	bad := payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 100, pin)
	bad.Header.TxnId = "nope"
	_, err := client.Pay(context.Background(), connect.NewRequest(bad))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("got %v, want InvalidArgument", err)
	}
	_, err = client.GetTxnStatus(context.Background(), connect.NewRequest(&openupiv1.GetTxnStatusRequest{
		Header: &openupiv1.Header{TxnId: w.newTxn().String(), MsgId: "s1"}}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("got %v, want NotFound", err)
	}
}

// Every message in and out of the switch lands in the audit ledger, as a digest.
func TestAuditLedgerRecordsEveryMessage(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	mem := audit.NewMemory()
	led := audit.New(mem, nil)

	serve := func(svc *bank.Service) string {
		mux := http.NewServeMux()
		mux.Handle(openupiv1connect.NewBankServiceHandler(bank.Handler(svc)))
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)
		return s.URL
	}
	banks := directory.NewBanks()
	banks.Register("bank-a", connectx.NewBankClient(http.DefaultClient, serve(w.bankA), connect.WithInterceptors(connectx.AuditClient(led, "bank-a"))))
	banks.Register("bank-b", connectx.NewBankClient(http.DefaultClient, serve(w.bankB), connect.WithInterceptors(connectx.AuditClient(led, "bank-b"))))
	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"})
	vpas.Register("bob@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob"})
	o := orchestrator.New(orchestrator.Config{ParticipantID: "switch-1", Cell: cell, LegTimeout: 200 * time.Millisecond},
		vpas, banks, directory.Limits{}, memstore.New(), nil)
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(connectx.SwitchHandler(o, slog.New(slog.NewTextHandler(io.Discard, nil))),
		connect.WithInterceptors(connectx.AuditServer(led))))
	sw := httptest.NewServer(mux)
	t.Cleanup(sw.Close)
	client := openupiv1connect.NewSwitchServiceClient(http.DefaultClient, sw.URL)

	id := w.newTxn()
	req := payReq(id, "m1", "alice@alpha", "bob@beta", 5_000, pin)
	if _, err := client.Pay(context.Background(), connect.NewRequest(req)); err != nil {
		t.Fatal(err)
	}

	recs, _ := mem.Range(context.Background(), 0, 0)
	// Pay in and out, plus request and response for ValAdd, Debit, Credit, Capture.
	if len(recs) != 10 {
		t.Fatalf("%d records: %+v", len(recs), recs)
	}
	if err := led.VerifyAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := recs[0]
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if first.Direction != audit.In || first.Procedure != "/openupi.v1.SwitchService/Pay" || first.Kind != "request" ||
		first.TxnID != id.String() || first.MsgID != "m1" || first.Peer != "psp-alpha" || first.Digest != audit.Digest(b) {
		t.Fatalf("%+v", first)
	}
	last := recs[9]
	if last.Direction != audit.Out || last.Kind != "response" || last.Code != "RESPONSE_CODE_OK" {
		t.Fatalf("%+v", last)
	}
	procs := map[string]int{}
	for _, r := range recs {
		procs[r.Procedure]++
		// The PIN is four digits, so it can occur by chance inside a hex hash or id; look only at the fields that are not hex.
		blob := fmt.Sprintf("%s %s %s %s %s %s", r.Direction, r.Peer, r.Procedure, r.MsgID, r.Kind, r.Code)
		if strings.Contains(blob, pin) || strings.Contains(blob, "alice@alpha") || strings.Contains(blob, "Alice") ||
			strings.Contains(fmt.Sprintf("%+v", r), "alice@alpha") {
			t.Fatalf("a record contains message content: %s", blob)
		}
	}
	for _, p := range []string{"ValAdd", "Debit", "Credit", "Capture"} {
		if procs["/openupi.v1.BankService/"+p] != 2 {
			t.Fatalf("%s: %v", p, procs)
		}
	}
}

// If the ledger cannot be written, the payment is refused, not processed unrecorded.
func TestPaymentIsRefusedWhenTheAuditLedgerIsDown(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	led := audit.New(brokenStore{}, nil)
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(connectx.SwitchHandler(w.orch, slog.New(slog.NewTextHandler(io.Discard, nil))),
		connect.WithInterceptors(connectx.AuditServer(led))))
	sw := httptest.NewServer(mux)
	t.Cleanup(sw.Close)
	client := openupiv1connect.NewSwitchServiceClient(http.DefaultClient, sw.URL)

	_, err := client.Pay(context.Background(), connect.NewRequest(payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 5_000, pin)))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("got %v", err)
	}
	w.expectBalances(100_000, 0, 5_000) // nothing moved
}

type brokenStore struct{}

func (brokenStore) Append(context.Context, audit.Record) error { return errors.New("disk full") }
func (brokenStore) Last(context.Context) (audit.Record, bool, error) {
	return audit.Record{}, false, nil
}
func (brokenStore) Range(context.Context, uint64, uint64) ([]audit.Record, error) { return nil, nil }

// A request that cannot be a payment is the sender's bug: it is refused as an
// invalid argument before anything is stored, so no transaction, no hold and no
// audit row is left behind, and the same id is still free for a correct request.
func TestAMalformedOrOversizedPaymentIsRefusedAndLeavesNothing(t *testing.T) {
	client, _, _, w := netWorld(t, bank.Profile{})
	big := strings.Repeat("x", 300)
	cases := map[string]func(*openupiv1.PayRequest){
		"no amount":         func(r *openupiv1.PayRequest) { r.Amount = nil },
		"absurdly large":    func(r *openupiv1.PayRequest) { r.Amount.MinorUnits = 1<<62 - 1 },
		"another currency":  func(r *openupiv1.PayRequest) { r.Amount.Currency = "USD" },
		"no currency":       func(r *openupiv1.PayRequest) { r.Amount.Currency = "" },
		"a long payer":      func(r *openupiv1.PayRequest) { r.PayerVpa = big + "@alpha" },
		"a long payee":      func(r *openupiv1.PayRequest) { r.PayeeVpa = big + "@beta" },
		"a long note":       func(r *openupiv1.PayRequest) { r.Note = big },
		"a long message id": func(r *openupiv1.PayRequest) { r.Header.MsgId = strings.Repeat("m", 65) },
		"a long pin block":  func(r *openupiv1.PayRequest) { r.EncryptedPinBlock = make([]byte, 600) },
	}
	for name, edit := range cases {
		id := w.newTxn()
		req := payReq(id, "m1", "alice@alpha", "bob@beta", 100, pin)
		edit(req)
		_, err := client.Pay(context.Background(), connect.NewRequest(req))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: got %v, want InvalidArgument", name, err)
			continue
		}
		if _, err := w.orch.GetTxnStatus(context.Background(), &openupiv1.GetTxnStatusRequest{Header: &openupiv1.Header{TxnId: id.String(), MsgId: "s1"}}); !errors.Is(err, orchestrator.ErrNotFound) {
			t.Errorf("%s: a refused request left a transaction behind: %v", name, err)
		}
	}
	if a, held, _ := w.balances(); a != 100_000 || held != 0 {
		t.Fatalf("a refused request moved money: balance %d, held %d", a, held)
	}
	// A correct payment still goes through.
	id := w.newTxn()
	if resp, err := client.Pay(context.Background(), connect.NewRequest(payReq(id, "m1", "alice@alpha", "bob@beta", 100, pin))); err != nil || resp.Msg.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("a correct payment: %+v %v", resp, err)
	}
}

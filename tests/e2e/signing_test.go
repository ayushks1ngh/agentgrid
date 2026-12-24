package e2e

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/ayushks1ngh/npci/api/connectsign"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/core/sign"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/switch/cellrouter"
	"github.com/ayushks1ngh/npci/switch/connectx"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"google.golang.org/protobuf/proto"
)

// signedNet is the network over real HTTP with every message signed: a PSP
// calls the switch (optionally through the cell router), and the switch calls
// two banks. Each party has its own key; the ring says who may call what.
type signedNet struct {
	t                  *testing.T
	w                  *world
	ring               *sign.Ring
	psp, sw, ba, bb    *sign.Signer
	swURL, routerURL   string
	bankAURL, bankBURL string
	pspClient          openupiv1connect.SwitchServiceClient
	rejects            []sign.Reason
}

func key(t *testing.T, id string) (*sign.Signer, sign.FileKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := sign.NewSigner(id+"-1", priv)
	return s, sign.FileKey{ID: id + "-1", PublicKey: base64.StdEncoding.EncodeToString(pub)}
}

func newSignedNet(t *testing.T, profileB bank.Profile) *signedNet {
	t.Helper()
	n := &signedNet{t: t, w: newWorld(t, bank.Profile{}, profileB)}
	var kp, ks, ka, kb sign.FileKey
	n.psp, kp = key(t, "psp-alpha")
	n.sw, ks = key(t, "switch-7")
	n.ba, ka = key(t, "bank-a")
	n.bb, kb = key(t, "bank-b")
	ring, err := sign.NewRing(sign.File{Participants: []sign.FileParticipant{
		{ID: "psp-alpha", Role: "psp", Allow: []string{"/openupi.v1.SwitchService/*"}, Keys: []sign.FileKey{kp}},
		{ID: "switch-7", Role: "switch", Allow: []string{"/openupi.v1.BankService/*", "/openupi.v1.PspCallbackService/*"}, Keys: []sign.FileKey{ks}},
		{ID: "bank-a", Role: "bank", Keys: []sign.FileKey{ka}},
		{ID: "bank-b", Role: "bank", Keys: []sign.FileKey{kb}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	n.ring = ring
	onReject := func(_ *http.Request, r sign.Reason) { n.rejects = append(n.rejects, r) }

	serveBank := func(svc *bank.Service, s *sign.Signer) string {
		mux := http.NewServeMux()
		mux.Handle(openupiv1connect.NewBankServiceHandler(bank.Handler(svc), connect.WithInterceptors(connectsign.BindParticipant())))
		srv := httptest.NewServer((&sign.Server{Ring: ring, Signer: s, OnReject: onReject}).Middleware(mux))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	n.bankAURL = serveBank(n.w.bankA, n.ba)
	n.bankBURL = serveBank(n.w.bankB, n.bb)
	bankBURL := n.bankBURL

	toBank := func(peer string) *http.Client {
		return &http.Client{Transport: &sign.Transport{Signer: n.sw, Ring: ring, ExpectPeer: peer}}
	}
	banks := directory.NewBanks()
	banks.Register("bank-a", connectx.NewBankClient(toBank("bank-a"), n.bankAURL))
	banks.Register("bank-b", connectx.NewBankClient(toBank("bank-b"), bankBURL))
	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"})
	vpas.Register("bob@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob"})
	o := orchestrator.New(orchestrator.Config{ParticipantID: "switch-7", Cell: cell, LegTimeout: 300 * time.Millisecond},
		vpas, banks, directory.Limits{MaxPerTxn: 200_000}, memstore.New(), nil)

	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(
		connectx.SwitchHandler(o, slog.New(slog.NewTextHandler(io.Discard, nil))),
		connect.WithInterceptors(connectsign.BindParticipant())))
	sw := httptest.NewServer((&sign.Server{Ring: ring, Signer: n.sw, OnReject: onReject}).Middleware(mux))
	t.Cleanup(sw.Close)
	n.swURL = sw.URL

	// The cell router forwards bytes and headers; it holds no key.
	router, err := cellrouter.New(map[txnid.Cell]string{cell: sw.URL}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rs := httptest.NewServer(router)
	t.Cleanup(rs.Close)
	n.routerURL = rs.URL

	n.pspClient = n.client(n.psp, n.swURL)
	return n
}

func (n *signedNet) client(s *sign.Signer, url string) openupiv1connect.SwitchServiceClient {
	return openupiv1connect.NewSwitchServiceClient(&http.Client{Transport: &sign.Transport{Signer: s, Ring: n.ring, ExpectRole: "switch"}}, url)
}

func (n *signedNet) pay(c openupiv1connect.SwitchServiceClient, id txnid.ID, participant string) (*connect.Response[openupiv1.PayResponse], error) {
	req := payReq(id, "m1", "alice@alpha", "bob@beta", 5_000, pin)
	req.Header.ParticipantId = participant
	return c.Pay(context.Background(), connect.NewRequest(req))
}

func TestSignedPaymentEndToEnd(t *testing.T) {
	n := newSignedNet(t, bank.Profile{})
	resp, err := n.pay(n.pspClient, n.w.newTxn(), "psp-alpha")
	if err != nil || resp.Msg.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("%v %v", resp, err)
	}
	if a, _, _ := n.w.bankA.Ledger().Balance("acct-alice"); a != 95_000 {
		t.Fatalf("alice %d", a)
	}
	if len(n.rejects) != 0 {
		t.Fatalf("a correctly signed payment was refused somewhere: %v", n.rejects)
	}
}

func TestSignedPaymentThroughTheRouter(t *testing.T) {
	n := newSignedNet(t, bank.Profile{})
	c := n.client(n.psp, n.routerURL)
	id := n.w.newTxn()
	resp, err := n.pay(c, id, "psp-alpha")
	if err != nil || resp.Msg.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("through the router: %v %v", resp, err)
	}
	// Status, and a retry, also pass through and verify.
	st, err := c.GetTxnStatus(context.Background(), connect.NewRequest(&openupiv1.GetTxnStatusRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", TxnId: id.String(), MsgId: "s1", ParticipantId: "psp-alpha"}}))
	if err != nil || st.Msg.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("status through the router: %v %v", st, err)
	}
	// An error answer from the cell (an unknown transaction) still verifies end to end.
	_, err = c.GetTxnStatus(context.Background(), connect.NewRequest(&openupiv1.GetTxnStatusRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", TxnId: n.w.newTxn().String(), MsgId: "s2", ParticipantId: "psp-alpha"}}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("an error reply through the router must still verify: %v", err)
	}
	if len(n.rejects) != 0 {
		t.Fatalf("%v", n.rejects)
	}
}

func TestSigningRefusals(t *testing.T) {
	n := newSignedNet(t, bank.Profile{})
	id := n.w.newTxn()

	// Unsigned: a client with no transport.
	plain := openupiv1connect.NewSwitchServiceClient(http.DefaultClient, n.swURL)
	if _, err := n.pay(plain, id, "psp-alpha"); err == nil {
		t.Fatal("an unsigned payment was accepted")
	}
	// A correctly signed message that claims to be another participant.
	if _, err := n.pay(n.pspClient, id, "psp-beta"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("claiming another participant: %v", err)
	}
	// A bank's key may call nothing, and a PSP's key cannot call a bank.
	if _, err := n.pay(n.client(n.ba, n.swURL), id, "bank-a"); err == nil {
		t.Fatal("a bank called the switch")
	}
	bankClient := openupiv1connect.NewBankServiceClient(&http.Client{Transport: &sign.Transport{Signer: n.psp, Ring: n.ring}}, n.bankAURL)
	if _, err := bankClient.Debit(context.Background(), connect.NewRequest(&openupiv1.DebitRequest{
		Header: &openupiv1.Header{TxnId: id.String(), MsgId: "d", ParticipantId: "psp-alpha"}})); err == nil {
		t.Fatal("a PSP debited an account directly")
	}
	// None of that moved money.
	if a, _, _ := n.w.bankA.Ledger().Balance("acct-alice"); a != 100_000 {
		t.Fatalf("alice %d", a)
	}
}

// forger sits in front of a bank and replaces the reply to one procedure with
// a forged one that carries no valid signature. With forward, the real bank
// first acts on the request (so the bank's truth and the forged reply disagree);
// without it the request never reaches the bank. forged nil means a bare error
// status; otherwise a well-formed 200 with that message, which is the kind a
// switch would believe if it did not verify.
func forger(t *testing.T, realURL, procedure string, forward bool, forged proto.Message) string {
	t.Helper()
	target, _ := url.Parse(realURL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, procedure) {
			proxy.ServeHTTP(w, r)
			return
		}
		if forward {
			proxy.ServeHTTP(httptest.NewRecorder(), r)
		} else {
			io.Copy(io.Discard, r.Body)
		}
		if forged == nil {
			w.WriteHeader(http.StatusPreconditionFailed)
			w.Write([]byte(`{"code":"failed_precondition","message":"insufficient funds"}`))
			return
		}
		b, _ := proto.Marshal(forged)
		w.Header().Set("Content-Type", "application/proto")
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (n *signedNet) orchestratorVia(bankB string) *orchestrator.Orchestrator {
	toBank := func(peer string) *http.Client {
		return &http.Client{Transport: &sign.Transport{Signer: n.sw, Ring: n.ring, ExpectPeer: peer}}
	}
	banks := directory.NewBanks()
	banks.Register("bank-a", connectx.NewBankClient(toBank("bank-a"), n.bankAURL))
	banks.Register("bank-b", connectx.NewBankClient(toBank("bank-b"), bankB))
	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"})
	vpas.Register("bob@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob"})
	return orchestrator.New(orchestrator.Config{ParticipantID: "switch-7", Cell: cell, LegTimeout: 300 * time.Millisecond},
		vpas, banks, directory.Limits{MaxPerTxn: 200_000}, memstore.New(), nil)
}

// The invariant that matters most: a bank reply that cannot be verified is a
// lost reply. Two forgeries a switch would act on if it believed them:
//   - the bank did not credit, the forgery says "credited": believed, the
//     payer would be debited for money the payee never got;
//   - the bank did credit, the forgery says "declined": believed, the payer's
//     hold would be released and the payee would keep the credit (money made).
//
// With verification both end DEEMED, which recovery can resolve against the banks.
func TestForgedCreditRepliesAreDeemedNotBelieved(t *testing.T) {
	for name, tc := range map[string]struct {
		forward bool
		forged  proto.Message
		bobHas  int64
	}{
		"credited, said by a forger": {false, &openupiv1.CreditResponse{Header: &openupiv1.Header{ApiVersion: "v1"}, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}, 5_000},
		"declined, said by a forger": {true, &openupiv1.CreditResponse{Header: &openupiv1.Header{ApiVersion: "v1"}, Code: openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS}, 10_000},
		"a bare error status":        {true, nil, 10_000},
	} {
		n := newSignedNet(t, bank.Profile{})
		o := n.orchestratorVia(forger(t, n.bankBURL, "/Credit", tc.forward, tc.forged))
		resp, err := o.Pay(context.Background(), payReq(n.w.newTxn(), "m1", "alice@alpha", "bob@beta", 5_000, pin))
		if err != nil {
			t.Fatal(err)
		}
		if resp.State != openupiv1.TxnState_TXN_STATE_DEEMED {
			t.Errorf("%s: a forged reply decided the outcome: %s %s", name, resp.State, resp.Code)
		}
		if b, _, _ := n.w.bankB.Ledger().Balance("acct-bob"); b != tc.bobHas {
			t.Errorf("%s: bob has %d, want %d", name, b, tc.bobHas)
		}
	}
}

// A forged "payee is valid" on the first leg is not believed either; no money
// has moved, so the payment may end declined, but nothing is left held and it
// never succeeds on the forgery.
func TestForgedValidationReplyLeavesNoMoneyHeld(t *testing.T) {
	n := newSignedNet(t, bank.Profile{})
	o := n.orchestratorVia(forger(t, n.bankBURL, "/ValAdd", false, &openupiv1.ValAddResponse{Header: &openupiv1.Header{ApiVersion: "v1"}, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, PayeeName: "Bob"}))
	resp, err := o.Pay(context.Background(), payReq(n.w.newTxn(), "m1", "alice@alpha", "bob@beta", 5_000, pin))
	if err != nil {
		t.Fatal(err)
	}
	if resp.State == openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatal("a payment succeeded on a forged validation")
	}
	if a, held, _ := n.w.bankA.Ledger().Balance("acct-alice"); a != 100_000 || held != 0 {
		t.Fatalf("alice %d held %d", a, held)
	}
}

func TestStaleReplayIsRefusedAtTheBank(t *testing.T) {
	n := newSignedNet(t, bank.Profile{})
	// The attacker replays a switch-signed Debit captured long ago.
	body := []byte("captured")
	req, _ := http.NewRequest("POST", n.bankAURL+"/openupi.v1.BankService/Debit", strings.NewReader(string(body)))
	n.sw.SignRequest(req.Header, "POST", "/openupi.v1.BankService/Debit", body, time.Now().Add(-time.Hour))
	req.Header.Set("Content-Type", "application/proto")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 401 {
		t.Fatalf("%v %v", resp, err)
	}
	if n.rejects[len(n.rejects)-1] != sign.Stale {
		t.Fatalf("%v", n.rejects)
	}
}

// capture records the signed request that goes out, after signing.
type capture struct {
	base http.RoundTripper
	req  *http.Request
	body []byte
}

func (c *capture) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(strings.NewReader(string(b)))
	c.req, c.body = r.Clone(context.Background()), b
	return c.base.RoundTrip(r)
}

func (c *capture) replay(t *testing.T, url, path string, body []byte) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", url+path, strings.NewReader(string(body)))
	for _, h := range []string{sign.HeaderKey, sign.HeaderTime, sign.HeaderSig, "Content-Type"} {
		req.Header.Set(h, c.req.Header.Get(h))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// A signed request captured on the wire and sent again inside the five-minute
// window is accepted (the signature is valid; there is no replay cache, because
// one would refuse a client's own same-second retry and a lost reply must stay
// DEEMED, never failed). What makes the replay harmless is that the payment is
// idempotent on txnId and msgId: it returns the stored answer and moves no money.
// A captured request cannot be bent into anything else: another procedure or a
// changed body fails the signature.
func TestAReplayedSignedPaymentMovesNoMoneyAndCannotBeBent(t *testing.T) {
	n := newSignedNet(t, bank.Profile{})
	cap := &capture{base: http.DefaultTransport}
	c := openupiv1connect.NewSwitchServiceClient(&http.Client{Transport: &sign.Transport{Signer: n.psp, Ring: n.ring, ExpectRole: "switch", Base: cap}}, n.swURL)
	id := n.w.newTxn()
	first, err := n.pay(c, id, "psp-alpha")
	if err != nil || first.Msg.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("%v %v", first, err)
	}
	const pay = "/openupi.v1.SwitchService/Pay"

	for i := 0; i < 3; i++ {
		code, out := cap.replay(t, n.swURL, pay, cap.body)
		if code != 200 {
			t.Fatalf("replay %d: %d %s", i, code, out)
		}
		var got openupiv1.PayResponse
		if err := proto.Unmarshal(out, &got); err != nil || got.State != openupiv1.TxnState_TXN_STATE_SUCCESS || got.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK || got.Header.TxnId != id.String() {
			t.Fatalf("replay %d must return the stored answer for the same payment: %+v %v", i, &got, err)
		}
	}
	if a, held, b := n.w.balances(); a != 95_000 || held != 0 || b != 10_000 {
		t.Fatalf("replays moved money: alice %d held %d bob %d", a, held, b)
	}

	if code, _ := cap.replay(t, n.swURL, "/openupi.v1.SwitchService/GetTxnStatus", cap.body); code != 401 {
		t.Errorf("the same signature on another procedure: got %d, want 401", code)
	}
	bent := append([]byte(nil), cap.body...)
	bent[len(bent)-1] ^= 1
	if code, _ := cap.replay(t, n.swURL, pay, bent); code != 401 {
		t.Errorf("a changed body under the same signature: got %d, want 401", code)
	}
	if n.rejects[len(n.rejects)-1] != sign.BadSig {
		t.Errorf("rejects %v, want the last to be a bad signature", n.rejects)
	}
}

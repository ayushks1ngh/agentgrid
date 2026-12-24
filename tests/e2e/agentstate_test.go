package e2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/psp/app"
)

// An agent's money rules must hold across a restart or a takeover (ADR-109): the same request twice
// is one payment, a replayed one is refused, a spent token stays spent.

// stopping refuses every write after the first `left`, which to the store is a crash at that point.
type stopping struct {
	*app.MemoryOrderStore
	left atomic.Int64
}

func (s *stopping) ok() error {
	if s.left.Add(-1) < 0 {
		return errors.New("stopped")
	}
	return nil
}
func (s *stopping) Save(ctx context.Context, r app.OrderRecord) error {
	if err := s.ok(); err != nil {
		return err
	}
	return s.MemoryOrderStore.Save(ctx, r)
}
func (s *stopping) SaveDoc(ctx context.Context, kind, id string, doc []byte) error {
	return s.SaveDocUntil(ctx, kind, id, doc, time.Time{})
}
func (s *stopping) SaveDocUntil(ctx context.Context, kind, id string, doc []byte, until time.Time) error {
	if err := s.ok(); err != nil {
		return err
	}
	return s.MemoryOrderStore.SaveDocUntil(ctx, kind, id, doc, until)
}

type agentWorld struct {
	sw   openupiv1connect.SwitchServiceClient
	w    *world
	st   *app.MemoryOrderStore
	id   string
	priv ed25519.PrivateKey
}

func (g *agentWorld) serve(t *testing.T, st app.OrderStore) (*app.App, *httptest.Server) {
	t.Helper()
	shop := app.Merchant{ID: "shop-1", Name: "Bob Stores", VPA: "bob@beta", KeySHA256: strings.Repeat("a", 64)}
	a := app.New(app.Config{ID: "psp-alpha", Cell: uint(cell), Timeout: 2 * time.Second,
		Gateway: app.GatewayConfig{Store: st, Merchants: []app.Merchant{shop}, PublicURL: "https://pay.example"}}, g.sw, nil)
	if err := a.LoadOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	return a, srv
}

func newAgentWorld(t *testing.T) *agentWorld {
	t.Helper()
	t.Setenv("AGENT_RECORD_KEY", base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	sw, w := liteNet(t)
	g := &agentWorld{sw: sw, w: w, st: app.NewMemoryOrderStore()}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	g.priv = priv
	a, _ := g.serve(t, g.st)
	v, err := a.RegisterAgent(context.Background(), app.AgentSetup{Payer: "alice@alpha", Name: "Buyer", PublicKey: base64.RawURLEncoding.EncodeToString(pub),
		Amount: "200", PerPayment: "50", Days: 7, Payees: []string{"bob@beta"}, PIN: pin})
	if err != nil {
		t.Fatal(err)
	}
	g.id = v.ID
	return g
}

func (g *agentWorld) signed(t *testing.T, srv *httptest.Server, path, nonce string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	ts := time.Now().Unix()
	req, _ := http.NewRequest("POST", srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Agent-Id", g.id)
	req.Header.Set("Agent-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("Agent-Nonce", nonce)
	req.Header.Set("Agent-Signature", base64.RawURLEncoding.EncodeToString(ed25519.Sign(g.priv, []byte(app.AgentSigningString("POST", path, ts, nonce, b)))))
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(r.Body).Decode(&out)
	return r.StatusCode, out
}

const bobStart = 5_000 // what Bob has in newWorld

func (g *agentWorld) bobGot() int64 { _, _, bob := g.w.balances(); return bob - bobStart }

func TestAnAgentsPaymentIsMadeOnceWhereverThePSPStops(t *testing.T) {
	pay := map[string]string{"to": "bob@beta", "amount": "40.00", "idempotencyKey": "k1"}
	for cut := 0; ; cut++ {
		g := newAgentWorld(t)
		c := &stopping{MemoryOrderStore: g.st}
		c.left.Store(int64(cut))
		_, first := g.serve(t, c)
		g.signed(t, first, "/agent/v1/pay", "nonce-first-0000000", pay)

		_, next := g.serve(t, g.st)
		if cut > 0 { // the nonce was the first thing stored
			if code, out := g.signed(t, next, "/agent/v1/pay", "nonce-first-0000000", pay); code != 401 {
				t.Fatalf("stopped after %d writes: a replay was accepted: %d %v", cut, code, out)
			}
		}
		code, out := g.signed(t, next, "/agent/v1/pay", "nonce-second-000000", pay)
		if code != 200 || out["state"] != "SUCCESS" || g.bobGot() != 4_000 {
			t.Fatalf("stopped after %d writes: %d %v, Bob got %d", cut, code, out, g.bobGot())
		}
		if c.left.Load() >= 0 {
			if cut < 4 {
				t.Fatalf("only %d writes for a payment", cut)
			}
			return
		}
	}
}

func TestAnApprovalIsPaidOnceWhereverThePSPStops(t *testing.T) {
	ctx := context.Background()
	for cut := 0; ; cut++ {
		g := newAgentWorld(t)
		_, srv := g.serve(t, g.st)
		g.signed(t, srv, "/agent/v1/pay", "nonce-ask-000000000", map[string]string{"to": "bob@beta", "amount": "90.00", "idempotencyKey": "big"}) // above the cap: waits for Alice
		c := &stopping{MemoryOrderStore: g.st}
		c.left.Store(int64(cut))
		first, _ := g.serve(t, c)
		waiting := first.Approvals("alice@alpha")
		if len(waiting) != 1 || waiting[0].State != "PENDING" {
			t.Fatalf("the approval did not survive the restart: %+v", waiting)
		}
		first.DecideApproval(ctx, "alice@alpha", waiting[0].ID, true, pin)

		next, _ := g.serve(t, g.st)
		ap := next.Approvals("alice@alpha")[0]
		if ap.State == "PENDING" {
			if _, err := next.DecideApproval(ctx, "alice@alpha", ap.ID, true, pin); err != nil {
				t.Fatalf("stopped after %d writes: %v", cut, err)
			}
		}
		if ap = next.Approvals("alice@alpha")[0]; ap.State != "APPROVED" || g.bobGot() != 9_000 {
			t.Fatalf("stopped after %d writes: %+v, Bob got %d", cut, ap, g.bobGot())
		}
		if c.left.Load() >= 0 {
			return
		}
	}
}

func TestATokenIsSettledOnceWhereverThePSPStops(t *testing.T) {
	ctx := context.Background()
	req := app.X402V2Requirements{Scheme: "exact", Network: "upi:in", Amount: "3000", Asset: "INR", PayTo: "bob@beta"}
	for cut := 0; ; cut++ {
		g := newAgentWorld(t)
		a, srv := g.serve(t, g.st)
		_, out := g.signed(t, srv, "/agent/v1/x402/v2/authorize", "nonce-auth-00000000", map[string]any{"paymentRequired": map[string]any{"accepts": []any{req}}})
		var p app.X402V2Payload
		b, _ := json.Marshal(out["paymentPayload"])
		if json.Unmarshal(b, &p) != nil || p.Payload.Token == "" {
			t.Fatalf("no token: %v", out)
		}
		_ = a
		c := &stopping{MemoryOrderStore: g.st}
		c.left.Store(int64(cut))
		first, _ := g.serve(t, c)
		first.X402Settle(ctx, p, req)
		paid := g.bobGot()

		next, _ := g.serve(t, g.st)
		s := next.X402Settle(ctx, p, req)
		again := next.X402Settle(ctx, p, req)
		switch {
		case g.bobGot() > 3_000:
			t.Fatalf("stopped after %d writes: Bob got %d for one token", cut, g.bobGot())
		case s["success"] == true && (g.bobGot() != 3_000 || again["transaction"] != s["transaction"]):
			t.Fatalf("stopped after %d writes: %v then %v, Bob got %d", cut, s, again, g.bobGot())
		case s["success"] != true && (paid != 0 || g.bobGot() != 0): // the token was spent and nothing taken: the agent makes another
			t.Fatalf("stopped after %d writes: money moved but the shop was told %v", cut, s)
		}
		if c.left.Load() >= 0 {
			return
		}
	}
}

func TestAnAgentsEvidenceStillChecksOutAfterARestart(t *testing.T) {
	g := newAgentWorld(t)
	_, srv := g.serve(t, g.st)
	g.signed(t, srv, "/agent/v1/pay", "nonce-evidence-0000", map[string]string{"to": "bob@beta", "amount": "1.00", "idempotencyKey": "e"})
	a, _ := g.serve(t, g.st)
	ev, err := a.Evidence("alice@alpha", g.id)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(ev)
	var got struct {
		RecordKey string
		Consent   struct {
			Record    json.RawMessage
			Signature string
		}
		Requests []struct {
			Record    json.RawMessage
			Signature string
		}
	}
	if err := json.Unmarshal(b, &got); err != nil || len(got.Requests) != 1 {
		t.Fatalf("%v %s", err, b)
	}
	pub, _ := base64.RawURLEncoding.DecodeString(got.RecordKey)
	for _, r := range append(got.Requests, got.Consent) {
		sig, _ := base64.RawURLEncoding.DecodeString(r.Signature)
		if !ed25519.Verify(pub, r.Record, sig) {
			t.Fatalf("a sealed record no longer verifies: %s", r.Record)
		}
	}
}

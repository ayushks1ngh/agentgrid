package agentgrid

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
)

type agentVectors struct {
	Signing struct {
		Method, Path, Nonce, Body, String, Seed, PublicKey, Signature string
		Timestamp                                                     int64
	}
	PSPRecordKey string `json:"pspRecordKey"`
	Receipt      struct{ OK, Tampered Receipt }
	JWT          struct{ OK, Tampered, Sub string }
}

func loadAgentVectors(t *testing.T) agentVectors {
	raw, err := os.ReadFile("../conformance/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct{ Agent agentVectors }
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v.Agent
}

// The agent cases every SDK shares (ADR-099).
func TestTheSharedAgentVectors(t *testing.T) {
	v := loadAgentVectors(t)
	s := v.Signing
	if got := AgentSigningString(s.Method, s.Path, s.Timestamp, s.Nonce, []byte(s.Body)); got != s.String {
		t.Fatalf("signing string %q", got)
	}
	k, err := AgentKey(s.Seed)
	if err != nil || AgentPublicKey(k) != s.PublicKey || b64u.EncodeToString(ed25519.Sign(k, []byte(s.String))) != s.Signature {
		t.Fatal("the key or signature differs from the vector")
	}
	if p, err := VerifyReceipt(v.Receipt.OK, v.PSPRecordKey); err != nil || p["amount"] != float64(50) {
		t.Fatalf("receipt: %v %v", err, p)
	}
	if _, err := VerifyReceipt(v.Receipt.Tampered, v.PSPRecordKey); err == nil {
		t.Fatal("a tampered receipt passed")
	}
	if c, err := VerifyPSPJWT(v.JWT.OK, v.PSPRecordKey); err != nil || c["sub"] != v.JWT.Sub {
		t.Fatalf("jwt: %v %v", err, c)
	}
	if _, err := VerifyPSPJWT(v.JWT.Tampered, v.PSPRecordKey); err == nil {
		t.Fatal("a tampered JWT passed")
	}
}

// Every request is signed so the PSP can check it.
func TestTheAgentClientSignsEveryRequest(t *testing.T) {
	v := loadAgentVectors(t)
	k, _ := AgentKey(v.Signing.Seed)
	var checked int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ts, _ := strconv.ParseInt(r.Header.Get("Agent-Timestamp"), 10, 64)
		sig, _ := b64u.DecodeString(r.Header.Get("Agent-Signature"))
		if r.Header.Get("Agent-Id") == "agt_1" && ed25519.Verify(k.Public().(ed25519.PublicKey), []byte(AgentSigningString(r.Method, r.URL.Path, ts, r.Header.Get("Agent-Nonce"), b)), sig) {
			checked++
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"SUCCESS","header":"SIG"}`))
	}))
	defer srv.Close()
	c, err := NewAgentClient(srv.URL, "agt_1", v.Signing.Seed)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.Pay(ctx, "shop@bank", "49", "", "k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reserve(ctx); err != nil {
		t.Fatal(err)
	}
	if h, err := c.X402Authorize(ctx, map[string]any{"x402Version": 2}); err != nil || h != "SIG" {
		t.Fatalf("x402: %q %v", h, err)
	}
	if checked != 3 {
		t.Fatalf("%d of 3 requests carried a good signature", checked)
	}
	if _, err := c.Pay(ctx, "shop@bank", "1", "", ""); err == nil {
		t.Fatal("a payment without an idempotency key was sent")
	}
}

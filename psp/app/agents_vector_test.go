package app

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// The SDKs sign the same text (sdk/node/agent.js, sdk/python/openupi.py); this vector is in their
// tests too, so a change here that they do not make fails one of them.
func TestTheAgentSigningStringIsFixed(t *testing.T) {
	got := AgentSigningString("POST", "/agent/v1/pay", 1700000000, "nonce-0123456789abcdef", []byte(`{"a":1}`))
	want := "agentgrid-v1\nPOST\n/agent/v1/pay\n1700000000\nnonce-0123456789abcdef\n015abd7f5cc57a2dd94b7590f04ad8084273905ee33ec5cebeae62276a97f862"
	if got != want {
		t.Fatalf("got %q", got)
	}
}

// The SDKs' agent cases (sdk/conformance/vectors.json, ADR-099) hold here too: the same receipt and
// JWT check out, and a changed one does not.
func TestTheSDKAgentVectorsHoldOnTheServer(t *testing.T) {
	raw, err := os.ReadFile("../../sdk/conformance/vectors.json")
	if err != nil {
		t.Skip("no sdk checkout next to this module")
	}
	var v struct {
		Agent struct {
			Signing struct {
				Method, Path, Nonce, Body, String, Seed, PublicKey, Signature string
				Timestamp                                                     int64
			}
			PSPRecordKey string `json:"pspRecordKey"`
			Receipt      struct{ OK, Tampered X402Receipt }
			JWT          struct{ OK, Tampered, Sub string }
		}
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	s := v.Agent.Signing
	if got := AgentSigningString(s.Method, s.Path, s.Timestamp, s.Nonce, []byte(s.Body)); got != s.String {
		t.Fatalf("signing string %q", got)
	}
	seed, _ := base64.RawURLEncoding.DecodeString(s.Seed)
	if sig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), []byte(s.String))); sig != s.Signature {
		t.Fatal("the signature over the vector differs")
	}
	pub, _ := base64.RawURLEncoding.DecodeString(v.Agent.PSPRecordKey)
	if p, err := VerifyX402Receipt(pub, v.Agent.Receipt.OK); err != nil || p.Amount != 50 {
		t.Fatalf("receipt: %v %+v", err, p)
	}
	if _, err := VerifyX402Receipt(pub, v.Agent.Receipt.Tampered); err == nil {
		t.Fatal("a tampered receipt passed")
	}
	if c, err := VerifyPSPJWT(pub, v.Agent.JWT.OK, time.Now()); err != nil || c["sub"] != v.Agent.JWT.Sub {
		t.Fatalf("jwt: %v %v", err, c)
	}
	if _, err := VerifyPSPJWT(pub, v.Agent.JWT.Tampered, time.Now()); err == nil {
		t.Fatal("a tampered JWT passed")
	}
}

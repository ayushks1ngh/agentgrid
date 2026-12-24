package app_test

import (
	"strings"
	"testing"
)

func TestLitePaysWithNoPINOnlyFromALockedPhone(t *testing.T) {
	srv, f := devApp(t)
	lite := `{"from":"alice@alpha","to":"bob@beta","amount":"120.00","lite":true}`
	if c, b := post(t, srv, "/api/payments", lite, ""); c != 400 || !strings.Contains(b, "locked to") || f.count() != 0 {
		t.Fatalf("Lite from an unlocked address: %d %s", c, b)
	}
	ph := newPhone(true)
	if c, b := bind(t, srv, ph, ""); c != 200 {
		t.Fatalf("bind: %d %s", c, b)
	}
	if c, _ := post(t, srv, "/api/payments", lite, ""); c == 200 || f.count() != 0 {
		t.Fatal("Lite without the device's proof")
	}
	if c, b := post(t, srv, "/api/payments", `{"from":"alice@alpha","to":"bob@beta","amount":"500.01","lite":true}`, ph.proof(t, srv)); c != 400 || !strings.Contains(b, "₹500") {
		t.Fatalf("over ₹500 by Lite: %d %s", c, b)
	}
	if c, b := post(t, srv, "/api/payments", `{"from":"alice@alpha","to":"bob@beta","amount":"120.00","lite":true,"pin":"1234"}`, ph.proof(t, srv)); c != 200 || !strings.Contains(b, `"lite":true`) {
		t.Fatalf("a Lite payment: %d %s", c, b)
	}
	f.mu.Lock()
	sent := f.seen[len(f.seen)-1]
	f.mu.Unlock()
	if !sent.GetLite() || len(sent.GetEncryptedPinBlock()) != 0 {
		t.Fatalf("the switch must get Lite and no PIN, even when the page sent one: lite=%v pin=%d bytes", sent.GetLite(), len(sent.GetEncryptedPinBlock()))
	}
}

func TestATopUpNeedsThePINAndTheLockedPhone(t *testing.T) {
	srv, _ := devApp(t)
	if c, b := post(t, srv, "/api/lite/topup", `{"payer":"alice@alpha","amount":"500","pin":"1234"}`, ""); c != 400 || !strings.Contains(b, "locked to") {
		t.Fatalf("a top-up from an unlocked address: %d %s", c, b)
	}
	ph := newPhone(true)
	bind(t, srv, ph, "")
	if c, b := post(t, srv, "/api/lite/topup", `{"payer":"alice@alpha","amount":"500"}`, ph.proof(t, srv)); c != 400 || !strings.Contains(b, "PIN") {
		t.Fatalf("a top-up without the PIN: %d %s", c, b)
	}
	if c, _ := post(t, srv, "/api/lite/topup", `{"payer":"alice@alpha","amount":"500","pin":"1234"}`, ""); c == 200 {
		t.Fatal("a top-up without the device's proof")
	}
}

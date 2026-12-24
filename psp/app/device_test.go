package app_test

import (
	"context"

	"connectrpc.com/connect"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/psp/app"
)

// A phone's platform authenticator, in software, byte for byte.
type phone struct {
	priv  *ecdsa.PrivateKey
	id    []byte
	count uint32
	uv    bool // whether it checks the person
	zero  bool // keeps its counter at 0, as synced passkeys do
}

const devRP, devOrigin = "localhost", "http://localhost:9100"

func newPhone(uv bool) *phone {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	id := make([]byte, 16)
	rand.Read(id)
	return &phone{priv: k, id: id, uv: uv}
}

func cbor(v any) []byte {
	head := func(major byte, n int) []byte {
		if n < 24 {
			return []byte{major<<5 | byte(n)}
		}
		return []byte{major<<5 | 24, byte(n)}
	}
	switch x := v.(type) {
	case int:
		if x >= 0 {
			return head(0, x)
		}
		return head(1, -1-x)
	case []byte:
		return append(head(2, len(x)), x...)
	case string:
		return append(head(3, len(x)), x...)
	case map[any]any:
		keys := make([]any, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return string(cbor(keys[i])) < string(cbor(keys[j])) })
		out := head(5, len(x))
		for _, k := range keys {
			out = append(append(out, cbor(k)...), cbor(x[k])...)
		}
		return out
	}
	panic("cbor")
}

func (p *phone) authData(withKey bool) []byte {
	h := sha256.Sum256([]byte(devRP))
	flags := byte(0x01)
	if p.uv {
		flags |= 0x04
	}
	if withKey {
		flags |= 0x40
	}
	out := append(h[:], flags)
	c := make([]byte, 4)
	binary.BigEndian.PutUint32(c, p.count)
	out = append(out, c...)
	if withKey {
		out = append(out, make([]byte, 16)...)
		out = append(out, byte(len(p.id)>>8), byte(len(p.id)))
		out = append(out, p.id...)
		x, y := make([]byte, 32), make([]byte, 32)
		p.priv.X.FillBytes(x)
		p.priv.Y.FillBytes(y)
		out = append(out, cbor(map[any]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})...)
	}
	return out
}

func clientData(typ, challenge string) []byte {
	b, _ := json.Marshal(map[string]string{"type": typ, "challenge": challenge, "origin": devOrigin})
	return b
}

var enc = base64.RawURLEncoding.EncodeToString

func devApp(t *testing.T) (*httptest.Server, *fakeSwitch) {
	srv, f, _ := devAppWith(t)
	return srv, f
}

func devAppWith(t *testing.T) (*httptest.Server, *fakeSwitch, *app.App) {
	f := &fakeSwitch{reply: func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(r), nil }}
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(f))
	sw := httptest.NewServer(mux)
	t.Cleanup(sw.Close)
	a := app.New(app.Config{ID: "psp-test", Cell: 1, Timeout: 300 * time.Millisecond, Users: []app.User{{VPA: "alice@alpha", Name: "Alice"}},
		Device:  app.DeviceConfig{RPID: devRP, Origin: devOrigin},
		Gateway: app.GatewayConfig{Merchants: []app.Merchant{{ID: "m1", Name: "Shop", VPA: "shop@beta", KeySHA256: strings.Repeat("0", 64)}}}}, openupiv1connect.NewSwitchServiceClient(http.DefaultClient, sw.URL), nil)
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	return srv, f, a
}

func post(t *testing.T, srv *httptest.Server, path, body, proof string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if proof != "" {
		req.Header.Set("X-Device-Proof", proof)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp.StatusCode, b.String()
}

func challenge(t *testing.T, srv *httptest.Server, purpose string) string {
	t.Helper()
	_, b := post(t, srv, "/api/device/challenge", `{"vpa":"alice@alpha","purpose":"`+purpose+`"}`, "")
	var v struct{ Challenge string }
	json.Unmarshal([]byte(b), &v)
	if v.Challenge == "" {
		t.Fatalf("challenge: %s", b)
	}
	return v.Challenge
}

func bind(t *testing.T, srv *httptest.Server, p *phone, proof string) (int, string) {
	ch := challenge(t, srv, "bind")
	att := cbor(map[any]any{"fmt": "none", "attStmt": map[any]any{}, "authData": p.authData(true)})
	return post(t, srv, "/api/device/bind", `{"vpa":"alice@alpha","challenge":"`+ch+`","clientDataJSON":"`+enc(clientData("webauthn.create", ch))+`","attestationObject":"`+enc(att)+`"}`, proof)
}

// proof makes the X-Device-Proof a phone sends with one payment.
func (p *phone) proof(t *testing.T, srv *httptest.Server) string {
	ch := challenge(t, srv, "pay")
	if !p.zero {
		p.count++
	}
	cd, ad := clientData("webauthn.get", ch), p.authData(false)
	h := sha256.Sum256(cd)
	d := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
	sig, _ := ecdsa.SignASN1(rand.Reader, p.priv, d[:])
	b, _ := json.Marshal(app.DeviceProof{Challenge: ch, ID: enc(p.id), ClientDataJSON: enc(cd), AuthenticatorData: enc(ad), Signature: enc(sig)})
	return enc(b)
}

const payBody = `{"from":"alice@alpha","to":"bob@beta","amount":"10.00","pin":"1234"}`

func TestABoundAddressPaysOnlyWithItsDeviceChecked(t *testing.T) {
	srv, f := devApp(t)
	if c, _ := post(t, srv, "/api/payments", payBody, ""); c != 200 {
		t.Fatalf("an unbound address could not pay: %d", c)
	}
	ph := newPhone(true)
	if c, b := bind(t, srv, ph, ""); c != 200 {
		t.Fatalf("bind: %d %s", c, b)
	}
	before := f.count()
	if c, b := post(t, srv, "/api/payments", payBody, ""); c == 200 || !strings.Contains(b, "locked to a device") || f.count() != before {
		t.Fatalf("paid without the device: %d %s", c, b)
	}
	proof := ph.proof(t, srv)
	if c, b := post(t, srv, "/api/payments", payBody, proof); c != 200 || f.count() != before+1 {
		t.Fatalf("with the device: %d %s", c, b)
	}
	if c, _ := post(t, srv, "/api/payments", payBody, proof); c == 200 || f.count() != before+1 {
		t.Fatal("one proof paid twice")
	}
	other := newPhone(true)
	if c, _ := post(t, srv, "/api/payments", payBody, other.proof(t, srv)); c == 200 {
		t.Fatal("another phone's proof paid")
	}
}

func TestADeviceThatDoesNotCheckThePersonIsNotEnough(t *testing.T) {
	srv, _ := devApp(t)
	ph := newPhone(true)
	bind(t, srv, ph, "")
	ph.uv = false // a tap with no fingerprint, face or PIN
	if c, _ := post(t, srv, "/api/payments", payBody, ph.proof(t, srv)); c == 200 {
		t.Fatal("paid with only user presence")
	}
}

func TestASecondDeviceNeedsTheFirst(t *testing.T) {
	srv, _ := devApp(t)
	first := newPhone(true)
	bind(t, srv, first, "")
	second := newPhone(true)
	if c, _ := bind(t, srv, second, ""); c != 403 {
		t.Fatalf("a second device bound without the first: %d", c)
	}
	if c, b := bind(t, srv, second, first.proof(t, srv)); c != 200 {
		t.Fatalf("a second device with the first's say-so: %d %s", c, b)
	}
	if c, _ := post(t, srv, "/api/payments", payBody, second.proof(t, srv)); c != 200 {
		t.Fatalf("the second device could not pay: %d", c)
	}
}

// Every way a payer approves money asks for the device: a request's approval, an autopay
// approval and a shop's checkout, not only the payment form.
func TestEveryApprovalAsksForTheDevice(t *testing.T) {
	srv, f, a := devAppWith(t)
	f.mrespond = activeResp
	bind(t, srv, newPhone(true), "")
	ctx := context.Background()
	a.NotifyMandate(ctx, connect.NewRequest(&openupiv1.NotifyMandateRequest{Header: &openupiv1.Header{TxnId: "m-1", MsgId: "n1"},
		PayerVpa: "alice@alpha", PayeeVpa: "gym@beta", MaxAmount: &openupiv1.Amount{MinorUnits: 50000, Currency: "INR"}}))
	if _, err := a.RespondToMandate(ctx, "in:m-1", true, "1234"); err == nil {
		t.Fatal("an autopay was approved without the device")
	}
	if _, err := a.RespondToMandate(ctx, "in:m-1", false, ""); err != nil {
		t.Fatalf("declining should never need the device: %v", err)
	}
	o, err := a.CreateOrder(app.Merchant{ID: "m1", Name: "Shop", VPA: "shop@beta"}, app.OrderInput{OrderID: "D1", Amount: "10.00"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.CheckoutPay(ctx, o.ID, app.Input{From: "alice@alpha", PIN: "1234"}); err == nil || !strings.Contains(err.Error(), "locked to a device") {
		t.Fatalf("a checkout was paid without the device: %v", err)
	}
}

// Synced passkeys keep their counter at 0, so the counter cannot catch a replayed proof:
// only the one-use challenge does.
func TestAProofIsOneUseEvenWithoutACounter(t *testing.T) {
	srv, f := devApp(t)
	ph := newPhone(true)
	ph.zero = true
	bind(t, srv, ph, "")
	proof := ph.proof(t, srv)
	before := f.count()
	if c, b := post(t, srv, "/api/payments", payBody, proof); c != 200 {
		t.Fatalf("first use: %d %s", c, b)
	}
	if c, _ := post(t, srv, "/api/payments", payBody, proof); c == 200 || f.count() != before+1 {
		t.Fatal("a replayed proof paid again")
	}
}

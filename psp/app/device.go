package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ayushks1ngh/npci/psp/authn"
)

// Device binding (ADR-058). A payer may bind their address to this phone's
// passkey. From then on every payment they approve (a payment, a bill, a
// request's approval, an autopay approval, a checkout) needs the phone to
// check the person (fingerprint, face or device PIN) as well as the UPI PIN.
// The proof is one use and short-lived; the server checks it before anything
// is sent to the switch. In real UPI the binding is to a SIM by SMS; on this
// demo network the first device binds freely and a later change needs a device
// that is already bound.

// DeviceConfig names the site the passkeys belong to. Empty turns binding off.
type DeviceConfig struct{ RPID, Origin string }

var ErrDeviceProof = errors.New("this address is locked to a device: confirm on that device first")

type deviceState struct {
	mu         sync.Mutex
	keys       map[string][]authn.Passkey // by VPA, lower case
	challenges map[string]devChallenge    // by challenge
}

type devChallenge struct {
	vpa, purpose string
	expires      time.Time
}

// DeviceProof is what the page sends with a payment, in the X-Device-Proof header.
type DeviceProof struct {
	Challenge         string `json:"challenge"`
	ID                string `json:"id"`
	ClientDataJSON    string `json:"clientDataJSON"`
	AuthenticatorData string `json:"authenticatorData"`
	Signature         string `json:"signature"`
}

type proofCtx struct{}

// withProof carries the request's proof to the code that moves money.
func withProof(r *http.Request) *http.Request {
	h := r.Header.Get("X-Device-Proof")
	if h == "" {
		return r
	}
	raw, err := base64.RawURLEncoding.DecodeString(h)
	if err != nil {
		return r
	}
	var p DeviceProof
	if json.Unmarshal(raw, &p) != nil {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), proofCtx{}, p))
}

func b64d(s string) []byte {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil {
		return nil
	}
	return b
}

func (a *App) deviceOn() bool { return a.cfg.Device.RPID != "" && a.cfg.Device.Origin != "" }

// Bound says whether a VPA is locked to a device.
func (a *App) Bound(vpa string) bool {
	a.dev.mu.Lock()
	defer a.dev.mu.Unlock()
	return len(a.dev.keys[strings.ToLower(vpa)]) > 0
}

func (a *App) newDevChallenge(vpa, purpose string) string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	ch := base64.RawURLEncoding.EncodeToString(b)
	a.dev.mu.Lock()
	defer a.dev.mu.Unlock()
	for k, c := range a.dev.challenges {
		if a.now().After(c.expires) {
			delete(a.dev.challenges, k)
		}
	}
	a.dev.challenges[ch] = devChallenge{vpa: strings.ToLower(vpa), purpose: purpose, expires: a.now().Add(2 * time.Minute)}
	return ch
}

// takeChallenge spends a challenge: one proof, one payment.
func (a *App) takeChallenge(ch, vpa, purpose string) bool {
	a.dev.mu.Lock()
	defer a.dev.mu.Unlock()
	c, ok := a.dev.challenges[ch]
	delete(a.dev.challenges, ch)
	return ok && c.vpa == strings.ToLower(vpa) && c.purpose == purpose && !a.now().After(c.expires)
}

// checkDevice lets a payment from vpa through if the address is not bound, or if the request
// carries a fresh proof from one of its devices with the person checked.
func (a *App) checkDevice(ctx context.Context, vpa string) error {
	if !a.deviceOn() || !a.Bound(vpa) {
		return nil
	}
	p, ok := ctx.Value(proofCtx{}).(DeviceProof)
	if !ok || !a.takeChallenge(p.Challenge, vpa, "pay") {
		return fmt.Errorf("%w: %v", ErrInvalid, ErrDeviceProof)
	}
	return a.verifyProof(vpa, p)
}

func (a *App) verifyProof(vpa string, p DeviceProof) error {
	err := a.checkProof(vpa, p)
	if err == nil {
		_ = a.keepDevice(vpa) // the passkey's use count
	}
	return err
}

func (a *App) checkProof(vpa string, p DeviceProof) error {
	a.dev.mu.Lock()
	defer a.dev.mu.Unlock()
	keys := a.dev.keys[strings.ToLower(vpa)]
	for i, k := range keys {
		if k.ID == p.ID {
			n, err := authn.VerifyPasskeyAssertion(a.cfg.Device.RPID, a.cfg.Device.Origin, string(b64d(p.Challenge)), k, b64d(p.ClientDataJSON), b64d(p.AuthenticatorData), b64d(p.Signature), true)
			if err != nil {
				return fmt.Errorf("%w: the device's answer did not check out", ErrInvalid)
			}
			keys[i].SignCount = n
			return nil
		}
	}
	return fmt.Errorf("%w: %v", ErrInvalid, ErrDeviceProof)
}

func (a *App) deviceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/device", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]bool{"on": a.deviceOn(), "bound": a.Bound(r.URL.Query().Get("vpa"))})
	})
	// A challenge to bind a device (purpose "bind") or to approve a payment ("pay").
	mux.HandleFunc("POST /api/device/challenge", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ VPA, Purpose string }
		if !readBody(w, r, &in) {
			return
		}
		if !a.deviceOn() || !strings.Contains(in.VPA, "@") || (in.Purpose != "bind" && in.Purpose != "pay") {
			writeJSON(w, 400, map[string]string{"error": "device binding is off, or the request is not one this server takes"})
			return
		}
		a.dev.mu.Lock()
		keys := append([]authn.Passkey(nil), a.dev.keys[strings.ToLower(in.VPA)]...)
		a.dev.mu.Unlock()
		allow := []map[string]string{}
		for _, k := range keys {
			allow = append(allow, map[string]string{"type": "public-key", "id": k.ID})
		}
		ch := a.newDevChallenge(in.VPA, in.Purpose)
		writeJSON(w, 200, map[string]any{"challenge": ch, "rpId": a.cfg.Device.RPID, "rpName": "Agentgrid Pay", "allowCredentials": allow, "bound": len(keys) > 0})
	})
	// Binding: the first device binds freely (a demo; real UPI binds by SMS from the SIM); a
	// further device needs a proof from one already bound, in X-Device-Proof.
	mux.HandleFunc("POST /api/device/bind", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			VPA, Challenge, ClientDataJSON, AttestationObject string
		}
		if !readBody(w, r, &in) {
			return
		}
		if !a.deviceOn() || !a.takeChallenge(in.Challenge, in.VPA, "bind") {
			writeJSON(w, 400, map[string]string{"error": "that took too long, or binding is off; start again"})
			return
		}
		if a.Bound(in.VPA) {
			p, ok := withProof(r).Context().Value(proofCtx{}).(DeviceProof)
			if !ok || !a.takeChallenge(p.Challenge, in.VPA, "pay") || a.verifyProof(in.VPA, p) != nil {
				writeJSON(w, 403, map[string]string{"error": "this address is already locked to a device; confirm on that device to add another"})
				return
			}
		}
		// The challenge string itself is what the browser signed (as base64url of these bytes).
		pk, err := authn.VerifyPasskeyRegistration(a.cfg.Device.RPID, a.cfg.Device.Origin, string(b64d(in.Challenge)), b64d(in.ClientDataJSON), b64d(in.AttestationObject))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "the device's answer did not check out"})
			return
		}
		pk.Name, pk.Added = "Phone", a.now().Unix()
		a.dev.mu.Lock()
		vpa := strings.ToLower(in.VPA)
		before := a.dev.keys[vpa]
		a.dev.keys[vpa] = append(append([]authn.Passkey(nil), before...), pk)
		a.dev.mu.Unlock()
		if err := a.keepDevice(vpa); err != nil { // a lock that a restart would open is not a lock
			a.dev.mu.Lock()
			a.dev.keys[vpa] = before
			a.dev.mu.Unlock()
			writeJSON(w, 503, map[string]string{"error": "the device could not be saved, so the address is not locked to it; try again"})
			return
		}
		writeJSON(w, 200, map[string]any{"bound": true})
	})
}

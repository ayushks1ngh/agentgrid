package sign

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

type party struct {
	id, role string
	pub      ed25519.PublicKey
	signer   *Signer
}

func newParty(t *testing.T, id, role, keyID string) party {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSigner(keyID, priv)
	if err != nil {
		t.Fatal(err)
	}
	return party{id, role, pub, s}
}

func (p party) file(allow ...string) FileParticipant {
	return FileParticipant{ID: p.id, Role: p.role, Allow: allow,
		Keys: []FileKey{{ID: p.signer.KeyID, PublicKey: base64.StdEncoding.EncodeToString(p.pub)}}}
}

const payPath = "/openupi.v1.SwitchService/Pay"

type world struct {
	psp, sw, bank party
	ring          *Ring
	now           time.Time
	srv           *httptest.Server
	rejected      []Reason
	seenSender    []Sender
	handler       http.HandlerFunc
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{psp: newParty(t, "psp-alpha", "psp", "psp-alpha-1"), sw: newParty(t, "switch-1", "switch", "switch-1-1"),
		bank: newParty(t, "bank-a", "bank", "bank-a-1"), now: t0}
	ring, err := NewRing(File{Participants: []FileParticipant{
		w.psp.file("/openupi.v1.SwitchService/*"),
		w.sw.file("/openupi.v1.BankService/*", "/openupi.v1.PspCallbackService/*"),
		w.bank.file(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	w.ring = ring
	w.handler = func(rw http.ResponseWriter, r *http.Request) {
		s, _ := SenderFrom(r.Context())
		w.seenSender = append(w.seenSender, s)
		b, _ := io.ReadAll(r.Body)
		rw.Header().Set("Content-Type", "application/proto")
		rw.Write(append([]byte("echo:"), b...))
	}
	srv := &Server{Ring: ring, Signer: w.sw.signer, Now: func() time.Time { return w.now },
		OnReject: func(_ *http.Request, r Reason) { w.rejected = append(w.rejected, r) }}
	w.srv = httptest.NewServer(srv.Middleware(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { w.handler(rw, r) })))
	t.Cleanup(w.srv.Close)
	return w
}

func (w *world) client(s *Signer) *http.Client {
	return &http.Client{Transport: &Transport{Signer: s, Ring: w.ring, ExpectPeer: "switch-1", Now: func() time.Time { return w.now }}}
}

func post(c *http.Client, url, path, body string) (*http.Response, string, error) {
	resp, err := c.Post(url+path, "application/proto", strings.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b), nil
}

func TestRoundTripAndSender(t *testing.T) {
	w := newWorld(t)
	resp, body, err := post(w.client(w.psp.signer), w.srv.URL, payPath, "hello")
	if err != nil || resp.StatusCode != 200 || body != "echo:hello" {
		t.Fatalf("%v %v %q", resp, err, body)
	}
	if len(w.seenSender) != 1 || w.seenSender[0] != (Sender{"psp-alpha", "psp", "psp-alpha-1"}) {
		t.Fatalf("the handler learns who called from the ring: %+v", w.seenSender)
	}
}

func TestOtherPathsAreNotSigned(t *testing.T) {
	w := newWorld(t)
	resp, err := http.Get(w.srv.URL + "/healthz")
	if err != nil || resp.StatusCode != 200 || resp.Header.Get(HeaderSig) != "" {
		t.Fatalf("%v %v", resp, err)
	}
	c := w.client(w.psp.signer)
	if resp, _, err := post(c, w.srv.URL, "/healthz", "x"); err != nil || resp.StatusCode != 200 {
		t.Fatalf("a client must not demand a signature outside /openupi.: %v %v", resp, err)
	}
}

// signedRequest builds a request signed by s, to be tampered with.
func signedRequest(t *testing.T, w *world, s *Signer, path, body string) *http.Request {
	t.Helper()
	req, _ := http.NewRequest("POST", w.srv.URL+path, strings.NewReader(body))
	s.SignRequest(req.Header, "POST", path, []byte(body), w.now)
	return req
}

func do(t *testing.T, req *http.Request) (int, string) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*testing.T, *world, *http.Request)
		code   int
		reason Reason
	}{
		"unsigned": {func(_ *testing.T, _ *world, r *http.Request) {
			r.Header.Del(HeaderSig)
			r.Header.Del(HeaderKey)
			r.Header.Del(HeaderTime)
		}, 401, Missing},
		"body changed": {func(_ *testing.T, _ *world, r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader("pay 9999"))
			r.ContentLength = 8
		}, 401, BadSig},
		"signature of another message": {func(t *testing.T, w *world, r *http.Request) {
			other := signedRequest(t, w, w.psp.signer, payPath, "something else")
			r.Header.Set(HeaderSig, other.Header.Get(HeaderSig))
		}, 401, BadSig},
		"time changed":              {func(_ *testing.T, _ *world, r *http.Request) { r.Header.Set(HeaderTime, "1") }, 401, Stale},
		"time not a number":         {func(_ *testing.T, _ *world, r *http.Request) { r.Header.Set(HeaderTime, "soon") }, 401, Malformed},
		"signature garbage":         {func(_ *testing.T, _ *world, r *http.Request) { r.Header.Set(HeaderSig, "AAAA") }, 401, Malformed},
		"unknown key":               {func(_ *testing.T, _ *world, r *http.Request) { r.Header.Set(HeaderKey, "nobody-1") }, 401, UnknownKey},
		"claims to be the switch":   {func(_ *testing.T, w *world, r *http.Request) { r.Header.Set(HeaderKey, w.sw.signer.KeyID) }, 401, BadSig},
		"stale (captured long ago)": {func(_ *testing.T, w *world, _ *http.Request) { w.now = w.now.Add(6 * time.Minute) }, 401, Stale},
		"from the future":           {func(_ *testing.T, w *world, _ *http.Request) { w.now = w.now.Add(-6 * time.Minute) }, 401, Stale},
	} {
		w := newWorld(t)
		req := signedRequest(t, w, w.psp.signer, payPath, "pay 100")
		tc.mutate(t, w, req)
		code, body := do(t, req)
		if code != tc.code || len(w.rejected) != 1 || w.rejected[0] != tc.reason {
			t.Errorf("%s: %d %v", name, code, w.rejected)
		}
		if strings.Contains(body, "signature") || strings.Contains(body, "key") {
			t.Errorf("%s: the caller must not learn why: %q", name, body)
		}
		if len(w.seenSender) != 0 {
			t.Errorf("%s: the handler ran", name)
		}
	}
}

func TestPathIsSigned(t *testing.T) {
	w := newWorld(t)
	// Signed for Pay, sent to GetTxnStatus (both allowed for the PSP).
	req := signedRequest(t, w, w.psp.signer, payPath, "x")
	req.URL.Path = "/openupi.v1.SwitchService/GetTxnStatus"
	if code, _ := do(t, req); code != 401 || w.rejected[0] != BadSig {
		t.Fatalf("%d %v", code, w.rejected)
	}
}

func TestAllowList(t *testing.T) {
	w := newWorld(t)
	for path, want := range map[string]int{
		"/openupi.v1.SwitchService/Pay":               200,
		"/openupi.v1.SwitchService/Collect":           200,
		"/openupi.v1.BankService/Debit":               403, // a PSP cannot call a bank
		"/openupi.v1.PspCallbackService/NotifyStatus": 403,
		"/openupi.v1.SwitchServiceX/Pay":              403, // a prefix is "SwitchService/", not "SwitchService"
	} {
		code, _ := do(t, signedRequest(t, w, w.psp.signer, path, "x"))
		if code != want {
			t.Errorf("psp %s: %d, want %d", path, code, want)
		}
	}
	// A participant with no allow-list can call nothing.
	if code, _ := do(t, signedRequest(t, w, w.bank.signer, payPath, "x")); code != 403 {
		t.Errorf("bank: %d", code)
	}
	// A 403 is still a signed answer.
	resp, _, err := post(w.client(w.psp.signer), w.srv.URL, "/openupi.v1.BankService/Debit", "x")
	if err != nil || resp.StatusCode != 403 {
		t.Fatalf("%v %v", resp, err)
	}
}

func TestKeyValidity(t *testing.T) {
	w := newWorld(t)
	fp := w.psp.file("/openupi.v1.SwitchService/*")
	other := newParty(t, "psp-beta", "psp", "psp-beta-1")
	set := func(mut func(*FileKey)) {
		k := fp.Keys[0]
		mut(&k)
		f := File{Participants: []FileParticipant{{ID: "psp-alpha", Role: "psp", Allow: fp.Allow, Keys: []FileKey{k}}, other.file()}}
		if err := w.ring.Replace(f); err != nil {
			t.Fatal(err)
		}
		w.rejected = nil
	}
	for name, tc := range map[string]struct {
		mut    func(*FileKey)
		reason Reason
	}{
		"revoked": {func(k *FileKey) { k.Revoked = true }, KeyRevoked},
		"not yet": {func(k *FileKey) { k.NotBefore = t0.Add(time.Hour) }, KeyExpired},
		"expired": {func(k *FileKey) { k.NotAfter = t0.Add(-time.Hour) }, KeyExpired},
	} {
		set(tc.mut)
		code, _ := do(t, signedRequest(t, w, w.psp.signer, payPath, "x"))
		if code != 401 || len(w.rejected) != 1 || w.rejected[0] != tc.reason {
			t.Errorf("%s: %d %v", name, code, w.rejected)
		}
	}
	set(func(k *FileKey) { k.NotBefore, k.NotAfter = t0.Add(-time.Hour), t0.Add(time.Hour) })
	if code, _ := do(t, signedRequest(t, w, w.psp.signer, payPath, "x")); code != 200 {
		t.Errorf("inside its validity: %d", code)
	}
}

func TestRotation(t *testing.T) {
	w := newWorld(t)
	next := newParty(t, "psp-alpha", "psp", "psp-alpha-2")
	fp := w.psp.file("/openupi.v1.SwitchService/*")
	fp.Keys = append(fp.Keys, next.file().Keys[0])
	other := newParty(t, "x", "x", "x-1")
	if err := w.ring.Replace(File{Participants: []FileParticipant{fp, other.file()}}); err != nil {
		t.Fatal(err)
	}
	// Both keys work during the overlap and name the same participant.
	for _, s := range []*Signer{w.psp.signer, next.signer} {
		if code, _ := do(t, signedRequest(t, w, s, payPath, "x")); code != 200 {
			t.Fatalf("%s: %d", s.KeyID, code)
		}
	}
	if w.seenSender[0].Participant != "psp-alpha" || w.seenSender[1].Participant != "psp-alpha" || w.seenSender[1].KeyID != "psp-alpha-2" {
		t.Fatalf("%+v", w.seenSender)
	}
	fp.Keys[0].Revoked = true
	w.ring.Replace(File{Participants: []FileParticipant{fp, other.file()}})
	if code, _ := do(t, signedRequest(t, w, w.psp.signer, payPath, "x")); code != 401 {
		t.Fatal("the revoked key still works")
	}
	if code, _ := do(t, signedRequest(t, w, next.signer, payPath, "x")); code != 200 {
		t.Fatal("the new key stopped working")
	}
}

// ---- the client side: a reply that cannot be verified is a lost reply ----

func fake(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func TestForgedReplies(t *testing.T) {
	w := newWorld(t)
	attacker := newParty(t, "attacker", "switch", "attacker-1")
	var captured struct {
		hdr  http.Header
		body string
	}

	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		reason  Reason
	}{
		"unsigned 200": {func(rw http.ResponseWriter, _ *http.Request) { rw.Write([]byte("success")) }, Unsigned},
		"unsigned error status (a forged decline)": {func(rw http.ResponseWriter, _ *http.Request) {
			rw.WriteHeader(412)
			rw.Write([]byte(`{"code":"failed_precondition"}`))
		}, Unsigned},
		"signed by a key not in the ring": {func(rw http.ResponseWriter, r *http.Request) {
			attacker.signer.SignResponse(rw.Header(), 200, r.Header.Get(HeaderSig), []byte("success"), w.now)
			rw.Write([]byte("success"))
		}, UnknownKey},
		"signed by the real switch for another request": {func(rw http.ResponseWriter, r *http.Request) {
			w.sw.signer.SignResponse(rw.Header(), 200, "some-other-request-sig", []byte("success"), w.now)
			rw.Write([]byte("success"))
		}, BadSig},
		"body changed in flight": {func(rw http.ResponseWriter, r *http.Request) {
			w.sw.signer.SignResponse(rw.Header(), 200, r.Header.Get(HeaderSig), []byte("success"), w.now)
			rw.Write([]byte("SUCCESS"))
		}, BadSig},
		"status changed in flight": {func(rw http.ResponseWriter, r *http.Request) {
			w.sw.signer.SignResponse(rw.Header(), 200, r.Header.Get(HeaderSig), []byte("declined"), w.now)
			rw.WriteHeader(400)
			rw.Write([]byte("declined"))
		}, BadSig},
		"a correct reply, too old": {func(rw http.ResponseWriter, r *http.Request) {
			w.sw.signer.SignResponse(rw.Header(), 200, r.Header.Get(HeaderSig), []byte("ok"), w.now.Add(-time.Hour))
			rw.Write([]byte("ok"))
		}, Stale},
		"a reply from the wrong participant": {func(rw http.ResponseWriter, r *http.Request) {
			w.bank.signer.SignResponse(rw.Header(), 200, r.Header.Get(HeaderSig), []byte("ok"), w.now)
			rw.Write([]byte("ok"))
		}, WrongPeer},
	} {
		_ = captured
		url := fake(t, tc.handler)
		_, _, err := post(w.client(w.psp.signer), url, payPath, "pay")
		if err == nil || ReasonOf(errors.Unwrap(err)) != tc.reason && !strings.Contains(err.Error(), string(tc.reason)) {
			t.Errorf("%s: got %v, want reason %s", name, err, tc.reason)
		}
	}
}

func TestReplayedReplyForAnotherRequest(t *testing.T) {
	w := newWorld(t)
	// A man in the middle records a genuine reply to request A and plays it back for request B.
	var recorded http.Header
	var recordedBody []byte
	url := fake(t, func(rw http.ResponseWriter, r *http.Request) {
		if recorded != nil {
			for k, v := range recorded {
				rw.Header()[k] = v
			}
			rw.Write(recordedBody)
			return
		}
		body := []byte("ok-for-A")
		w.sw.signer.SignResponse(rw.Header(), 200, r.Header.Get(HeaderSig), body, w.now)
		recorded, recordedBody = rw.Header().Clone(), body
		rw.Write(body)
	})
	c := w.client(w.psp.signer)
	if _, b, err := post(c, url, payPath, "A"); err != nil || b != "ok-for-A" {
		t.Fatalf("%q %v", b, err)
	}
	if _, _, err := post(c, url, payPath, "B"); err == nil {
		t.Fatal("a recorded reply was accepted for a different request")
	}
}

func TestExpectRoleAcceptsAnyCell(t *testing.T) {
	w := newWorld(t)
	cell2 := newParty(t, "switch-2", "switch", "switch-2-1")
	fp := cell2.file()
	w.ring.Replace(File{Participants: []FileParticipant{w.psp.file("/openupi.v1.SwitchService/*"), w.sw.file(), fp}})
	url := fake(t, func(rw http.ResponseWriter, r *http.Request) {
		cell2.signer.SignResponse(rw.Header(), 200, r.Header.Get(HeaderSig), []byte("ok"), w.now)
		rw.Write([]byte("ok"))
	})
	c := &http.Client{Transport: &Transport{Signer: w.psp.signer, Ring: w.ring, ExpectRole: "switch", Now: func() time.Time { return w.now }}}
	if _, b, err := post(c, url, payPath, "x"); err != nil || b != "ok" {
		t.Fatalf("%q %v", b, err)
	}
	c = &http.Client{Transport: &Transport{Signer: w.psp.signer, Ring: w.ring, ExpectRole: "bank", Now: func() time.Time { return w.now }}}
	if _, _, err := post(c, url, payPath, "x"); err == nil {
		t.Fatal("a switch answered as a bank")
	}
}

// A router passes the sender's headers on; the next hop must not sign over them.
func TestExistingSignatureIsKeptForAForwardedRequest(t *testing.T) {
	w := newWorld(t)
	orig := signedRequest(t, w, w.psp.signer, payPath, "payload")
	var got http.Header
	url := fake(t, func(rw http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.sw.signer.SignResponse(rw.Header(), 200, r.Header.Get(HeaderSig), []byte("ok"), w.now)
		rw.Write([]byte("ok"))
	})
	req, _ := http.NewRequest("POST", url+payPath, strings.NewReader("payload"))
	for _, h := range []string{HeaderKey, HeaderTime, HeaderSig} {
		req.Header.Set(h, orig.Header.Get(h))
	}
	router := &http.Client{Transport: &Transport{Signer: newParty(t, "router", "router", "router-1").signer, Ring: w.ring, Now: func() time.Time { return w.now }}}
	if _, err := router.Do(req); err != nil {
		t.Fatal(err)
	}
	if got.Get(HeaderKey) != "psp-alpha-1" || got.Get(HeaderSig) != orig.Header.Get(HeaderSig) {
		t.Fatalf("the original signature was replaced: %v", got)
	}
}

func TestBodyLimits(t *testing.T) {
	w := newWorld(t)
	big := strings.Repeat("x", MaxBody+1)
	if _, _, err := post(w.client(w.psp.signer), w.srv.URL, payPath, big); err == nil {
		t.Fatal("client sent an oversized body")
	}
	req := signedRequest(t, w, w.psp.signer, payPath, big)
	if code, _ := do(t, req); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("%d", code)
	}
	url := fake(t, func(rw http.ResponseWriter, r *http.Request) {
		w.sw.signer.SignResponse(rw.Header(), 200, r.Header.Get(HeaderSig), []byte(big), w.now)
		rw.Write([]byte(big))
	})
	if _, _, err := post(w.client(w.psp.signer), url, payPath, "x"); err == nil {
		t.Fatal("client read an oversized response")
	}
}

func TestHandlerStatusAndHeadersSurvive(t *testing.T) {
	w := newWorld(t)
	w.handler = func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Connect-Protocol-Version", "1")
		rw.Header().Set("Content-Length", "999") // stale on purpose
		rw.WriteHeader(404)
		rw.Write([]byte("nope"))
	}
	resp, body, err := post(w.client(w.psp.signer), w.srv.URL, payPath, "x")
	if err != nil || resp.StatusCode != 404 || body != "nope" || resp.Header.Get("Connect-Protocol-Version") != "1" {
		t.Fatalf("%v %q %v", resp, body, err)
	}
}

// ---- key ring ----

func TestRingValidation(t *testing.T) {
	p := newParty(t, "a", "psp", "a-1")
	good := p.file("/x/*")
	bad := map[string]File{
		"no id":          {Participants: []FileParticipant{{Keys: good.Keys}}},
		"twice":          {Participants: []FileParticipant{good, good}},
		"same key id":    {Participants: []FileParticipant{good, {ID: "b", Keys: good.Keys}}},
		"short key":      {Participants: []FileParticipant{{ID: "a", Keys: []FileKey{{ID: "k", PublicKey: "AAAA"}}}}},
		"no key id":      {Participants: []FileParticipant{{ID: "a", Keys: []FileKey{{PublicKey: good.Keys[0].PublicKey}}}}},
		"allow no slash": {Participants: []FileParticipant{{ID: "a", Allow: []string{"openupi.*"}, Keys: good.Keys}}},
	}
	for name, f := range bad {
		if _, err := NewRing(f); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestReloadKeepsTheOldRingOnABadFile(t *testing.T) {
	p := newParty(t, "a", "psp", "a-1")
	dir := t.TempDir()
	path := filepath.Join(dir, "ring.json")
	write := func(s string) { os.WriteFile(path, []byte(s), 0o600) }
	key := base64.StdEncoding.EncodeToString(p.pub)
	write(`{"participants":[{"id":"a","role":"psp","allow":["/openupi.v1.SwitchService/*"],"keys":[{"id":"a-1","publicKey":"` + key + `"}]}]}`)
	ring, err := LoadRing(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ring.Lookup("a-1"); !ok || ring.Keys() != 1 {
		t.Fatal("not loaded")
	}
	for _, bad := range []string{`{`, `{"participants":[{"id":"a","keyz":[]}]}`, `{"participants":[{"id":"a","keys":[{"id":"k","publicKey":"x"}]}]}`} {
		write(bad)
		if err := ring.Reload(path); err == nil {
			t.Errorf("%q accepted", bad)
		}
		if _, ok := ring.Lookup("a-1"); !ok {
			t.Fatalf("a bad file emptied the ring: %q", bad)
		}
	}
	if err := ring.Reload(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("missing file accepted")
	}
	var empty Ring
	if _, ok := empty.Lookup("x"); ok {
		t.Error("an unloaded ring found a key")
	}
}

func TestEntryAllows(t *testing.T) {
	e := Entry{Allow: []string{"/a/B", "/c/*"}}
	for p, want := range map[string]bool{"/a/B": true, "/a/Bc": false, "/c/": true, "/c/D": true, "/cc/D": false, "": false} {
		if e.Allows(p) != want {
			t.Errorf("%q: %v", p, !want)
		}
	}
	if (Entry{}).Allows("/a") {
		t.Error("no allow-list must allow nothing")
	}
}

func TestPrivateKeyRoundTrip(t *testing.T) {
	p := newParty(t, "a", "psp", "a-1")
	enc := EncodePrivateKey(p.signer.Key)
	k, err := DecodePrivateKey(enc + "\n")
	if err != nil || !bytes.Equal(k, p.signer.Key) {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "!!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := DecodePrivateKey(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	path := filepath.Join(t.TempDir(), "k")
	os.WriteFile(path, []byte(enc), 0o600)
	if s, err := LoadSigner("a-1", path); err != nil || s.KeyID != "a-1" {
		t.Fatal(err)
	}
	if _, err := NewSigner("", p.signer.Key); err == nil {
		t.Error("empty key id")
	}
}

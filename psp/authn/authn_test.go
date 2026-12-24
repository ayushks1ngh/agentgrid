package authn

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPBKDF2Vectors(t *testing.T) { // RFC 7914 section 11 / widely published PBKDF2-HMAC-SHA256 vectors
	for _, c := range []struct {
		iter int
		want string
	}{{1, "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"}, {2, "ae4d0c95af6b46d32d0adff928f06dd02a303f8ef3c251dfd6e2d85a95474c43"}} {
		if got := hex.EncodeToString(pbkdf2(sha256.New, []byte("password"), []byte("salt"), c.iter, 32)); got != c.want {
			t.Errorf("iter %d: got %s", c.iter, got)
		}
	}
}

func TestPasswordHash(t *testing.T) {
	h, _ := HashPassword("correct horse battery", 1000)
	h2, _ := HashPassword("correct horse battery", 1000)
	if h == h2 {
		t.Fatal("two hashes of one password share a salt")
	}
	if !CheckPassword("correct horse battery", h) || CheckPassword("correct horse batterz", h) || CheckPassword("", h) {
		t.Fatal("password check wrong")
	}
	for _, bad := range []string{"", "x", "pbkdf2-sha256$0$aa$bb", "pbkdf2-sha256$1000$!!$!!", "md5$1$aa$bb"} {
		if CheckPassword("x", bad) {
			t.Errorf("malformed hash %q matched", bad)
		}
	}
}

func TestTOTPVectors(t *testing.T) { // RFC 6238 appendix B (SHA-1), last six digits
	secret := []byte("12345678901234567890")
	for unix, want := range map[int64]string{59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037"} {
		if got := TOTPCode(secret, unix/30); got != want {
			t.Errorf("t=%d: got %s want %s", unix, got, want)
		}
	}
}

func TestMatchTOTPWindowAndReplay(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1234567890, 0)
	cur := TOTPStep(now)
	if _, ok := MatchTOTP(secret, TOTPCode(secret, cur), now, 0); !ok {
		t.Fatal("current code refused")
	}
	if _, ok := MatchTOTP(secret, TOTPCode(secret, cur-1), now, 0); !ok {
		t.Fatal("previous step refused (clock drift)")
	}
	if _, ok := MatchTOTP(secret, TOTPCode(secret, cur+2), now, 0); ok {
		t.Fatal("a code two steps ahead was accepted")
	}
	if _, ok := MatchTOTP(secret, TOTPCode(secret, cur-2), now, 0); ok {
		t.Fatal("a code two steps old was accepted")
	}
	if _, ok := MatchTOTP(secret, TOTPCode(secret, cur), now, cur); ok {
		t.Fatal("a used step was accepted again")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef"} {
		if _, ok := MatchTOTP(secret, bad, now, 0); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSealBindsToAccount(t *testing.T) {
	key := make([]byte, 32)
	s, _ := seal(key, []byte("secret"), "a@x.io")
	if got, err := open(key, s, "a@x.io"); err != nil || string(got) != "secret" {
		t.Fatal("round trip failed")
	}
	if _, err := open(key, s, "b@x.io"); err == nil {
		t.Fatal("sealed secret opened for another account")
	}
	if _, err := open(make([]byte, 31), s, "a@x.io"); err == nil {
		t.Fatal("short key accepted")
	}
}

type fixture struct {
	t   *testing.T
	s   *Service
	now time.Time
	st  *MemStore
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, now: time.Unix(1_700_000_000, 0), st: NewMemStore()}
	s, err := New(Config{Key: make([]byte, 32), Iterations: 1000, SecureCookie: true,
		ShopOK: func(id, key string) bool { return id == "shop-1" && key == "sk_good" },
		Now:    func() time.Time { return f.now }}, f.st)
	if err != nil {
		t.Fatal(err)
	}
	f.s = s
	return f
}

func (f *fixture) secret(email string) []byte {
	a, _, _ := f.st.Get(email)
	b, err := open(f.s.cfg.Key, a.TOTPSealed, a.Email)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *fixture) code(email string) string { return TOTPCode(f.secret(email), TOTPStep(f.now)) }

// register signs a person up and confirms their authenticator; it returns the recovery codes.
func (f *fixture) register(email string) []string {
	e, err := f.s.Signup(email, "a long enough password", "shop-1", "sk_good")
	if err != nil {
		f.t.Fatal(err)
	}
	rec, _, _, err := f.s.Confirm(e.Token, f.code(email))
	if err != nil {
		f.t.Fatal(err)
	}
	f.now = f.now.Add(31 * time.Second) // the next code is a new step
	return rec
}

func TestSignupNeedsTheShopsKeyAndAGoodPassword(t *testing.T) {
	f := newFixture(t)
	if _, err := f.s.Signup("a@x.io", "a long enough password", "shop-1", "wrong"); !errors.Is(err, ErrShop) {
		t.Fatalf("wrong API key: %v", err)
	}
	if _, err := f.s.Signup("a@x.io", "a long enough password", "shop-9", "sk_good"); !errors.Is(err, ErrShop) {
		t.Fatalf("wrong shop: %v", err)
	}
	for _, c := range [][2]string{{"not an email", "a long enough password"}, {"a@x.io", "short"}, {"a@x.io", strings.Repeat("x", 129)}, {"long-enough@x.io", "LONG-ENOUGH@x.io"}} {
		if _, err := f.s.Signup(c[0], c[1], "shop-1", "sk_good"); err == nil {
			t.Errorf("%q / %q accepted", c[0], c[1])
		}
	}
	if _, ok, _ := f.st.Get("a@x.io"); ok {
		t.Fatal("a refused signup left an account")
	}
}

func TestNoAccountWorksWithoutAConfirmedSecondFactor(t *testing.T) {
	f := newFixture(t)
	f.s.Signup("a@x.io", "a long enough password", "shop-1", "sk_good")
	if _, err := f.s.Login("a@x.io", "a long enough password"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an account whose authenticator was never confirmed could start a login: %v", err)
	}
}

func TestPasswordAloneOpensNothing(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	ch, err := f.s.Login("a@x.io", "a long enough password")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.s.Session(ch); ok {
		t.Fatal("the challenge token worked as a session")
	}
	if _, _, _, err := f.s.Confirm(ch, f.code("a@x.io")); !errors.Is(err, ErrExpired) {
		t.Fatalf("an mfa challenge was accepted as an enrolment: %v", err)
	}
	sess, tok, err := f.s.Verify(ch, f.code("a@x.io"))
	if err != nil || sess.ShopID != "shop-1" {
		t.Fatalf("verify: %v %+v", err, sess)
	}
	if got, ok := f.s.Session(tok); !ok || got.Email != "a@x.io" {
		t.Fatal("no session after both factors")
	}
	if _, _, err := f.s.Verify(ch, f.code("a@x.io")); err == nil {
		t.Fatal("a challenge was used twice")
	}
}

func TestWrongAnswersAreOneAnswerAndAUnknownEmailIsNotRevealed(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	_, e1 := f.s.Login("a@x.io", "wrong password here")
	_, e2 := f.s.Login("nobody@x.io", "wrong password here")
	if e1 != ErrInvalid || e2 != ErrInvalid {
		t.Fatalf("answers differ: %v / %v", e1, e2)
	}
}

func TestCodeReplayRefused(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	ch, _ := f.s.Login("a@x.io", "a long enough password")
	code := f.code("a@x.io")
	if _, _, err := f.s.Verify(ch, code); err != nil {
		t.Fatal(err)
	}
	ch2, _ := f.s.Login("a@x.io", "a long enough password")
	if _, _, err := f.s.Verify(ch2, code); err == nil {
		t.Fatal("the same code worked twice")
	}
}

func TestRecoveryCodeWorksOnce(t *testing.T) {
	f := newFixture(t)
	rec := f.register("a@x.io")
	if len(rec) != 10 {
		t.Fatalf("recovery codes: %d", len(rec))
	}
	ch, _ := f.s.Login("a@x.io", "a long enough password")
	if _, _, err := f.s.Verify(ch, strings.ToLower(rec[0])); err != nil { // case and dash do not matter
		t.Fatalf("recovery code: %v", err)
	}
	ch, _ = f.s.Login("a@x.io", "a long enough password")
	if _, _, err := f.s.Verify(ch, rec[0]); err == nil {
		t.Fatal("a recovery code worked twice")
	}
	ch, _ = f.s.Login("a@x.io", "a long enough password")
	if _, _, err := f.s.Verify(ch, rec[1]); err != nil {
		t.Fatalf("a second, different code: %v", err)
	}
	a, _, _ := f.st.Get("a@x.io")
	for _, h := range a.Recovery {
		for _, c := range rec {
			if strings.Contains(h, strings.ReplaceAll(c, "-", "")) {
				t.Fatal("a recovery code is stored in the clear")
			}
		}
	}
}

func TestLockAfterTooManyWrongPasswordsAndCodes(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	for i := 0; i < 4; i++ {
		if _, err := f.s.Login("a@x.io", "wrong password here"); err != ErrInvalid {
			t.Fatalf("try %d: %v", i, err)
		}
	}
	if _, err := f.s.Login("a@x.io", "wrong password here"); err != ErrLocked {
		t.Fatalf("not locked after five: %v", err)
	}
	if _, err := f.s.Login("a@x.io", "a long enough password"); err != ErrLocked {
		t.Fatalf("the right password got through a lock: %v", err)
	}
	f.now = f.now.Add(16 * time.Minute)
	ch, err := f.s.Login("a@x.io", "a long enough password")
	if err != nil {
		t.Fatalf("still locked after the wait: %v", err)
	}
	for i := 0; i < 4; i++ {
		f.s.Verify(ch, "000000")
	}
	f.s.Verify(ch, "000000")
	if _, _, err := f.s.Verify(ch, f.code("a@x.io")); err == nil {
		t.Fatal("a challenge survived five wrong codes")
	}
}

func TestChallengeAndSessionExpire(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	ch, _ := f.s.Login("a@x.io", "a long enough password")
	f.now = f.now.Add(6 * time.Minute)
	if _, _, err := f.s.Verify(ch, f.code("a@x.io")); !errors.Is(err, ErrExpired) {
		t.Fatalf("late code: %v", err)
	}
	ch, _ = f.s.Login("a@x.io", "a long enough password")
	_, tok, err := f.s.Verify(ch, f.code("a@x.io"))
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(119 * time.Minute)
	if _, ok := f.s.Session(tok); !ok {
		t.Fatal("session ended early")
	}
	f.now = f.now.Add(121 * time.Minute) // idle for over two hours
	if _, ok := f.s.Session(tok); ok {
		t.Fatal("an idle session survived")
	}
	ch, _ = f.s.Login("a@x.io", "a long enough password")
	f.now = f.now.Add(time.Minute)
	_, tok, _ = f.s.Verify(ch, f.code("a@x.io"))
	for i := 0; i < 14; i++ { // always active, but past twelve hours
		f.now = f.now.Add(time.Hour)
		f.s.Session(tok)
	}
	if _, ok := f.s.Session(tok); ok {
		t.Fatal("a session outlived its absolute limit")
	}
}

func TestSignupOverAConfirmedAccountIsRefused(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	if _, err := f.s.Signup("A@x.io", "another long password", "shop-1", "sk_good"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a second signup took over a confirmed account: %v", err)
	}
	ch, err := f.s.Login("a@x.io", "a long enough password")
	if err != nil {
		t.Fatalf("original password stopped working: %v", err)
	}
	_ = ch
}

func TestFileStoreRoundTripAndMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	st, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(Account{Email: "A@x.io", ShopID: "s", PassHash: "h", Recovery: []string{"r"}}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	st2, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if a, ok, _ := st2.Get("a@x.io"); !ok || a.ShopID != "s" || len(a.Recovery) != 1 {
		t.Fatalf("not read back: %+v", a)
	}
	os.WriteFile(path, []byte("{not json"), 0o600)
	if _, err := OpenFileStore(path); err == nil {
		t.Fatal("a corrupt file was accepted")
	}
}

func post(h http.Handler, path, body string, cookies []*http.Cookie, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestHTTPFlowCookieAndCSRF(t *testing.T) {
	f := newFixture(t)
	mux := http.NewServeMux()
	f.s.Routes(mux)
	f.register("a@x.io")

	w := post(mux, "/auth/login", `{"email":"a@x.io","password":"a long enough password"}`, nil, nil)
	if w.Code != 200 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("login step: %d, cookies %v", w.Code, w.Result().Cookies())
	}
	ch := between(w.Body.String(), `"challenge":"`, `"`)
	w = post(mux, "/auth/verify", `{"token":"`+ch+`","code":"`+f.code("a@x.io")+`"}`, nil, nil)
	if w.Code != 200 {
		t.Fatalf("verify: %d %s", w.Code, w.Body)
	}
	cs := w.Result().Cookies()
	if len(cs) != 1 || !cs[0].HttpOnly || !cs[0].Secure || cs[0].SameSite != http.SameSiteStrictMode || cs[0].Name != CookieName {
		t.Fatalf("session cookie flags: %+v", cs)
	}
	csrf := between(w.Body.String(), `"csrf":"`, `"`)

	r := httptest.NewRequest("GET", "/x", nil)
	r.AddCookie(cs[0])
	if _, ok := f.s.FromRequest(r); !ok {
		t.Fatal("GET with the cookie refused")
	}
	for name, hdr := range map[string]map[string]string{"no csrf": nil, "wrong csrf": {"X-CSRF": "nope"}, "other origin": {"X-CSRF": csrf, "Origin": "https://evil.example"}} {
		r := httptest.NewRequest("POST", "/x", nil)
		r.AddCookie(cs[0])
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		if _, ok := f.s.FromRequest(r); ok {
			t.Errorf("%s: a change was accepted", name)
		}
	}
	r = httptest.NewRequest("POST", "/x", nil)
	r.AddCookie(cs[0])
	r.Header.Set("X-CSRF", csrf)
	if _, ok := f.s.FromRequest(r); !ok {
		t.Fatal("a change with the token was refused")
	}

	post(mux, "/auth/logout", `{}`, cs, nil) // no CSRF token: must not end the session
	r = httptest.NewRequest("GET", "/x", nil)
	r.AddCookie(cs[0])
	if _, ok := f.s.FromRequest(r); !ok {
		t.Fatal("a logout without the CSRF token ended the session")
	}
	if w := post(mux, "/auth/logout", `{}`, cs, map[string]string{"X-CSRF": csrf}); w.Code != 200 {
		t.Fatalf("logout: %d", w.Code)
	}
	r = httptest.NewRequest("GET", "/x", nil)
	r.AddCookie(cs[0])
	if _, ok := f.s.FromRequest(r); ok {
		t.Fatal("the session survived logout")
	}
}

func TestHTTPRefusesWhatItShould(t *testing.T) {
	f := newFixture(t)
	mux := http.NewServeMux()
	f.s.Routes(mux)
	if w := post(mux, "/auth/login", `{"email":"a@x.io","password":"x"}`, nil, map[string]string{"Content-Type": "text/plain"}); w.Code != 403 {
		t.Errorf("non-JSON: %d", w.Code)
	}
	if w := post(mux, "/auth/login", `{"email":"a@x.io","password":"x"}`, nil, map[string]string{"Origin": "https://evil.example"}); w.Code != 403 {
		t.Errorf("other origin: %d", w.Code)
	}
	if w := post(mux, "/auth/login", `{"email":"a@x.io","password":"x","extra":1}`, nil, nil); w.Code != 400 {
		t.Errorf("unknown field: %d", w.Code)
	}
	if w := post(mux, "/auth/login", `{"email":"a@x.io","password":"`+strings.Repeat("x", 20000)+`"}`, nil, nil); w.Code != 400 {
		t.Errorf("oversize body: %d", w.Code)
	}
	r := httptest.NewRequest("GET", "/auth/me", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != 401 || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("me without a session: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
}

func TestPerAddressLimit(t *testing.T) {
	f := newFixture(t)
	mux := http.NewServeMux()
	f.s.Routes(mux)
	var last int
	for i := 0; i < 31; i++ {
		last = post(mux, "/auth/login", `{"email":"a@x.io","password":"x"}`, nil, nil).Code
	}
	if last != 429 {
		t.Fatalf("31st try from one address: %d", last)
	}
	f.now = f.now.Add(61 * time.Second)
	if w := post(mux, "/auth/login", `{"email":"a@x.io","password":"x"}`, nil, nil); w.Code == 429 {
		t.Fatal("limit did not lift")
	}
}

func between(s, a, b string) string {
	i := strings.Index(s, a)
	if i < 0 {
		return ""
	}
	s = s[i+len(a):]
	return s[:strings.Index(s, b)]
}

// downStore fails every read, as a database would when it is unreachable.
type downStore struct{ *MemStore }

func (downStore) Get(string) (Account, bool, error)   { return Account{}, false, errors.New("db down") }
func (downStore) BySub(string) (Account, bool, error) { return Account{}, false, errors.New("db down") }
func (downStore) ByPasskey(string) (Account, bool, error) {
	return Account{}, false, errors.New("db down")
}

func TestAnUnreadableStoreRefusesSignInAndNeverLooksLikeAFreeEmail(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	f.s.store = downStore{f.st}
	if _, err := f.s.Signup("a@x.io", "another long password", "shop-1", "sk_good"); err == nil {
		t.Fatal("a sign-up went ahead while the store could not be read")
	}
	if a, _, _ := f.st.Get("a@x.io"); !a.TOTPConfirmed || !CheckPassword("a long enough password", a.PassHash) {
		t.Fatal("the confirmed account was overwritten")
	}
	if _, err := f.s.Login("a@x.io", "a long enough password"); err == nil {
		t.Fatal("signed in while the store could not be read")
	}
}

type downSessions struct{ *MemSessions }

func (downSessions) PutSession(string, SessionRecord) error { return errors.New("db down") }
func (downSessions) GetSession(string) (SessionRecord, bool, error) {
	return SessionRecord{}, false, errors.New("db down")
}

func TestAnUnreadableSessionStoreSignsNoOneInAndLosesNoRecoveryCodes(t *testing.T) {
	f := newFixture(t)
	f.s.cfg.Sessions = downSessions{NewMemSessions()}
	e, _ := f.s.Signup("a@x.io", "a long enough password", "shop-1", "sk_good")
	if rec, _, _, err := f.s.Confirm(e.Token, f.code("a@x.io")); err == nil || rec != nil {
		t.Fatal("enrolment finished without a session")
	}
	if a, _, _ := f.st.Get("a@x.io"); a.TOTPConfirmed {
		t.Fatal("the account was left confirmed with its recovery codes never shown")
	}
	if _, ok := f.s.Session("anything"); ok {
		t.Fatal("a session read from a failing store")
	}
}

func TestSessionsLiveInTheStoreUnderTheirDigest(t *testing.T) {
	f := newFixture(t)
	ms := NewMemSessions()
	f.s.cfg.Sessions = ms
	f.register("a@x.io")
	ch, _ := f.s.Login("a@x.io", "a long enough password")
	_, tok, err := f.s.Verify(ch, f.code("a@x.io"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ms.m[tok]; ok {
		t.Fatal("the session token itself is a key in the store")
	}
	if _, ok := ms.m[digestOf(tok)]; !ok {
		t.Fatal("the session is not in the store")
	}
	// A second service over the same store (another replica) accepts the cookie.
	other, _ := New(Config{Key: make([]byte, 32), Iterations: 1000, ShopOK: f.s.cfg.ShopOK, Now: f.s.cfg.Now, Sessions: ms}, f.st)
	if sess, ok := other.Session(tok); !ok || sess.Email != "a@x.io" {
		t.Fatal("another replica did not accept the session")
	}
	other.Logout(tok)
	if _, ok := f.s.Session(tok); ok {
		t.Fatal("a logout on one replica did not end the session on the other")
	}
}

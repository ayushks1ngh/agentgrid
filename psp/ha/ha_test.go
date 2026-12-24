package ha

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// memLease is a lease in memory, with a switch that makes it unreachable for one holder.
type memLease struct {
	mu      sync.Mutex
	holder  string
	address string
	until   time.Time
	cut     map[string]bool
}

var errCut = errors.New("database unreachable")

func (l *memLease) Acquire(_ context.Context, h, addr string, ttl time.Duration) (bool, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cut[h] {
		return false, "", errCut
	}
	if time.Now().Before(l.until) {
		return false, l.address, nil
	}
	l.holder, l.address, l.until = h, addr, time.Now().Add(ttl)
	return true, addr, nil
}

func (l *memLease) Renew(_ context.Context, h string, ttl time.Duration) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cut[h] {
		return false, errCut
	}
	if l.holder != h {
		return false, nil
	}
	l.until = time.Now().Add(ttl)
	return true, nil
}

func (l *memLease) Release(_ context.Context, h string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.holder == h {
		l.holder, l.address, l.until = "", "", time.Time{}
	}
	return nil
}

func (l *memLease) setCut(h string, v bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cut == nil {
		l.cut = map[string]bool{}
	}
	l.cut[h] = v
}

type copyOf struct {
	*Node
	srv  *httptest.Server
	stop context.CancelFunc
	err  chan error
	led  atomic.Int32
}

const ttl = 600 * time.Millisecond

// start runs one copy on its own loopback address and a port all copies share, as pods do.
func start(t *testing.T, l Lease, ip, port string, next http.Handler) *copyOf {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, port))
	if err != nil {
		t.Skipf("no second loopback address here: %v", err)
	}
	_, port, _ = net.SplitHostPort(ln.Addr().String())
	c := &copyOf{err: make(chan error, 1)}
	c.Node = New(Config{Lease: l, Address: ip, TTL: ttl, Hold: 5 * time.Second, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Lead: func(context.Context) error { c.led.Add(1); return nil }})
	c.srv = httptest.NewUnstartedServer(c.Handler(Peer{Scheme: "http", Port: port}, next))
	c.srv.Listener.Close()
	c.srv.Listener = ln
	c.srv.Start()
	ctx, cancel := context.WithCancel(context.Background())
	c.stop = cancel
	go func() { c.err <- c.Run(ctx) }()
	t.Cleanup(func() { cancel(); c.srv.Close(); _ = c.Release(context.Background()) })
	return c
}

func (c *copyOf) port() string {
	_, p, _ := net.SplitHostPort(c.srv.Listener.Addr().String())
	return p
}

func says(who string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		io.WriteString(w, who+" "+r.Host+" "+r.Header.Get("X-Signature")+" "+string(b))
	})
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatal("never: " + what)
}

func call(t *testing.T, c *copyOf, body string) (int, string) {
	t.Helper()
	r, _ := http.NewRequest("POST", c.srv.URL+"/x", strings.NewReader(body))
	r.Host = "shop.example"
	r.Header.Set("X-Signature", "sig")
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func pair(t *testing.T) (*memLease, *copyOf, *copyOf) {
	t.Helper()
	l := &memLease{}
	a := start(t, l, "127.0.0.1", "0", says("a"))
	eventually(t, "a leads", a.Leading)
	return l, a, start(t, l, "127.0.0.2", a.port(), says("b"))
}

func TestAStandbyPassesRequestsOnUnchanged(t *testing.T) {
	_, _, b := pair(t)
	if code, got := call(t, b, "hello"); code != 200 || got != "a shop.example sig hello" {
		t.Fatalf("through the standby: %d %q", code, got)
	}
	big := strings.Repeat("x", maxHeld+10)
	if code, got := call(t, b, big); code != 200 || got != "a shop.example sig "+big {
		t.Fatalf("a large body: %d, %d bytes", code, len(got))
	}
	if b.led.Load() != 0 {
		t.Fatal("the standby loaded state and started work")
	}
}

func TestACleanStopHandsOverAndRequestsOnlyWait(t *testing.T) {
	_, a, b := pair(t)
	a.stop()
	a.srv.Close() // refuses connections, as a stopping process does
	got := make(chan string, 1)
	go func() { _, s := call(t, b, "during"); got <- s }()
	if err := a.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := <-got; s != "b shop.example sig during" {
		t.Fatalf("a request in the changeover: %q", s)
	}
}

func TestADeadLeaderIsReplacedWhenItsLeaseRunsOut(t *testing.T) {
	l, a, b := pair(t)
	l.setCut(a.id, true) // it can no longer renew, and it does not say goodbye
	a.srv.Close()
	if code, s := call(t, b, "after"); code != 200 || !strings.HasPrefix(s, "b ") {
		t.Fatalf("after the takeover: %d %q", code, s)
	}
	l.setCut(a.id, false)
	if err := <-a.err; !errors.Is(err, ErrReplaced) {
		t.Fatalf("the replaced leader must stop, got %v", err)
	}
}

func TestALeaderCutOffFromTheDatabaseStopsServingAndCarriesOnIfNobodyTookOver(t *testing.T) {
	l := &memLease{}
	a := start(t, l, "127.0.0.1", "0", says("a"))
	eventually(t, "a leads", a.Leading)
	l.setCut(a.id, true)
	eventually(t, "a stops serving", func() bool { return !a.Leading() })
	l.setCut(a.id, false)
	if code, s := call(t, a, "again"); code != 200 || !strings.HasPrefix(s, "a ") {
		t.Fatalf("%d %q", code, s)
	}
	if a.led.Load() != 1 {
		t.Fatal("the state was loaded a second time over the first")
	}
}

func TestTwoStandbysNeverPassARequestRound(t *testing.T) {
	l := &memLease{holder: "gone", address: "127.0.0.2", until: time.Now().Add(700 * time.Millisecond)} // points at b, which does not lead
	a := start(t, l, "127.0.0.1", "0", says("a"))
	b := start(t, l, "127.0.0.2", a.port(), says("b"))
	code, s := call(t, a, "x")
	if code != 200 || !(strings.HasPrefix(s, "a ") || strings.HasPrefix(s, "b ")) {
		t.Fatalf("%d %q", code, s)
	}
	if a.Leading() == b.Leading() {
		t.Fatal("exactly one must lead")
	}
}

func TestARequestTheLeaderMayHaveTakenIsNotSentAgain(t *testing.T) {
	l := &memLease{}
	var got atomic.Int32
	a := start(t, l, "127.0.0.1", "0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Add(1)
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close() // dies while answering
	}))
	eventually(t, "a leads", a.Leading)
	b := start(t, l, "127.0.0.2", a.port(), says("b"))
	if code, _ := call(t, b, "pay"); code != http.StatusBadGateway || got.Load() != 1 {
		t.Fatalf("want one try and 502, got %d after %d", code, got.Load())
	}
}

func TestALeavingLeaderTurnsOtherCopiesAwayButServesItsOwn(t *testing.T) {
	_, a, b := pair(t)
	if _, s := call(t, b, "1"); !strings.HasPrefix(s, "a ") {
		t.Fatal(s)
	}
	got := make(chan string, 1)
	go a.Leave()
	eventually(t, "a is leaving", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.leaving })
	go func() { _, s := call(t, b, "2"); got <- s }()
	if _, s := call(t, a, "3"); !strings.HasPrefix(s, "a ") {
		t.Fatalf("a request made to it directly: %q", s)
	}
	select {
	case s := <-got:
		t.Fatalf("the standby did not wait: %q", s)
	case <-time.After(200 * time.Millisecond):
	}
	a.stop()
	a.srv.Close()
	_ = a.Release(context.Background())
	if s := <-got; !strings.HasPrefix(s, "b ") {
		t.Fatalf("the held request: %q", s)
	}
}

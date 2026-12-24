// Package ha runs several copies of one PSP as a leader and its standbys (ADR-109).
//
// The PSP keeps its working state in memory and its record in the database, so one copy at a time
// may act. The copies agree on which through a lease in that same database. Every copy takes
// requests: the leader serves them, a standby passes them to the leader, and while nobody leads they
// wait. A leader that stops cleanly hands over at once; one that dies is replaced when its lease
// runs out. What a replaced leader still tries to write is refused by the store, not by a clock.
package ha

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"
)

// Lease says which copy leads. Acquire also has to make the store refuse writes of earlier leaders.
type Lease interface {
	Acquire(ctx context.Context, holder, address string, ttl time.Duration) (won bool, leader string, err error)
	Renew(ctx context.Context, holder string, ttl time.Duration) (still bool, err error)
	Release(ctx context.Context, holder string) error
}

// Config wires one copy.
type Config struct {
	Lease   Lease
	Address string        // the host or IP other copies reach this one at
	TTL     time.Duration // how long a dead leader blocks the others; default 6s
	Hold    time.Duration // how long a request waits for a leader; default TTL + 6s
	// Lead loads the state and starts the background work. It runs once, when this copy first leads,
	// before any request is served; ctx ends when the copy stops.
	Lead func(ctx context.Context) error
	Log  *slog.Logger
}

// Node is one copy.
type Node struct {
	cfg Config
	id  string

	mu      sync.Mutex
	changed chan struct{} // closed and replaced whenever the fields below change
	leader  string        // who leads, when it is not this copy
	loaded  bool          // Lead has finished
	until   time.Time     // this copy may act until then (its own monotonic clock)
	done    chan struct{} // closed by Release
	leaving bool          // Leave was called
	avoid   string        // a copy that said it does not lead, or is about to stop
	avoidTo time.Time
}

// ErrReplaced means another copy leads now, so what this one has in memory is out of date.
var ErrReplaced = errors.New("ha: another copy has taken over")

const (
	forwardedHeader = "X-Agentgrid-Forwarded" // set by a standby, so a request is passed on once at most
	notLeaderHeader = "X-Agentgrid-Not-Leader"
	maxHeld         = 1 << 20 // a larger body is streamed, and so cannot be sent a second time
)

func New(cfg Config) *Node {
	if cfg.TTL <= 0 {
		cfg.TTL = 6 * time.Second
	}
	if cfg.Hold <= 0 {
		cfg.Hold = cfg.TTL + 6*time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return &Node{cfg: cfg, id: hex.EncodeToString(b), changed: make(chan struct{})}
}

func (n *Node) set(f func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	f()
	close(n.changed)
	n.changed = make(chan struct{})
}

// Leading reports whether this copy serves requests itself now.
func (n *Node) Leading() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.loaded && time.Now().Before(n.until)
}

// Run competes for the lease and keeps it until ctx ends, then returns nil without giving the lease
// up: call Release once requests and background work have finished. Any error means that this
// process must exit and start again: its memory no longer matches the store.
func (n *Node) Run(ctx context.Context) error {
	if err := n.wait(ctx); err != nil || ctx.Err() != nil {
		return err
	}
	lost := make(chan error, 1)
	keep, stop := context.WithCancel(context.WithoutCancel(ctx)) // the lease outlives ctx: work is still finishing
	go func() { lost <- n.keep(keep) }()
	n.cfg.Log.Info("leading", "copy", n.id)
	if err := n.cfg.Lead(ctx); err != nil {
		stop()
		<-lost
		_ = n.Release(context.WithoutCancel(ctx))
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	n.set(func() { n.loaded = true })
	go func() { <-n.released(); stop() }()
	select {
	case err := <-lost:
		stop()
		return err
	case <-ctx.Done():
		return nil
	}
}

// wait returns once this copy has the lease, or ctx ends.
func (n *Node) wait(ctx context.Context) error {
	for {
		asked := time.Now()
		c, cancel := context.WithTimeout(ctx, n.cfg.TTL/2)
		won, leader, err := n.cfg.Lease.Acquire(c, n.id, n.cfg.Address, n.cfg.TTL)
		cancel()
		switch {
		case err != nil:
			if ctx.Err() == nil {
				n.cfg.Log.Warn("could not ask for the lease", "why", err.Error())
			}
		case won:
			n.set(func() { n.leader, n.until = "", asked.Add(n.cfg.TTL) })
			return nil
		default:
			n.mu.Lock()
			same := n.leader == leader
			n.mu.Unlock()
			if !same {
				n.set(func() { n.leader = leader })
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(n.cfg.TTL / 6):
		}
	}
}

// keep renews the lease. If the database cannot be reached for a whole TTL this copy stops serving,
// and carries on if it finds that nobody took over meanwhile.
func (n *Node) keep(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(n.cfg.TTL / 3):
		}
		asked := time.Now()
		c, cancel := context.WithTimeout(ctx, n.cfg.TTL/3)
		still, err := n.cfg.Lease.Renew(c, n.id, n.cfg.TTL)
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			n.cfg.Log.Warn("could not renew the lease", "why", err.Error())
		case !still:
			n.set(func() { n.until = time.Time{} })
			return ErrReplaced
		default:
			n.set(func() { n.until = asked.Add(n.cfg.TTL) })
		}
	}
}

func (n *Node) released() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.done == nil {
		n.done = make(chan struct{})
	}
	return n.done
}

// drain is how long a leader that is stopping turns other copies away before it closes its ports.
const drain = 500 * time.Millisecond

// Leave is the first step of a clean stop: other copies are told to wait for the next leader. It
// returns when they have had time to hear it, so that none has a request on a connection that is then
// closed, which it could not tell from a leader that died while working on it. Requests that reach
// this copy directly are still served.
func (n *Node) Leave() {
	n.mu.Lock()
	n.leaving = true
	leads := n.loaded
	n.mu.Unlock()
	if leads {
		time.Sleep(drain)
	}
}

// Release hands the lease over. Nothing of this copy may still be working when it is called.
func (n *Node) Release(ctx context.Context) error {
	done := n.released()
	n.mu.Lock()
	select {
	case <-done:
	default:
		close(n.done)
	}
	n.until = time.Time{}
	n.mu.Unlock()
	return n.cfg.Lease.Release(ctx, n.id)
}

// Peer is how this copy reaches the same port of another one.
type Peer struct {
	Scheme string // http or https
	Port   string
	// Transport defaults to plain HTTP. Its TLS settings must name the certificate all copies share.
	Transport *http.Transport
}

// Handler serves next when this copy leads and passes requests on when it does not.
func (n *Node) Handler(p Peer, next http.Handler) http.Handler {
	t := p.Transport
	if t == nil {
		t = http.DefaultTransport.(*http.Transport).Clone()
	}
	t.Proxy = nil
	t.DialContext = (&net.Dialer{Timeout: time.Second, KeepAlive: 15 * time.Second}).DialContext // a dead pod does not refuse, it is silent
	t.MaxIdleConnsPerHost = 64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.serve(w, r, p, t, next) })
}

func (n *Node) serve(w http.ResponseWriter, r *http.Request, p Peer, t *http.Transport, next http.Handler) {
	var body []byte
	read := false
	giveUp := time.NewTimer(n.cfg.Hold)
	defer giveUp.Stop()
	for {
		n.mu.Lock()
		forwarded := r.Header.Get(forwardedHeader) != ""
		leading, leader, changed := n.loaded && time.Now().Before(n.until) && !(n.leaving && forwarded), n.leader, n.changed
		if leader == n.avoid && time.Now().Before(n.avoidTo) {
			leader = ""
		}
		n.mu.Unlock()
		if leading {
			next.ServeHTTP(w, r)
			return
		}
		if forwarded { // the sender will ask again, and may know better by then
			w.Header().Set(notLeaderHeader, "1")
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if !read {
			read = true
			b, err := io.ReadAll(io.LimitReader(r.Body, maxHeld+1))
			if err != nil {
				http.Error(w, "the request could not be read", http.StatusBadRequest)
				return
			}
			body = b
			if len(b) > maxHeld {
				r.Body = struct {
					io.Reader
					io.Closer
				}{io.MultiReader(bytes.NewReader(b), r.Body), r.Body}
			}
		}
		if len(body) <= maxHeld {
			r.Body = io.NopCloser(bytes.NewReader(body)) // afresh: a failed attempt closes it
		}
		if leader != "" && n.forward(w, r, p, t, leader, body) {
			return
		}
		select {
		case <-changed:
		case <-time.After(100 * time.Millisecond):
		case <-r.Context().Done():
			return
		case <-giveUp.C:
			w.Header().Set("Retry-After", "2")
			http.Error(w, "the service is changing over; try again in a moment", http.StatusServiceUnavailable)
			return
		}
	}
}

var errNotLeader = errors.New("not the leader")

// forward passes the request to the leader and reports whether it was dealt with. It was not if the
// connection was never made or the other copy said it does not lead: then nothing has been done and
// the same request may be sent again. Any other failure leaves that unknown, so the caller is told
// that, exactly as when a single copy dies while it is answering.
func (n *Node) forward(w http.ResponseWriter, r *http.Request, p Peer, t *http.Transport, leader string, body []byte) bool {
	again := false
	small := len(body) <= maxHeld
	target := &url.URL{Scheme: p.Scheme, Host: net.JoinHostPort(leader, p.Port)}
	rp := &httputil.ReverseProxy{
		Transport: t,
		ErrorLog:  slog.NewLogLogger(n.cfg.Log.Handler(), slog.LevelDebug),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host // shops' own domains are told apart by it
			for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded"} {
				if v := pr.In.Header[h]; v != nil {
					pr.Out.Header[h] = v
				}
			}
			pr.Out.Header.Set(forwardedHeader, "1")
			if small {
				pr.Out.Body, pr.Out.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
				if len(body) == 0 {
					pr.Out.Body = http.NoBody
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.Header.Get(notLeaderHeader) != "" {
				n.mu.Lock()
				n.avoid, n.avoidTo = leader, time.Now().Add(2*drain)
				n.mu.Unlock()
				return errNotLeader
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			var op *net.OpError
			if small && (errors.Is(err, errNotLeader) || errors.As(err, &op) && op.Op == "dial") {
				again = true
				return
			}
			http.Error(w, "No answer came back. This may have gone through: check before you try again.", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
	return !again
}

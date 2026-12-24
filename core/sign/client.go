package sign

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"time"
)

// Transport signs outgoing `/openupi.` requests and verifies the response. A
// response that is unsigned, wrongly signed, stale, or from the wrong sender
// comes back as an error, never as a reply: to the caller it is a lost reply,
// which the switch already treats as DEEMED or retries (ADR-023).
type Transport struct {
	Base   http.RoundTripper // default http.DefaultTransport
	Signer *Signer
	Ring   KeyRing
	// ExpectPeer, if set, is the one participant allowed to answer; ExpectRole
	// does the same for a role (several cells behind a router share one role).
	// If both are empty any participant in the ring may answer.
	ExpectPeer string
	ExpectRole string
	Window     time.Duration
	Now        func() time.Time
}

func (t *Transport) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Transport) base() http.RoundTripper {
	if t.Base != nil {
		return t.Base
	}
	return http.DefaultTransport
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(req.URL.Path, PathPrefix) {
		return t.base().RoundTrip(req)
	}
	var body []byte
	if req.Body != nil {
		b, err := io.ReadAll(io.LimitReader(req.Body, MaxBody+1))
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		if len(b) > MaxBody {
			return nil, &Error{Reason: Malformed, Detail: "request too large"}
		}
		body = b
	}
	out := req.Clone(req.Context())
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	// Keep headers a router passed on: a signature already on the request is
	// the original sender's and must reach the cell unchanged.
	if out.Header.Get(HeaderSig) == "" {
		t.Signer.SignRequest(out.Header, req.Method, req.URL.Path, body, t.now())
	}
	reqSig := out.Header.Get(HeaderSig)

	resp, err := t.base().RoundTrip(out)
	if err != nil {
		return nil, err
	}
	rb, err := io.ReadAll(io.LimitReader(resp.Body, MaxBody+1))
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	if len(rb) > MaxBody {
		return nil, &Error{Reason: Malformed, Detail: "response too large"}
	}
	v := verifier{ring: t.Ring, window: t.Window, now: t.Now}
	e, _, err := v.check(resp.Header, func(keyID string, ts int64) []byte {
		return responseInput(resp.StatusCode, keyID, ts, reqSig, rb)
	})
	if err != nil {
		if ReasonOf(err) == Missing {
			err = &Error{Reason: Unsigned}
		}
		return nil, err
	}
	if (t.ExpectPeer != "" && e.Participant != t.ExpectPeer) || (t.ExpectRole != "" && e.Role != t.ExpectRole) {
		return nil, &Error{Reason: WrongPeer}
	}
	resp.Body = io.NopCloser(bytes.NewReader(rb))
	resp.ContentLength = int64(len(rb))
	return resp, nil
}

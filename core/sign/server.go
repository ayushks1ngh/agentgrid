package sign

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"time"
)

// Server verifies signed requests and signs the responses. Wrap the handler
// that serves `/openupi.` procedures; other paths pass through untouched.
type Server struct {
	Ring   KeyRing
	Signer *Signer       // signs every response, including refusals
	Window time.Duration // default 5 minutes
	Now    func() time.Time
	// OnReject is told why a request was refused. It must not block.
	OnReject func(r *http.Request, reason Reason)
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) Middleware(next http.Handler) http.Handler {
	v := verifier{ring: s.Ring, window: s.Window, now: s.Now}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, PathPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
		if err != nil || len(body) > MaxBody {
			s.refuse(w, r, "", http.StatusRequestEntityTooLarge, Malformed, body)
			return
		}
		reqSig := r.Header.Get(HeaderSig)
		e, _, err := v.check(r.Header, func(keyID string, ts int64) []byte {
			return requestInput(r.Method, r.URL.Path, keyID, ts, body)
		})
		if err != nil {
			s.refuse(w, r, reqSig, http.StatusUnauthorized, ReasonOf(err), body)
			return
		}
		if !e.Allows(r.URL.Path) {
			s.refuse(w, r, reqSig, http.StatusForbidden, Forbidden, body)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r = r.WithContext(WithSender(r.Context(), Sender{Participant: e.Participant, Role: e.Role, KeyID: e.KeyID}))

		rec := &recorder{header: http.Header{}, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.write(w, rec.header, rec.status, reqSig, rec.buf.Bytes())
	})
}

// refuse answers a request the middleware rejected, signed, so the caller can
// tell a real refusal from a forged one.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, reqSig string, status int, reason Reason, _ []byte) {
	if s.OnReject != nil {
		s.OnReject(r, reason)
	}
	msg := "unauthenticated"
	if status == http.StatusForbidden {
		msg = "forbidden"
	}
	h := http.Header{"Content-Type": {"text/plain; charset=utf-8"}}
	s.write(w, h, status, reqSig, []byte(msg+"\n"))
}

func (s *Server) write(w http.ResponseWriter, h http.Header, status int, reqSig string, body []byte) {
	out := w.Header()
	for k, v := range h {
		out[k] = v
	}
	// A recorded Content-Length would be stale if the handler changed its mind; set ours.
	out.Del("Content-Length")
	s.Signer.SignResponse(out, status, reqSig, body, s.now())
	w.WriteHeader(status)
	w.Write(body)
}

// recorder buffers one response so it can be signed.
type recorder struct {
	header http.Header
	status int
	wrote  bool
	buf    bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) WriteHeader(code int) {
	if !r.wrote {
		r.status, r.wrote = code, true
	}
}
func (r *recorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.buf.Write(b)
}

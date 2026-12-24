// Package cellrouter lets a PSP talk to many cells through one address
// (ADR-004). A transaction id carries its cell (ADR-011), so the router needs
// no lookup table and holds no state: it reads the cell from the id and
// forwards the call to that cell's switch.
//
// It is a byte-level proxy, not a ConnectRPC service. It reads the transaction
// id out of the request body without decoding the message, then sends the same
// bytes and headers on and returns the cell's answer as it came, status,
// headers and body. That keeps a participant's signature (ADR-023) valid
// across the hop, for replies and for error replies alike; a router that
// decoded and re-encoded messages would break it.
package cellrouter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"

	"github.com/ayushks1ngh/npci/core/txnid"
	"google.golang.org/protobuf/encoding/protowire"
)

// SwitchPrefix is the only path the router serves.
const SwitchPrefix = "/openupi.v1.SwitchService/"

// maxBody bounds what is read to find the id.
const maxBody = 4 << 20

// Router forwards calls to the cell named in each request's transaction id.
type Router struct {
	cells map[txnid.Cell]*httputil.ReverseProxy
	log   *slog.Logger
}

var _ http.Handler = (*Router)(nil)

// New builds a router over cell to base URL.
func New(urls map[txnid.Cell]string, rt http.RoundTripper, log *slog.Logger) (*Router, error) {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	r := &Router{cells: map[txnid.Cell]*httputil.ReverseProxy{}, log: log}
	for cell, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("cellrouter: cell %d: %q is not a URL", cell, raw)
		}
		cell := cell
		p := httputil.NewSingleHostReverseProxy(u)
		if rt != nil {
			p.Transport = rt
		}
		p.ErrorHandler = func(w http.ResponseWriter, req *http.Request, err error) {
			log.Warn("cell unreachable", "cell", uint16(cell), "error", err.Error())
			connectError(w, http.StatusServiceUnavailable, "unavailable", fmt.Sprintf("cell %d is not answering", cell))
		}
		r.cells[cell] = p
	}
	return r, nil
}

// Cells lists the cells this router serves, in order.
func (r *Router) Cells() []txnid.Cell {
	out := make([]txnid.Cell, 0, len(r.cells))
	for c := range r.cells {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, SwitchPrefix) {
		connectError(w, http.StatusNotFound, "not_found", "no such procedure")
		return
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		connectError(w, http.StatusRequestEntityTooLarge, "resource_exhausted", "request too large")
		return
	}
	ct, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	raw, ok := headerTxnID(ct, body)
	if !ok {
		if ct != "application/proto" && ct != "application/json" {
			connectError(w, http.StatusUnsupportedMediaType, "invalid_argument", "unary application/proto or application/json only")
			return
		}
		connectError(w, http.StatusBadRequest, "invalid_argument", "bad txn_id")
		return
	}
	id, err := txnid.Parse(raw)
	if err != nil {
		connectError(w, http.StatusBadRequest, "invalid_argument", "bad txn_id")
		return
	}
	p, ok := r.cells[id.Cell()]
	if !ok {
		r.log.Warn("no cell for transaction", "cell", uint16(id.Cell()))
		// Not "not found": a PSP reads that as "this payment does not exist", and the
		// payment may exist in a cell this router was not told about.
		connectError(w, http.StatusServiceUnavailable, "unavailable", fmt.Sprintf("no cell %d behind this router", id.Cell()))
		return
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	p.ServeHTTP(w, req)
}

// headerTxnID finds header.txn_id in a request body. Every request message
// has `Header header = 1`, and Header has `string txn_id = 2`.
func headerTxnID(contentType string, body []byte) (string, bool) {
	switch contentType {
	case "application/json":
		var m struct {
			Header struct {
				TxnID  string `json:"txnId"`
				TxnID2 string `json:"txn_id"`
			} `json:"header"`
		}
		if json.Unmarshal(body, &m) != nil {
			return "", false
		}
		if m.Header.TxnID != "" {
			return m.Header.TxnID, true
		}
		return m.Header.TxnID2, m.Header.TxnID2 != ""
	case "application/proto":
		// A repeated message field is merged by a protobuf parser, and
		// concatenating the encodings is a merge, so join every occurrence of
		// the header and then take the last txn_id in it: the cell must be
		// chosen from the same id the receiving switch will decode.
		hdr, ok := field(body, 1, true)
		if !ok {
			return "", false
		}
		id, ok := field(hdr, 2, false)
		return string(id), ok && len(id) > 0
	}
	return "", false
}

// field returns a length-delimited field: the last occurrence, or with merge
// the concatenation of all of them.
func field(b []byte, num protowire.Number, merge bool) ([]byte, bool) {
	var out []byte
	found := false
	for len(b) > 0 {
		n, typ, l := protowire.ConsumeTag(b)
		if l < 0 {
			return nil, false
		}
		b = b[l:]
		if n == num && typ == protowire.BytesType {
			v, l := protowire.ConsumeBytes(b)
			if l < 0 {
				return nil, false
			}
			if merge {
				out = append(out, v...)
			} else {
				out = v
			}
			found, b = true, b[l:]
			continue
		}
		l = protowire.ConsumeFieldValue(n, typ, b)
		if l < 0 {
			return nil, false
		}
		b = b[l:]
	}
	return out, found
}

// connectError writes an error the way a Connect unary handler does, so a
// Connect client maps it to the right code.
func connectError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := json.Marshal(map[string]string{"code": code, "message": msg})
	w.Write(b)
}

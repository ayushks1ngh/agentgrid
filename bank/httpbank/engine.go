package httpbank

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Config builds a Gateway.
type Config struct {
	Spec Spec
	// BaseURL is the bank's API root, set by whoever deploys the gateway, never
	// by the spec (so a spec cannot point the gateway somewhere else).
	BaseURL string
	// Client is optional; its redirects are always refused.
	Client *http.Client
	// Secret resolves Auth.CredentialRef.
	Secret func(ref string) (string, bool)
	// AllowHost, if set, must approve the base URL's host.
	AllowHost func(host string) bool
}

// Gateway is the bank side of the protocol, backed by a bank's HTTP API.
type Gateway struct {
	spec   Spec
	base   *url.URL
	client *http.Client
	secret string
}

// ErrUnmapped is returned (as a lost reply, never a decline) when the bank
// answered in a way the spec does not describe.
var ErrUnmapped = errors.New("httpbank: the bank's reply is not one the spec describes")

const maxReply = 1 << 20

// New validates the spec and the base URL and returns a Gateway.
func New(cfg Config) (*Gateway, error) {
	if err := cfg.Spec.Validate(); err != nil {
		return nil, err
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("httpbank: the base URL must be http(s)://host[/prefix] with no credentials, query or fragment")
	}
	if cfg.AllowHost != nil && !cfg.AllowHost(u.Hostname()) {
		return nil, fmt.Errorf("httpbank: host %q is not allowed", u.Hostname())
	}
	g := &Gateway{spec: cfg.Spec, base: u}
	if cfg.Spec.Auth.Type != "none" {
		v, ok := "", false
		if cfg.Secret != nil {
			v, ok = cfg.Secret(cfg.Spec.Auth.CredentialRef)
		}
		if !ok || v == "" || strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("httpbank: the secret %s is not available", cfg.Spec.Auth.CredentialRef)
		}
		g.secret = v
	}
	timeout := time.Duration(cfg.Spec.TimeoutMs) * time.Millisecond
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	cl := http.Client{Timeout: timeout}
	if cfg.Client != nil {
		cl = *cfg.Client
		cl.Timeout = timeout
	}
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	g.client = &cl
	return g, nil
}

type vars map[string]any

func (v vars) str(name string) string {
	switch x := v[name].(type) {
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	}
	return ""
}

func interpolate(s string, v vars) string {
	return placeholder.ReplaceAllStringFunc(s, func(m string) string { return v.str(m[1 : len(m)-1]) })
}

// renderBody substitutes placeholders: a string that is exactly one
// placeholder becomes the value with its own JSON type (a number stays a
// number), any other string is interpolated as text.
func renderBody(t any, v vars) any {
	switch x := t.(type) {
	case string:
		if m := placeholder.FindStringSubmatch(x); m != nil && m[0] == x {
			if val, ok := v[m[1]]; ok {
				return val
			}
			return ""
		}
		return interpolate(x, v)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = renderBody(e, v)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[interpolate(k, v)] = renderBody(e, v)
		}
		return out
	}
	return t
}

func (g *Gateway) call(ctx context.Context, name string, v vars) (any, int, *openupiv1.ResponseCode, error) {
	op := g.spec.Ops[name]
	for k, val := range v {
		if s, ok := val.(string); ok && strings.ContainsAny(s, "\r\n\x00") {
			return nil, 0, nil, fmt.Errorf("httpbank: %s has a control character", k)
		}
	}
	// path: each value is escaped, so none can add a segment, a host or a query
	path := placeholder.ReplaceAllStringFunc(op.Path, func(m string) string { return url.PathEscape(v.str(m[1 : len(m)-1])) })
	full := strings.TrimRight(g.base.String(), "/") + path
	u, err := url.Parse(full)
	if err != nil || u.Host != g.base.Host || u.Scheme != g.base.Scheme {
		return nil, 0, nil, errors.New("httpbank: the rendered request does not stay on the bank's host")
	}
	if len(op.Query) > 0 {
		q := url.Values{}
		for k, val := range op.Query {
			q.Set(k, interpolate(val, v))
		}
		u.RawQuery = q.Encode()
	}
	var body io.Reader
	if len(op.Body) > 0 {
		var tmpl any
		if err := json.Unmarshal(op.Body, &tmpl); err != nil {
			return nil, 0, nil, err
		}
		b, err := json.Marshal(renderBody(tmpl, v))
		if err != nil {
			return nil, 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, op.Method, u.String(), body)
	if err != nil {
		return nil, 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	for k, val := range op.Headers {
		req.Header.Set(k, interpolate(val, v))
	}
	switch g.spec.Auth.Type {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+g.secret)
	case "header":
		req.Header.Set(g.spec.Auth.Header, g.secret)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, 0, nil, scrub(err, g.secret)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil {
		return nil, resp.StatusCode, nil, scrub(err, g.secret)
	}
	if len(raw) > maxReply {
		return nil, resp.StatusCode, nil, errors.New("httpbank: the bank's reply is too large")
	}
	var parsed any
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			parsed = nil // not JSON: only the status can be used
		}
	}
	for _, st := range op.OK {
		if st == resp.StatusCode {
			return parsed, resp.StatusCode, nil, nil
		}
	}
	for _, e := range op.Errors {
		if e.Status != resp.StatusCode {
			continue
		}
		if e.Pointer != "" {
			got, ok := lookup(parsed, e.Pointer)
			if !ok || scalar(got) != e.Equals {
				continue
			}
		}
		code := openupiv1.ResponseCode(openupiv1.ResponseCode_value["RESPONSE_CODE_"+e.Code])
		return nil, resp.StatusCode, &code, nil
	}
	return nil, resp.StatusCode, nil, fmt.Errorf("%w (%s answered %d)", ErrUnmapped, name, resp.StatusCode)
}

// scrub keeps a credential out of an error that may be logged.
func scrub(err error, secret string) error {
	if secret == "" || !strings.Contains(err.Error(), secret) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), secret, "[redacted]"))
}

func scalar(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	}
	return ""
}

// lookup follows a JSON pointer (RFC 6901) in decoded JSON.
func lookup(doc any, ptr string) (any, bool) {
	if ptr == "" {
		return doc, true
	}
	cur := doc
	for _, tok := range strings.Split(ptr[1:], "/") {
		tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~1", "/"), "~0", "~")
		switch x := cur.(type) {
		case map[string]any:
			next, ok := x[tok]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			i, err := strconv.Atoi(tok)
			if err != nil || i < 0 || i >= len(x) {
				return nil, false
			}
			cur = x[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

type reader struct {
	doc any
	err error
}

func (r *reader) find(ptr string) (any, bool) {
	v, ok := lookup(r.doc, ptr)
	if !ok {
		r.err = fmt.Errorf("%w: a field the spec points at is missing (%s)", ErrUnmapped, ptr)
	}
	return v, ok
}

func (r *reader) str(ptr string) string {
	if v, ok := r.find(ptr); ok {
		if s, isStr := v.(string); isStr {
			return s
		}
		r.err = fmt.Errorf("%w: %s is not a string", ErrUnmapped, ptr)
	}
	return ""
}

func (r *reader) boolean(ptr string) bool {
	if v, ok := r.find(ptr); ok {
		switch x := v.(type) {
		case bool:
			return x
		case string:
			if x == "true" || x == "false" {
				return x == "true"
			}
		}
		r.err = fmt.Errorf("%w: %s is not true or false", ErrUnmapped, ptr)
	}
	return false
}

func (r *reader) integer(ptr string) int64 {
	if v, ok := r.find(ptr); ok {
		if f, isNum := v.(float64); isNum && f == float64(int64(f)) {
			return int64(f)
		}
		r.err = fmt.Errorf("%w: %s is not a whole number", ErrUnmapped, ptr)
	}
	return 0
}

func (r *reader) when(ptr string) *timestamppb.Timestamp {
	s := r.str(ptr)
	if r.err != nil {
		return nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		r.err = fmt.Errorf("%w: %s is not an RFC 3339 time", ErrUnmapped, ptr)
		return nil
	}
	return timestamppb.New(t)
}

func (g *Gateway) hdr(h *openupiv1.Header) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: h.GetApiVersion(), TxnId: h.GetTxnId(), MsgId: h.GetMsgId(), ParticipantId: g.spec.BankID}
}

func base(h *openupiv1.Header) vars { return vars{"txn_id": h.GetTxnId(), "msg_id": h.GetMsgId()} }

func (g *Gateway) ValAdd(ctx context.Context, r *openupiv1.ValAddRequest) (*openupiv1.ValAddResponse, error) {
	v := base(r.GetHeader())
	v["account_ref"] = r.GetAccountRef()
	doc, _, code, err := g.call(ctx, OpValAdd, v)
	if err != nil {
		return nil, err
	}
	resp := &openupiv1.ValAddResponse{Header: g.hdr(r.GetHeader())}
	if code != nil {
		resp.Code = *code
		return resp, nil
	}
	rd := &reader{doc: doc}
	resp.PayeeName = rd.str(g.spec.Ops[OpValAdd].Reads["payee_name"])
	if rd.err != nil {
		return nil, rd.err
	}
	resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_OK
	return resp, nil
}

func (g *Gateway) Debit(ctx context.Context, r *openupiv1.DebitRequest) (*openupiv1.DebitResponse, error) {
	resp := &openupiv1.DebitResponse{Header: g.hdr(r.GetHeader())}
	if r.GetMandateId() != "" { // mandates are not part of what this adapter maps
		resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
		return resp, nil
	}
	if r.GetLite() { // nor is Lite (ADR-059): a debit with no PIN must never reach the bank as an ordinary one
		resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED
		return resp, nil
	}
	if r.GetReserveId() != "" { // nor are agent reserves (ADR-087), for the same reason
		resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID
		return resp, nil
	}
	v := base(r.GetHeader())
	v["account_ref"], v["amount_minor"], v["currency"] = r.GetAccountRef(), r.GetAmount().GetMinorUnits(), r.GetAmount().GetCurrency()
	v["pin_b64"] = base64.StdEncoding.EncodeToString(r.GetEncryptedPinBlock())
	doc, _, code, err := g.call(ctx, OpDebit, v)
	if err != nil {
		return nil, err
	}
	if code != nil {
		resp.Code = *code
		return resp, nil
	}
	rd := &reader{doc: doc}
	resp.HoldRef = rd.str(g.spec.Ops[OpDebit].Reads["hold_ref"])
	if rd.err != nil {
		return nil, rd.err
	}
	resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_OK
	return resp, nil
}

func (g *Gateway) Credit(ctx context.Context, r *openupiv1.CreditRequest) (*openupiv1.CreditResponse, error) {
	v := base(r.GetHeader())
	v["account_ref"], v["amount_minor"], v["currency"] = r.GetAccountRef(), r.GetAmount().GetMinorUnits(), r.GetAmount().GetCurrency()
	doc, _, code, err := g.call(ctx, OpCredit, v)
	if err != nil {
		return nil, err
	}
	resp := &openupiv1.CreditResponse{Header: g.hdr(r.GetHeader())}
	if code != nil {
		resp.Code = *code
		return resp, nil
	}
	rd := &reader{doc: doc}
	resp.CreditRef = rd.str(g.spec.Ops[OpCredit].Reads["credit_ref"])
	if rd.err != nil {
		return nil, rd.err
	}
	resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_OK
	return resp, nil
}

func (g *Gateway) simple(ctx context.Context, name string, h *openupiv1.Header, holdRef string) (openupiv1.ResponseCode, error) {
	v := base(h)
	v["hold_ref"] = holdRef
	_, _, code, err := g.call(ctx, name, v)
	if err != nil {
		return 0, err
	}
	if code != nil {
		return *code, nil
	}
	return openupiv1.ResponseCode_RESPONSE_CODE_OK, nil
}

func (g *Gateway) Capture(ctx context.Context, r *openupiv1.CaptureRequest) (*openupiv1.CaptureResponse, error) {
	c, err := g.simple(ctx, OpCapture, r.GetHeader(), r.GetHoldRef())
	if err != nil {
		return nil, err
	}
	return &openupiv1.CaptureResponse{Header: g.hdr(r.GetHeader()), Code: c}, nil
}

func (g *Gateway) Reversal(ctx context.Context, r *openupiv1.ReversalRequest) (*openupiv1.ReversalResponse, error) {
	c, err := g.simple(ctx, OpReversal, r.GetHeader(), r.GetHoldRef())
	if err != nil {
		return nil, err
	}
	return &openupiv1.ReversalResponse{Header: g.hdr(r.GetHeader()), Code: c}, nil
}

func (g *Gateway) CheckTxn(ctx context.Context, r *openupiv1.CheckTxnRequest) (*openupiv1.CheckTxnResponse, error) {
	v := base(r.GetHeader())
	v["fence"] = r.GetFence()
	doc, _, code, err := g.call(ctx, OpCheckTxn, v)
	if err != nil {
		return nil, err
	}
	resp := &openupiv1.CheckTxnResponse{Header: g.hdr(r.GetHeader())}
	if code != nil {
		resp.Code = *code
		return resp, nil
	}
	rp := g.spec.Ops[OpCheckTxn].Reads
	rd := &reader{doc: doc}
	resp.HoldPlaced, resp.CreditPosted = rd.boolean(rp["hold_placed"]), rd.boolean(rp["credit_posted"])
	resp.Captured, resp.Reversed = rd.boolean(rp["captured"]), rd.boolean(rp["reversed"])
	if rd.err == nil && resp.HoldPlaced { // a reference exists only when there is a hold
		resp.HoldRef = rd.str(rp["hold_ref"])
	}
	if rd.err != nil {
		return nil, rd.err
	}
	resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_OK
	return resp, nil
}

func (g *Gateway) Report(ctx context.Context, r *openupiv1.ReportRequest) (*openupiv1.ReportResponse, error) {
	v := base(r.GetHeader())
	v["from"], v["to"] = r.GetFrom().AsTime().UTC().Format(time.RFC3339), r.GetTo().AsTime().UTC().Format(time.RFC3339)
	doc, _, code, err := g.call(ctx, OpReport, v)
	if err != nil {
		return nil, err
	}
	resp := &openupiv1.ReportResponse{Header: g.hdr(r.GetHeader())}
	if code != nil {
		resp.Code = *code
		return resp, nil
	}
	op := g.spec.Ops[OpReport]
	rd := &reader{doc: doc}
	arr, ok := rd.find(op.Reads["entries"])
	items, isArr := arr.([]any)
	if !ok || !isArr {
		return nil, fmt.Errorf("%w: the report is not a list", ErrUnmapped)
	}
	if len(items) > 100000 {
		return nil, fmt.Errorf("%w: the report is too long", ErrUnmapped)
	}
	for _, it := range items {
		e := &reader{doc: it}
		entry := &openupiv1.ReportEntry{
			TxnId: e.str(op.Entry["txn_id"]), HoldPlaced: e.boolean(op.Entry["hold_placed"]), CreditPosted: e.boolean(op.Entry["credit_posted"]),
			Captured: e.boolean(op.Entry["captured"]), Reversed: e.boolean(op.Entry["reversed"]),
			HoldMinor: e.integer(op.Entry["hold_minor"]), CreditMinor: e.integer(op.Entry["credit_minor"]), FirstSeen: e.when(op.Entry["first_seen"]),
		}
		if e.err != nil {
			return nil, e.err
		}
		resp.Entries = append(resp.Entries, entry)
	}
	resp.Code = openupiv1.ResponseCode_RESPONSE_CODE_OK
	return resp, nil
}

var errNoMandates = errors.New("httpbank: mandates are not mapped by a declarative adapter")

var errNoLite = errors.New("httpbank: Lite balances are not mapped by a declarative adapter")

// Package httpbank is a declarative adapter from a bank's HTTP/JSON API to the
// bank side of the protocol (ADR-028). The adapter is data, not code: a Spec
// says, for each protocol operation, which request to send (method, a relative
// path, headers, a JSON body built from a closed set of placeholders) and how
// to read the reply (which statuses mean success, where in the JSON each field
// is, which status or field value means which protocol response code). Because
// it is data it can be checked before it runs, and because the engine that runs
// it is fixed code it can only do what a Spec can express: send a relative
// request to one configured base URL and read a JSON reply.
package httpbank

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Operation names, as they appear in a Spec.
const (
	OpValAdd   = "val_add"
	OpDebit    = "debit"
	OpCredit   = "credit"
	OpCapture  = "capture"
	OpReversal = "reversal"
	OpCheckTxn = "check_txn"
	OpReport   = "report"
)

// Operations lists every operation a spec must define.
func Operations() []string {
	return []string{OpValAdd, OpDebit, OpCredit, OpCapture, OpReversal, OpCheckTxn, OpReport}
}

// Spec describes one bank's API.
type Spec struct {
	Version   int                  `json:"version"`
	BankID    string               `json:"bankId"`
	Auth      Auth                 `json:"auth"`
	TimeoutMs int                  `json:"timeoutMs,omitempty"`
	Ops       map[string]Operation `json:"operations"`
}

// Auth says how to authenticate to the bank. The secret itself is never in the
// spec: CredentialRef names a secret the operator provides (an environment
// variable), so a spec can be reviewed, stored and shown to anyone.
type Auth struct {
	Type          string `json:"type"`             // "none", "bearer" or "header"
	Header        string `json:"header,omitempty"` // for "header"
	CredentialRef string `json:"credentialRef,omitempty"`
}

// Operation is one request and how to read its reply.
type Operation struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"` // relative, with {placeholders}
	Query   map[string]string `json:"query,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    json.RawMessage   `json:"body,omitempty"` // JSON with placeholders in string values
	// OK lists the HTTP statuses that mean the bank accepted the request.
	OK []int `json:"ok"`
	// Reads maps a field of the protocol reply to a JSON pointer in the bank's reply.
	Reads map[string]string `json:"reads,omitempty"`
	// Entry (report only) maps a field of one report entry to a JSON pointer
	// inside one element of the array found by Reads["entries"].
	Entry map[string]string `json:"entry,omitempty"`
	// Errors maps the bank's refusals to protocol response codes. Anything not
	// listed is treated as a lost reply, not as a decline.
	Errors []ErrorMap `json:"errors,omitempty"`
}

// ErrorMap says that a reply with this status (and, optionally, this value at a
// pointer) is the protocol response code Code.
type ErrorMap struct {
	Status  int    `json:"status"`
	Pointer string `json:"pointer,omitempty"`
	Equals  string `json:"equals,omitempty"`
	Code    string `json:"code"`
}

// placeholder names allowed in each operation, and the type each renders as
// when it is a whole JSON string.
var common = []string{"txn_id", "msg_id"}

var allowedPlaceholders = map[string][]string{
	OpValAdd:   {"account_ref"},
	OpDebit:    {"account_ref", "amount_minor", "currency", "pin_b64"},
	OpCredit:   {"account_ref", "amount_minor", "currency"},
	OpCapture:  {"hold_ref"},
	OpReversal: {"hold_ref"},
	OpCheckTxn: {"fence"},
	OpReport:   {"from", "to"},
}

// the protocol fields an operation must read from the bank's reply
var requiredReads = map[string][]string{
	OpValAdd:   {"payee_name"},
	OpDebit:    {"hold_ref"},
	OpCredit:   {"credit_ref"},
	OpCapture:  nil,
	OpReversal: nil,
	OpCheckTxn: {"hold_placed", "credit_posted", "captured", "reversed", "hold_ref"},
	OpReport:   {"entries"},
}

var requiredEntry = []string{"txn_id", "hold_placed", "credit_posted", "captured", "reversed", "hold_minor", "credit_minor", "first_seen"}

// codes a bank's refusal may be mapped to. OK, DEEMED and the like are not
// here: only the engine decides what is a success or a lost reply.
var mappableCodes = map[string]bool{
	"INVALID_VPA": true, "INSUFFICIENT_FUNDS": true, "LIMIT_EXCEEDED": true, "WRONG_PIN": true, "PIN_ATTEMPTS_EXCEEDED": true,
	"ACCOUNT_BLOCKED": true, "BANK_UNAVAILABLE": true, "TXN_CANCELLED": true, "DUPLICATE": true, "INTERNAL": true,
}

var (
	idRe         = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	credRefRe    = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,63}$`)
	headerNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,63}$`)
	placeholder  = regexp.MustCompile(`\{([a-z][a-z0-9_]*)\}`)
	pathRe       = regexp.MustCompile(`^/[A-Za-z0-9._~!$&'()*+,;=:@%/{}-]*$`)
)

// headers a spec may not set: they would change who is being talked to or how
// the message is framed, or smuggle credentials.
var forbiddenHeaders = map[string]bool{
	"host": true, "authorization": true, "cookie": true, "content-length": true, "content-type": true, "transfer-encoding": true,
	"connection": true, "upgrade": true, "proxy-authorization": true, "te": true, "trailer": true, "expect": true, "x-forwarded-for": true,
	"x-forwarded-host": true, "forwarded": true,
}

// MaxSpecBytes bounds a spec.
const MaxSpecBytes = 64 << 10

// Parse reads a spec; unknown fields are errors. It does not validate.
func Parse(b []byte) (Spec, error) {
	if len(b) > MaxSpecBytes {
		return Spec{}, errors.New("httpbank: the spec is too large")
	}
	var s Spec
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Spec{}, fmt.Errorf("httpbank: %w", err)
	}
	if dec.More() {
		return Spec{}, errors.New("httpbank: more than one JSON document")
	}
	return s, nil
}

func places(s string) []string {
	var out []string
	for _, m := range placeholder.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}

func in(list []string, x string) bool {
	for _, l := range list {
		if l == x {
			return true
		}
	}
	return false
}

// Validate returns every problem with the spec, so that whoever wrote it (a
// person or an agent) can fix them all at once.
func (s Spec) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if s.Version != 1 {
		add("version must be 1")
	}
	if !idRe.MatchString(s.BankID) {
		add("bankId must be a plain lower-case name")
	}
	switch s.Auth.Type {
	case "none":
		if s.Auth.CredentialRef != "" || s.Auth.Header != "" {
			add("auth type none takes no credentialRef or header")
		}
	case "bearer", "header":
		if !credRefRe.MatchString(s.Auth.CredentialRef) {
			add("auth.credentialRef must name a secret like BANKC_API_KEY (the secret is not part of the spec)")
		}
		if s.Auth.Type == "header" && (!headerNameRe.MatchString(s.Auth.Header) || forbiddenHeaders[strings.ToLower(s.Auth.Header)]) {
			add("auth.header must be a plain header name other than Host, Authorization or Cookie")
		}
		if s.Auth.Type == "bearer" && s.Auth.Header != "" {
			add("auth type bearer takes no header")
		}
	default:
		add("auth.type must be none, bearer or header")
	}
	if s.TimeoutMs < 0 || s.TimeoutMs > 15000 {
		add("timeoutMs must be between 0 and 15000")
	}
	for name := range s.Ops {
		if !in(Operations(), name) {
			add("unknown operation %q", name)
		}
	}
	for _, name := range Operations() {
		op, ok := s.Ops[name]
		if !ok {
			add("operation %s is missing: the network needs it from every bank", name)
			continue
		}
		validateOp(name, op, add)
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return errors.New("httpbank: " + strings.Join(errs, "; "))
	}
	return nil
}

func validateOp(name string, op Operation, add func(string, ...any)) {
	pre := name + ": "
	allowed := append(append([]string(nil), common...), allowedPlaceholders[name]...)
	checkText := func(where, text string) {
		for _, p := range places(text) {
			if !in(allowed, p) {
				add("%s%s uses {%s}, which is not available here (use one of %s)", pre, where, p, strings.Join(allowed, ", "))
			}
		}
		if strings.ContainsAny(text, "\r\n\x00") {
			add("%s%s has a control character", pre, where)
		}
	}
	switch op.Method {
	case "GET", "POST", "PUT", "PATCH", "DELETE":
	default:
		add("%smethod must be GET, POST, PUT, PATCH or DELETE", pre)
	}
	switch {
	case !pathRe.MatchString(op.Path), strings.Contains(op.Path, ".."), strings.Contains(op.Path, "//"), strings.Contains(op.Path, "%2e"), strings.Contains(strings.ToLower(op.Path), "%2f"):
		add("%spath must be a relative path starting with / (no host, no query, no ..)", pre)
	default:
		checkText("path", op.Path)
	}
	for k, v := range op.Query {
		if !headerNameRe.MatchString(strings.ReplaceAll(k, "_", "-")) {
			add("%squery name %q is not plain", pre, k)
		}
		checkText("query "+k, v)
	}
	for k, v := range op.Headers {
		if !headerNameRe.MatchString(k) || forbiddenHeaders[strings.ToLower(k)] {
			add("%sheader %q is not allowed", pre, k)
		}
		checkText("header "+k, v)
	}
	if len(op.Body) > 0 {
		if op.Method == "GET" || op.Method == "DELETE" {
			add("%s%s takes no body", pre, op.Method)
		}
		var v any
		if err := json.Unmarshal(op.Body, &v); err != nil {
			add("%sbody is not JSON", pre)
		} else {
			walkStrings(v, func(s string) { checkText("body", s) })
		}
	}
	if len(op.OK) == 0 {
		add("%sok must list at least one success status", pre)
	}
	for _, st := range op.OK {
		if st < 200 || st > 299 {
			add("%sok status %d is not a 2xx", pre, st)
		}
	}
	for _, f := range requiredReads[name] {
		p, ok := op.Reads[f]
		if !ok {
			add("%sreads must say where to find %s in the bank's reply", pre, f)
		} else if !validPointer(p) {
			add("%sreads.%s is not a JSON pointer", pre, f)
		}
	}
	for f, p := range op.Reads {
		if !in(requiredReads[name], f) {
			add("%sreads.%s is not a field this operation reports", pre, f)
		} else if !validPointer(p) {
			add("%sreads.%s is not a JSON pointer", pre, f)
		}
	}
	if name == OpReport {
		for _, f := range requiredEntry {
			if p, ok := op.Entry[f]; !ok {
				add("%sentry must say where to find %s in each element", pre, f)
			} else if !validPointer(p) {
				add("%sentry.%s is not a JSON pointer", pre, f)
			}
		}
		for f := range op.Entry {
			if !in(requiredEntry, f) {
				add("%sentry.%s is not a field of a report entry", pre, f)
			}
		}
	} else if len(op.Entry) > 0 {
		add("%sentry applies to report only", pre)
	}
	if len(op.Errors) > 20 {
		add("%stoo many error mappings", pre)
	}
	for _, e := range op.Errors {
		if e.Status < 300 || e.Status > 599 {
			add("%serror status %d is not a failure status", pre, e.Status)
		}
		if !mappableCodes[e.Code] {
			add("%serror code %q is not one a bank may report (allowed: %s)", pre, e.Code, strings.Join(sortedCodes(), ", "))
		}
		if (e.Pointer == "") != (e.Equals == "") {
			add("%san error mapping needs both pointer and equals, or neither", pre)
		}
		if e.Pointer != "" && !validPointer(e.Pointer) {
			add("%serror pointer %q is not a JSON pointer", pre, e.Pointer)
		}
	}
}

func sortedCodes() []string {
	var out []string
	for c := range mappableCodes {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

func validPointer(p string) bool {
	return p == "" || (strings.HasPrefix(p, "/") && len(p) <= 200 && !strings.ContainsAny(p, "\r\n\x00"))
}

func walkStrings(v any, f func(string)) {
	switch x := v.(type) {
	case string:
		f(x)
	case []any:
		for _, e := range x {
			walkStrings(e, f)
		}
	case map[string]any:
		for k, e := range x {
			f(k)
			walkStrings(e, f)
		}
	}
}

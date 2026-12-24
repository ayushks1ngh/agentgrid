// Package agentgrid is the Agentgrid server SDK for Go. Standard library only.
// Use it on your server: it holds your API key and webhook secret. The cases every
// Agentgrid SDK passes are in sdk/conformance/vectors.json.
package agentgrid

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Error is what a call returns when it fails.
type Error struct {
	Message string
	Status  int    // HTTP status, 0 when the request never got an answer
	Code    string // the gateway's code, or BAD_AMOUNT, BAD_SIGNATURE, STALE, BAD_CONFIG, NETWORK
	Body    map[string]any
}

func (e *Error) Error() string { return e.Message }

var rupeesRE = regexp.MustCompile(`^\d+(\.\d{1,2})?$`)

// Rupees turns "499", "499.5" into "499.00", "499.50". More than two decimals is refused rather than rounded.
func Rupees(amount string) (string, error) {
	s := strings.TrimSpace(amount)
	if !rupeesRE.MatchString(s) {
		return "", &Error{Message: fmt.Sprintf("amount must be rupees with at most two decimals, got %q", amount), Code: "BAD_AMOUNT"}
	}
	r, p, _ := strings.Cut(s, ".")
	return r + "." + p + strings.Repeat("0", 2-len(p)), nil
}

// Client calls the gateway.
type Client struct {
	BaseURL, APIKey, WebhookSecret string
	Version                        string // pin an API version, like "2026-10-31"
	HTTP                           *http.Client
}

// New makes a client with a 15 second timeout.
func New(baseURL, apiKey string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), APIKey: apiKey, HTTP: &http.Client{Timeout: 15 * time.Second}}
}

func (c *Client) call(ctx context.Context, method, path string, body map[string]any, out any) error {
	var rd io.Reader
	if body != nil {
		for k, v := range body {
			if v == nil || v == "" {
				delete(body, k)
			}
		}
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
	if err != nil {
		return &Error{Message: err.Error(), Code: "BAD_CONFIG"}
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Version != "" {
		req.Header.Set("OpenUPI-Version", c.Version)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return &Error{Message: "could not reach the gateway: " + err.Error(), Code: "NETWORK"}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		var j map[string]any
		_ = json.Unmarshal(raw, &j)
		msg, _ := j["error"].(string)
		code, _ := j["code"].(string)
		if msg == "" {
			msg = resp.Status
		}
		return &Error{Message: msg, Status: resp.StatusCode, Code: code, Body: j}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// Order is what the gateway returns about an order (the fields most code needs; Raw has all).
type Order map[string]any

// OrderInput makes an order.
type OrderInput struct {
	OrderID, Amount, Note, ReturnURL string
	TTLSeconds                       int
	Metadata                         map[string]string
}

// CreateOrder makes an order. The same OrderID and amount returns the same order, so a retry is safe.
func (c *Client) CreateOrder(ctx context.Context, in OrderInput) (Order, error) {
	amt, err := Rupees(in.Amount)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"orderId": in.OrderID, "amount": amt, "note": in.Note, "returnUrl": in.ReturnURL}
	if in.TTLSeconds > 0 {
		body["ttlSeconds"] = in.TTLSeconds
	}
	if len(in.Metadata) > 0 {
		body["metadata"] = in.Metadata
	}
	var o Order
	return o, c.call(ctx, "POST", "/gw/v1/orders", body, &o)
}

// GetOrder reads an order by the gateway's id. Confirm a payment here before you ship.
func (c *Client) GetOrder(ctx context.Context, id string) (Order, error) {
	var o Order
	return o, c.call(ctx, "GET", "/gw/v1/orders/"+url.PathEscape(id), nil, &o)
}

// ListOrders lists orders, optionally by status and up to limit.
func (c *Client) ListOrders(ctx context.Context, status string, limit int) ([]Order, error) {
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/gw/v1/orders"
	if s := encodeOrdered(q, "status", "limit"); s != "" {
		path += "?" + s
	}
	var out struct{ Orders []Order }
	return out.Orders, c.call(ctx, "GET", path, nil, &out)
}

// encodeOrdered keeps the query in the order given (url.Values sorts by key).
func encodeOrdered(q url.Values, keys ...string) string {
	var parts []string
	for _, k := range keys {
		if v := q.Get(k); v != "" {
			parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(v))
		}
	}
	return strings.Join(parts, "&")
}

// CancelOrder cancels an order nobody has started paying.
func (c *Client) CancelOrder(ctx context.Context, id string) (Order, error) {
	var o Order
	return o, c.call(ctx, "POST", "/gw/v1/orders/"+url.PathEscape(id)+"/cancel", map[string]any{}, &o)
}

// Refund returns money; it needs the shop's UPI PIN, used once and never stored. Amount "" refunds what is left.
func (c *Client) Refund(ctx context.Context, id, refundID, amount, reason, pin string) (map[string]any, error) {
	body := map[string]any{"refundId": refundID, "reason": reason, "pin": pin}
	if amount != "" {
		a, err := Rupees(amount)
		if err != nil {
			return nil, err
		}
		body["amount"] = a
	}
	var out map[string]any
	return out, c.call(ctx, "POST", "/gw/v1/orders/"+url.PathEscape(id)+"/refunds", body, &out)
}

// CreateLink makes a single-use payment link.
func (c *Client) CreateLink(ctx context.Context, linkID, amount, note string, ttlSeconds int) (map[string]any, error) {
	a, err := Rupees(amount)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"linkId": linkID, "amount": a, "note": note}
	if ttlSeconds > 0 {
		body["ttlSeconds"] = ttlSeconds
	}
	var out map[string]any
	return out, c.call(ctx, "POST", "/gw/v1/links", body, &out)
}

// CancelLink stops a link.
func (c *Client) CancelLink(ctx context.Context, id string) error {
	return c.call(ctx, "POST", "/gw/v1/links/"+url.PathEscape(id)+"/cancel", map[string]any{}, nil)
}

// ResendWebhook queues an abandoned webhook again.
func (c *Client) ResendWebhook(ctx context.Context, orderID, deliveryID string) error {
	return c.call(ctx, "POST", "/gw/v1/orders/"+url.PathEscape(orderID)+"/webhooks/"+url.PathEscape(deliveryID)+"/resend", map[string]any{}, nil)
}

// RotateKey issues a new key; the old ones end after graceHours.
func (c *Client) RotateKey(ctx context.Context, graceHours int) (map[string]any, error) {
	var out map[string]any
	return out, c.call(ctx, "POST", "/gw/v1/keys/rotate", map[string]any{"graceHours": graceHours}, &out)
}

// VerifyWebhook checks a webhook and returns the event. Pass the RAW body and the request's headers.
// A valid signature proves who sent it, not that money arrived: confirm with GetOrder, and deduplicate
// on deliveryId.
func (c *Client) VerifyWebhook(rawBody []byte, header http.Header, tolerance time.Duration, now time.Time) (map[string]any, error) {
	if c.WebhookSecret == "" {
		return nil, &Error{Message: "WebhookSecret is required to verify webhooks", Code: "BAD_CONFIG"}
	}
	if tolerance == 0 {
		tolerance = 5 * time.Minute
	}
	if now.IsZero() {
		now = time.Now()
	}
	sig, ts := header.Get("X-Gateway-Signature-V2"), header.Get("X-Gateway-Timestamp")
	if sig == "" || ts == "" {
		return nil, &Error{Message: "missing signature headers", Code: "BAD_SIGNATURE"}
	}
	m := hmac.New(sha256.New, []byte(c.WebhookSecret))
	m.Write([]byte(ts + "."))
	m.Write(rawBody)
	got, err := hex.DecodeString(sig)
	if err != nil || !hmac.Equal(got, m.Sum(nil)) {
		return nil, &Error{Message: "signature does not match", Code: "BAD_SIGNATURE"}
	}
	sec, err := strconv.ParseFloat(ts, 64)
	if err != nil {
		return nil, &Error{Message: "the webhook timestamp is not a number", Code: "BAD_SIGNATURE"}
	}
	if math.Abs(float64(now.UnixNano())/1e9-sec) > tolerance.Seconds() {
		return nil, &Error{Message: "the webhook timestamp is too old or too new", Code: "STALE"}
	}
	var ev map[string]any
	if err := json.Unmarshal(rawBody, &ev); err != nil {
		return nil, &Error{Message: "the webhook body is not JSON", Code: "BAD_SIGNATURE"}
	}
	return ev, nil
}

// StreamEvent is one test webhook from GET /gw/v1/webhooks/stream (test keys only).
// Body is the raw body; Signature is its X-Gateway-Signature-V2 over Timestamp.
type StreamEvent struct {
	Event      string `json:"event"`
	DeliveryID string `json:"deliveryId"`
	Timestamp  string `json:"timestamp"`
	Signature  string `json:"signature"`
	Body       string `json:"body"`
}

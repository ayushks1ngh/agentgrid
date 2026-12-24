// Package gatewayops reads the merchant gateway's operator summary from each PSP, for the console's
// Shops page (ADR-032). The PSP serves it on its protocol port to a caller that holds the operator
// token; this package holds that token and never shows it, and reports a PSP it cannot read as a
// short reason, not as an error text that could carry an address or a header.
package gatewayops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Source asks every PSP in PSPs (id to base URL) for its summary.
type Source struct {
	HTTP    *http.Client // the participant client: mutual TLS where the cluster uses it
	PSPs    map[string]string
	Token   string
	Timeout time.Duration
}

// Result is one PSP's answer.
type Result struct {
	PSP     string          `json:"psp"`
	Summary json.RawMessage `json:"summary,omitempty"`
	Error   string          `json:"error,omitempty"`
}

const maxBody = 1 << 20

// Summaries returns one Result per PSP, sorted by id. A PSP that is down, refuses the token, or
// answers something that is not JSON is a Result with an Error; it never fails the others.
func (s *Source) Summaries(ctx context.Context) []Result {
	ids := make([]string, 0, len(s.PSPs))
	for id := range s.PSPs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Result, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.one(ctx, id, s.PSPs[id]))
	}
	return out
}

func (s *Source) one(ctx context.Context, id, base string) Result {
	timeout := s.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/gw/ops/summary", nil)
	if err != nil {
		return Result{PSP: id, Error: "bad address"}
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	hc := s.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Result{PSP: id, Error: "could not be reached"}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return Result{PSP: id, Error: "the merchant gateway is not turned on here"}
	case resp.StatusCode == http.StatusUnauthorized:
		return Result{PSP: id, Error: "refused the operator token"}
	case resp.StatusCode != http.StatusOK:
		return Result{PSP: id, Error: fmt.Sprintf("answered HTTP %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody || !json.Valid(body) {
		return Result{PSP: id, Error: "sent something unreadable"}
	}
	return Result{PSP: id, Summary: body}
}

// Order is one order with every payment made for it, as a PSP's operator list gives it.
type Order struct {
	ID          string    `json:"id"`
	MerchantID  string    `json:"merchantId"`
	Merchant    string    `json:"merchant"`
	OrderRef    string    `json:"orderRef"`
	AmountPaise int64     `json:"amountPaise"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"createdAt"`
	Payments    []Payment `json:"payments"`
	Refunds     []Refund  `json:"refunds"`
}

// Payment is one payment toward an order and the state the PSP last knew.
type Payment struct {
	TxnID string `json:"txnId"`
	State string `json:"state"`
}

// Refund is one refund of an order and its payment.
type Refund struct {
	RefundID    string `json:"refundId"`
	TxnID       string `json:"txnId"`
	AmountPaise int64  `json:"amountPaise"`
	Status      string `json:"status"`
}

// PSPOrders is one PSP's orders, or why they could not be read.
type PSPOrders struct {
	PSP    string
	Orders []Order
	Error  string
}

// Orders reads every PSP's orders created at or after since. A PSP that cannot be read is a result with
// an Error, never a silent gap: the caller must not conclude anything about orders it did not see.
func (s *Source) Orders(ctx context.Context, since time.Time) []PSPOrders {
	ids := make([]string, 0, len(s.PSPs))
	for id := range s.PSPs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]PSPOrders, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.orders(ctx, id, s.PSPs[id], since))
	}
	return out
}

func (s *Source) orders(ctx context.Context, id, base string, since time.Time) PSPOrders {
	timeout := s.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	u := strings.TrimRight(base, "/") + "/gw/ops/payments?limit=1000"
	if !since.IsZero() {
		u += "&since=" + since.UTC().Format(time.RFC3339)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return PSPOrders{PSP: id, Error: "bad address"}
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	hc := s.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return PSPOrders{PSP: id, Error: "could not be reached"}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return PSPOrders{PSP: id, Error: "the merchant gateway is not turned on here"}
	case resp.StatusCode == http.StatusUnauthorized:
		return PSPOrders{PSP: id, Error: "refused the operator token"}
	case resp.StatusCode != http.StatusOK:
		return PSPOrders{PSP: id, Error: fmt.Sprintf("answered HTTP %d", resp.StatusCode)}
	}
	var body struct {
		Orders []Order `json:"orders"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8*maxBody)).Decode(&body); err != nil {
		return PSPOrders{PSP: id, Error: "sent something unreadable"}
	}
	return PSPOrders{PSP: id, Orders: body.Orders}
}

// PSPActivations is one PSP's list of shops asking to go live (ADR-101), or why it could not be read.
type PSPActivations struct {
	PSP         string            `json:"psp"`
	Activations []json.RawMessage `json:"activations,omitempty"`
	Error       string            `json:"error,omitempty"`
}

func (s *Source) send(ctx context.Context, method, url string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := s.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	return hc.Do(req)
}

// Activations asks every PSP for its shops' requests to go live. The PSPs mask account numbers.
func (s *Source) Activations(ctx context.Context) []PSPActivations {
	ids := make([]string, 0, len(s.PSPs))
	for id := range s.PSPs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]PSPActivations, 0, len(ids))
	for _, id := range ids {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		resp, err := s.send(c, http.MethodGet, strings.TrimRight(s.PSPs[id], "/")+"/gw/ops/activations", nil)
		if err != nil {
			cancel()
			out = append(out, PSPActivations{PSP: id, Error: "could not be reached"})
			continue
		}
		var body struct {
			Activations []json.RawMessage `json:"activations"`
		}
		switch {
		case resp.StatusCode == http.StatusNotFound:
			out = append(out, PSPActivations{PSP: id, Error: "the merchant gateway is not turned on here"})
		case resp.StatusCode != http.StatusOK:
			out = append(out, PSPActivations{PSP: id, Error: fmt.Sprintf("answered HTTP %d", resp.StatusCode)})
		case json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&body) != nil:
			out = append(out, PSPActivations{PSP: id, Error: "sent something unreadable"})
		default:
			out = append(out, PSPActivations{PSP: id, Activations: body.Activations})
		}
		resp.Body.Close()
		cancel()
	}
	return out
}

// DecideActivation passes an operator's decision to the PSP that holds the shop. It returns the
// PSP's status and answer as they came, so a refusal's reason reaches the person who decided.
func (s *Source) DecideActivation(ctx context.Context, psp, shop, decision, note, by string) (int, json.RawMessage, error) {
	base, ok := s.PSPs[psp]
	if !ok {
		return http.StatusNotFound, nil, fmt.Errorf("no PSP %q", psp)
	}
	b, _ := json.Marshal(map[string]string{"decision": decision, "note": note, "by": by})
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := s.send(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/gw/ops/activations/"+url.PathEscape(shop)+"/decide", strings.NewReader(string(b)))
	if err != nil {
		return http.StatusBadGateway, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if !json.Valid(raw) {
		raw = nil
	}
	return resp.StatusCode, raw, nil
}

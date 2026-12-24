package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// HTTPNotifier delivers a phone message by POSTing it to an address the operator configures: a
// small bridge service of the operator's own that talks to whatever WhatsApp, SMS or voice
// provider they have (the gateway names none, ADR-032). The request is JSON,
//
//	{"to": "+919876543210", "text": "Your payment code is 123456 ...", "purpose": "checkout_otp"}
//
// with `Authorization: Bearer <Token>` when a token is set and, when a secret is set,
// `X-Gateway-Timestamp` and `X-Gateway-Signature` (hex HMAC-SHA256 of "timestamp.body", the same
// form as a webhook's second signature) so the bridge can tell the request came from here. Any 2xx
// is a send; anything else is an error. The message holds a one-time code, so it is never logged
// and the bridge's reply is never read into an error.
type HTTPNotifier struct {
	URL    string
	Token  string
	Secret string
	// AllowInsecure permits http (for a bridge on localhost or inside the cluster). The default
	// requires https: a code sent in the clear is a code anyone on the path can read.
	AllowInsecure bool
	Client        *http.Client
	Now           func() time.Time
}

// ErrNotifier is returned when the message could not be handed to the bridge.
var ErrNotifier = errors.New("the message could not be sent")

// NewHTTPNotifier checks the address once, at start, so a mistake is a refusal to start and not
// a customer who never receives a code.
func NewHTTPNotifier(rawURL, token, secret string, allowInsecure bool) (*HTTPNotifier, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("notifier address %q is not a plain URL", rawURL)
	}
	if u.Scheme != "https" && !(allowInsecure && u.Scheme == "http") {
		return nil, fmt.Errorf("notifier address must be https (set the insecure option only for a bridge on a trusted network)")
	}
	return &HTTPNotifier{URL: rawURL, Token: token, Secret: secret, AllowInsecure: allowInsecure}, nil
}

func (n *HTTPNotifier) client() *http.Client {
	if n.Client != nil {
		return n.Client
	}
	return &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Send implements Notifier.
func (n *HTTPNotifier) Send(ctx context.Context, phone, text string) error {
	body, _ := json.Marshal(map[string]string{"to": phone, "text": text, "purpose": "checkout_otp"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL, bytes.NewReader(body))
	if err != nil {
		return ErrNotifier
	}
	req.Header.Set("Content-Type", "application/json")
	if n.Token != "" {
		req.Header.Set("Authorization", "Bearer "+n.Token)
	}
	if n.Secret != "" {
		now := time.Now
		if n.Now != nil {
			now = n.Now
		}
		ts := strconv.FormatInt(now().Unix(), 10)
		h := hmac.New(sha256.New, []byte(n.Secret))
		h.Write([]byte(ts + "."))
		h.Write(body)
		req.Header.Set("X-Gateway-Timestamp", ts)
		req.Header.Set("X-Gateway-Signature", hex.EncodeToString(h.Sum(nil)))
	}
	resp, err := n.client().Do(req)
	if err != nil {
		return ErrNotifier // the error text can contain the address; the caller needs only that it failed
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%w (the bridge answered HTTP %d)", ErrNotifier, resp.StatusCode)
	}
	return nil
}

var _ Notifier = (*HTTPNotifier)(nil)

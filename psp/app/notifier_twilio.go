package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TwilioNotifier sends a phone message as WhatsApp through Twilio's Messages API (ADR-081).
// It is a Notifier like HTTPNotifier, without a bridge of the operator's own. The message holds
// a one-time code, so it is never logged and Twilio's reply is never read into an error.
//
// On Twilio's WhatsApp sandbox, a number receives only after it has sent the sandbox's
// "join" message.
type TwilioNotifier struct {
	AccountSID string // starts with AC
	AuthToken  string
	From       string // the WhatsApp sender, like +14155238886
	// BaseURL is Twilio's API address; tests point it elsewhere.
	BaseURL string
	Client  *http.Client
}

// NewTwilioNotifier checks the settings once, at start.
func NewTwilioNotifier(sid, token, from string) (*TwilioNotifier, error) {
	if !strings.HasPrefix(sid, "AC") || len(sid) != 34 {
		return nil, fmt.Errorf("the Account SID starts with AC and has 34 characters")
	}
	if token == "" {
		return nil, fmt.Errorf("the auth token is missing")
	}
	if !strings.HasPrefix(from, "+") || len(from) < 8 {
		return nil, fmt.Errorf("the WhatsApp sender is a number like +14155238886")
	}
	return &TwilioNotifier{AccountSID: sid, AuthToken: token, From: from}, nil
}

// Send implements Notifier.
func (n *TwilioNotifier) Send(ctx context.Context, phone, text string) error {
	base := n.BaseURL
	if base == "" {
		base = "https://api.twilio.com"
	}
	form := url.Values{"From": {"whatsapp:" + n.From}, "To": {"whatsapp:" + phone}, "Body": {text}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/2010-04-01/Accounts/"+url.PathEscape(n.AccountSID)+"/Messages.json", strings.NewReader(form.Encode()))
	if err != nil {
		return ErrNotifier
	}
	req.SetBasicAuth(n.AccountSID, n.AuthToken)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c := n.Client
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := c.Do(req)
	if err != nil {
		return ErrNotifier
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%w (Twilio answered HTTP %d)", ErrNotifier, resp.StatusCode)
	}
	return nil
}

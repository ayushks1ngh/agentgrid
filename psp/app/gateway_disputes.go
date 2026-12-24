package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// A shop's disputes (ADR-054). Disputes live in the back office, which knows
// banks and transactions, not shops; the PSP knows which transactions are each
// shop's payments. So the PSP asks the back office about the shop's own
// transactions, behind a port, and passes on the shop's evidence. Deciding
// stays with the operator.

// ShopDispute is a dispute as a shop sees it.
type ShopDispute struct {
	ID       string    `json:"id"`
	TxnID    string    `json:"txnId"`
	Reason   string    `json:"reason"`
	Amount   int64     `json:"amountPaise"`
	Status   string    `json:"status"`
	OpenedAt time.Time `json:"openedAt"`
	DueAt    time.Time `json:"dueAt"`
	Note     string    `json:"note,omitempty"`
	Evidence []string  `json:"evidence"`
	OrderID  string    `json:"orderId,omitempty"` // the shop's own order id, added by the PSP
}

// DisputeSource is where disputes are kept (a port; the back office is one adapter).
type DisputeSource interface {
	Find(ctx context.Context, txns []string) ([]ShopDispute, error)
	AddEvidence(ctx context.Context, id, txnID, by, text string) (ShopDispute, error)
}

// BackofficeDisputes reaches the back office's /psp/ window with its token.
type BackofficeDisputes struct {
	URL, Token string
	Client     *http.Client
}

func (b BackofficeDisputes) call(ctx context.Context, path string, in, out any) error {
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(b.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.Token)
	c := b.Client
	if c == nil {
		c = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("the dispute service did not answer")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode == http.StatusConflict:
		return fmt.Errorf("%w: this dispute is decided or changing", ErrConflict)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("the dispute service refused (%d)", resp.StatusCode)
	}
	return json.Unmarshal(raw, out)
}

func (b BackofficeDisputes) Find(ctx context.Context, txns []string) ([]ShopDispute, error) {
	var out struct {
		Disputes []ShopDispute `json:"disputes"`
	}
	err := b.call(ctx, "/psp/disputes/find", map[string]any{"txns": txns}, &out)
	return out.Disputes, err
}

func (b BackofficeDisputes) AddEvidence(ctx context.Context, id, txnID, by, text string) (ShopDispute, error) {
	var out ShopDispute
	err := b.call(ctx, "/psp/disputes/"+id+"/evidence", map[string]string{"txnId": txnID, "by": by, "text": text}, &out)
	return out, err
}

// shopTxns maps each of the shop's payment transactions to its order id.
func (a *App) shopTxns(m Merchant) map[string]string {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	out := map[string]string{}
	for _, o := range a.orders {
		if owns(m, o) {
			for _, at := range o.Attempts {
				out[at.TxnID] = o.OrderID
			}
		}
	}
	return out
}

// ShopDisputes lists the disputes about the shop's payments.
func (a *App) ShopDisputes(ctx context.Context, m Merchant) ([]ShopDispute, error) {
	src := a.cfg.Gateway.Disputes
	if src == nil {
		return nil, fmt.Errorf("%w: disputes are not connected on this server", ErrInvalid)
	}
	owned := a.shopTxns(m)
	if len(owned) == 0 {
		return []ShopDispute{}, nil
	}
	txns := make([]string, 0, len(owned))
	for t := range owned {
		txns = append(txns, t)
	}
	ds, err := src.Find(ctx, txns)
	if err != nil {
		return nil, err
	}
	out := []ShopDispute{}
	for _, d := range ds {
		if ref, ok := owned[d.TxnID]; ok { // never pass on a dispute the shop did not ask about
			d.OrderID = ref
			out = append(out, d)
		}
	}
	return out, nil
}

// AddShopEvidence passes the shop's words to a dispute about one of its payments.
func (a *App) AddShopEvidence(ctx context.Context, m Merchant, id, by, text string) (ShopDispute, error) {
	ds, err := a.ShopDisputes(ctx, m)
	if err != nil {
		return ShopDispute{}, err
	}
	for _, d := range ds {
		if d.ID == id {
			text = strings.TrimSpace(text)
			if text == "" || len(text) > 1000 {
				return ShopDispute{}, fmt.Errorf("%w: evidence is 1 to 1000 characters", ErrInvalid)
			}
			out, err := a.cfg.Gateway.Disputes.AddEvidence(ctx, id, d.TxnID, by, text)
			out.OrderID = d.OrderID
			return out, err
		}
	}
	return ShopDispute{}, ErrNotFound
}

func (a *App) disputeRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/disputes", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		if a.cfg.Gateway.Disputes == nil {
			writeJSON(w, 200, map[string]any{"disputes": []ShopDispute{}, "connected": false})
			return
		}
		ds, err := a.ShopDisputes(r.Context(), m)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"disputes": ds, "connected": true})
	})
	mux.HandleFunc("POST /gw/v1/disputes/{id}/evidence", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct {
			Text string `json:"text"`
		}
		if !readBody(w, r, &in) {
			return
		}
		by := "api"
		if p, isPerson := a.person(r); isPerson {
			by = p.Email
		}
		d, err := a.AddShopEvidence(r.Context(), m, r.PathValue("id"), by, in.Text)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, d)
	})
}

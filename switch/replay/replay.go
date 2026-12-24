// Package replay exports past payment attempts so that proposed risk rules can
// be tested on them before they go live (ADR-029). The raw VPAs never leave the
// switch: payers and payees are replaced by a keyed hash of the address plus
// the address's own handle ("3fa9c1d2e8b04a77@alpha"). The hash is stable, so a
// payer's attempts group together for velocity rules; the handle is kept, so
// rules that match a handle ("*@badbank") can be tested. A rule that names a
// particular person ("alice@alpha") cannot be tested this way, and callers are
// told so rather than shown a misleading "matches nothing".
package replay

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Sample is one past attempt as the switch recorded it.
type Sample struct {
	TxnID    string
	At       time.Time
	PayerVPA string
	PayeeVPA string
	Amount   int64
	State    string // the transaction's state now, for example SUCCESS
	Code     string // the response code it ended with, for example RISK_DECLINED
}

// Source lists attempts created in [from, to), oldest first, at most limit.
type Source interface {
	ReplaySamples(ctx context.Context, from, to time.Time, limit int) ([]Sample, error)
}

// Pseudonym replaces an address with a keyed hash and keeps its handle.
func Pseudonym(key []byte, vpa string) string {
	local, handle, hasHandle := strings.Cut(vpa, "@")
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(local))
	h := hex.EncodeToString(mac.Sum(nil))[:16]
	if !hasHandle {
		return h
	}
	return h + "@" + handle
}

// Exported is what leaves the switch.
type Exported struct {
	TxnID  string    `json:"txnId"`
	At     time.Time `json:"at"`
	Payer  string    `json:"payer"`
	Payee  string    `json:"payee"`
	Amount int64     `json:"amount"`
	State  string    `json:"state"`
	Code   string    `json:"code"`
}

// MaxLimit bounds one answer.
const MaxLimit = 50000

// Handler serves GET ?from=&to=&limit= (RFC 3339 times) with the bearer token.
// The token is the only credential: it reads pseudonymised history and nothing
// else, and the switch's payment path never depends on this handler.
func Handler(src Source, token string, key []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "unauthorised", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		to := time.Now()
		if v := q.Get("to"); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				http.Error(w, "bad to", http.StatusBadRequest)
				return
			}
			to = t
		}
		from := to.Add(-24 * time.Hour)
		if v := q.Get("from"); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				http.Error(w, "bad from", http.StatusBadRequest)
				return
			}
			from = t
		}
		if !from.Before(to) || to.Sub(from) > 31*24*time.Hour {
			http.Error(w, "the window must be positive and at most 31 days", http.StatusBadRequest)
			return
		}
		limit := MaxLimit
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				http.Error(w, "bad limit", http.StatusBadRequest)
				return
			}
			limit = min(n, MaxLimit)
		}
		got2, err := src.ReplaySamples(r.Context(), from, to, limit+1)
		if err != nil {
			http.Error(w, "the history cannot be read right now", http.StatusServiceUnavailable)
			return
		}
		truncated := len(got2) > limit
		if truncated {
			got2 = got2[:limit]
		}
		out := make([]Exported, 0, len(got2))
		for _, s := range got2 {
			out = append(out, Exported{TxnID: s.TxnID, At: s.At.UTC(), Payer: Pseudonym(key, s.PayerVPA), Payee: Pseudonym(key, s.PayeeVPA),
				Amount: s.Amount, State: s.State, Code: s.Code})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"samples": out, "truncated": truncated})
	})
}

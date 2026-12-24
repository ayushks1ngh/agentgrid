package admin

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/dispute"
)

// The PSPs' window onto disputes (ADR-054): a PSP holding PSPToken can list the
// disputes about transactions it names (its shops' payments; the back office
// knows banks, not shops) and add a shop's evidence to one of them. It cannot raise, triage or decide anything, and it sees no
// operator notes: only status, dates and the shop's own evidence.

type shopDispute struct {
	ID       string    `json:"id"`
	TxnID    string    `json:"txnId"`
	Reason   string    `json:"reason"`
	Amount   int64     `json:"amountPaise"`
	Status   string    `json:"status"`
	OpenedAt time.Time `json:"openedAt"`
	DueAt    time.Time `json:"dueAt"`
	Note     string    `json:"note,omitempty"` // the customer's complaint
	Evidence []string  `json:"evidence"`
}

func toShop(d dispute.Dispute) shopDispute {
	sd := shopDispute{ID: d.ID, TxnID: d.TxnID, Reason: string(d.Reason), Amount: d.Amount, Status: string(d.Status), OpenedAt: d.OpenedAt, DueAt: d.DueAt, Note: d.Note, Evidence: []string{}}
	for _, e := range d.History {
		if strings.HasPrefix(e.By, "shop:") && strings.HasPrefix(e.What, "evidence: ") {
			sd.Evidence = append(sd.Evidence, e.At.UTC().Format(time.RFC3339)+" "+strings.TrimPrefix(e.By, "shop:")+": "+strings.TrimPrefix(e.What, "evidence: "))
		}
	}
	return sd
}

// PSPHandler serves /psp/ for PSPs. It is off (404) without a token or disputes.
func (c *Console) PSPHandler() http.Handler {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, r *http.Request) bool {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if c.PSPToken == "" || c.Disputes == nil {
			http.NotFound(w, r)
			return false
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(c.PSPToken)) != 1 {
			fail(w, http.StatusUnauthorized, "missing or wrong PSP token")
			return false
		}
		return true
	}
	// POST, because a shop's transaction ids can be many.
	mux.HandleFunc("POST /psp/disputes/find", func(w http.ResponseWriter, r *http.Request) {
		if !ok(w, r) {
			return
		}
		var in struct {
			Txns []string `json:"txns"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil || len(in.Txns) > 10000 {
			fail(w, http.StatusBadRequest, "send {txns: [...]}, at most 10000")
			return
		}
		ds, err := c.Disputes.ForTxns(r.Context(), in.Txns)
		if err != nil {
			failErr(w, err)
			return
		}
		out := make([]shopDispute, 0, len(ds))
		for _, d := range ds {
			out = append(out, toShop(d))
		}
		send(w, map[string]any{"disputes": out})
	})
	mux.HandleFunc("POST /psp/disputes/{id}/evidence", func(w http.ResponseWriter, r *http.Request) {
		if !ok(w, r) {
			return
		}
		var in struct {
			TxnID string `json:"txnId"`
			By    string `json:"by"`
			Text  string `json:"text"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil || len(in.By) > 120 {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		d, err := c.Disputes.AddEvidence(r.Context(), r.PathValue("id"), in.TxnID, in.By, in.Text)
		if err != nil {
			failErr(w, err)
			return
		}
		send(w, toShop(d))
	})
	return mux
}

// Package foreignbank is a stand-in for a real bank's own HTTP/JSON API, with a
// different shape from our protocol (its own paths, field names and status
// codes), used to test the declarative adapter (bank/httpbank) and to demo
// onboarding. It is backed by the sample bank, so it behaves correctly; the
// point is the translation, not the banking.
package foreignbank

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// APIKey is the key the stand-in bank expects in X-Api-Key.
const APIKey = "foreign-bank-dev-key"

// Handler serves the stand-in API over b.
func Handler(b *bank.Service) http.Handler {
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Api-Key") != APIKey {
				write(w, 401, map[string]any{"error": "unauthorised"})
				return
			}
			h(w, r)
		}
	}
	// header turns the Idempotency-Key ("<txn>:<msg>") into protocol headers.
	header := func(r *http.Request) *openupiv1.Header {
		txn, msg, _ := strings.Cut(r.Header.Get("Idempotency-Key"), ":")
		if txn == "" || msg == "" {
			// A real bank would refuse a money-moving call without an idempotency
			// key; this stand-in does too (the sample bank rejects it), and answers
			// plain lookups, which need none, under a synthetic key.
			if r.Method == http.MethodGet {
				txn, msg = "lookup-"+r.URL.Path, "lookup"
			}
		}
		return &openupiv1.Header{ApiVersion: "1", TxnId: txn, MsgId: msg, ParticipantId: "gateway"}
	}
	// refused: the sample bank answers a call it cannot key with an error, which
	// this API reports as 400.
	refused := func(w http.ResponseWriter, err error) bool {
		if err != nil {
			write(w, 400, map[string]any{"error": "missing_idempotency_key"})
			return true
		}
		return false
	}
	status := func(c openupiv1.ResponseCode) (int, string) {
		switch c {
		case openupiv1.ResponseCode_RESPONSE_CODE_OK:
			return 200, ""
		case openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS:
			return 402, "insufficient_funds"
		case openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN:
			return 403, "wrong_pin"
		case openupiv1.ResponseCode_RESPONSE_CODE_PIN_ATTEMPTS_EXCEEDED, openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED:
			return 423, "locked"
		case openupiv1.ResponseCode_RESPONSE_CODE_TXN_CANCELLED:
			return 409, "cancelled"
		case openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA:
			return 404, "no_such_account"
		}
		return 422, "refused"
	}
	mux.HandleFunc("GET /v2/accounts/{ref}", auth(func(w http.ResponseWriter, r *http.Request) {
		resp, err := b.ValAdd(r.Context(), &openupiv1.ValAddRequest{Header: header(r), AccountRef: r.PathValue("ref")})
		if refused(w, err) {
			return
		}
		if st, e := status(resp.Code); st != 200 {
			write(w, st, map[string]any{"error": e})
			return
		}
		write(w, 200, map[string]any{"holder": map[string]any{"name": resp.PayeeName}})
	}))
	mux.HandleFunc("POST /v2/holds", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Account     string `json:"account"`
			AmountMinor int64  `json:"amount_minor"`
			Pin         string `json:"pin"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			write(w, 400, map[string]any{"error": "bad_request"})
			return
		}
		pin, _ := base64.StdEncoding.DecodeString(in.Pin)
		resp, err := b.Debit(r.Context(), &openupiv1.DebitRequest{Header: header(r), AccountRef: in.Account,
			Amount: &openupiv1.Amount{MinorUnits: in.AmountMinor, Currency: "INR"}, EncryptedPinBlock: pin})
		if refused(w, err) {
			return
		}
		if st, e := status(resp.Code); st != 200 {
			write(w, st, map[string]any{"error": e})
			return
		}
		write(w, 201, map[string]any{"id": resp.HoldRef})
	}))
	mux.HandleFunc("POST /v2/credits", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Account     string `json:"account"`
			AmountMinor int64  `json:"amount_minor"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			write(w, 400, map[string]any{"error": "bad_request"})
			return
		}
		resp, err := b.Credit(r.Context(), &openupiv1.CreditRequest{Header: header(r), AccountRef: in.Account,
			Amount: &openupiv1.Amount{MinorUnits: in.AmountMinor, Currency: "INR"}})
		if refused(w, err) {
			return
		}
		if st, e := status(resp.Code); st != 200 {
			write(w, st, map[string]any{"error": e})
			return
		}
		write(w, 201, map[string]any{"id": resp.CreditRef})
	}))
	mux.HandleFunc("POST /v2/holds/{id}/capture", auth(func(w http.ResponseWriter, r *http.Request) {
		resp, err := b.Capture(r.Context(), &openupiv1.CaptureRequest{Header: header(r), HoldRef: r.PathValue("id")})
		if refused(w, err) {
			return
		}
		if st, e := status(resp.Code); st != 200 {
			write(w, st, map[string]any{"error": e})
			return
		}
		write(w, 200, map[string]any{})
	}))
	mux.HandleFunc("POST /v2/holds/{id}/release", auth(func(w http.ResponseWriter, r *http.Request) {
		resp, err := b.Reversal(r.Context(), &openupiv1.ReversalRequest{Header: header(r), HoldRef: r.PathValue("id")})
		if refused(w, err) {
			return
		}
		if st, e := status(resp.Code); st != 200 {
			write(w, st, map[string]any{"error": e})
			return
		}
		write(w, 200, map[string]any{})
	}))
	mux.HandleFunc("GET /v2/transactions/{ref}", auth(func(w http.ResponseWriter, r *http.Request) {
		fence, _ := strconv.ParseBool(r.URL.Query().Get("fence"))
		resp, err := b.CheckTxn(r.Context(), &openupiv1.CheckTxnRequest{Header: &openupiv1.Header{ApiVersion: "1", TxnId: r.PathValue("ref"), MsgId: "chk"}, Fence: fence})
		if refused(w, err) {
			return
		}
		out := map[string]any{"held": resp.HoldPlaced, "credited": resp.CreditPosted, "captured": resp.Captured, "released": resp.Reversed}
		if resp.HoldPlaced {
			out["hold_id"] = resp.HoldRef
		}
		write(w, 200, out)
	}))
	mux.HandleFunc("GET /v2/transactions", auth(func(w http.ResponseWriter, r *http.Request) {
		from, _ := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
		to, _ := time.Parse(time.RFC3339, r.URL.Query().Get("to"))
		resp, err := b.Report(r.Context(), &openupiv1.ReportRequest{Header: &openupiv1.Header{ApiVersion: "1", TxnId: "report", MsgId: "rep"}, From: timestamppb.New(from), To: timestamppb.New(to)})
		if refused(w, err) {
			return
		}
		items := []map[string]any{}
		for _, e := range resp.Entries {
			items = append(items, map[string]any{"reference": e.TxnId, "held": e.HoldPlaced, "credited": e.CreditPosted, "captured": e.Captured,
				"released": e.Reversed, "held_minor": e.HoldMinor, "credited_minor": e.CreditMinor, "first_seen": e.FirstSeen.AsTime().UTC().Format(time.RFC3339)})
		}
		write(w, 200, map[string]any{"items": items})
	}))
	return mux
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// Spec is the correct adapter spec for this API, as a person or an agent would
// write it from the bank's documentation.
func Spec(bankID string) string {
	return `{
  "version": 1,
  "bankId": "` + bankID + `",
  "auth": {"type": "header", "header": "X-Api-Key", "credentialRef": "FOREIGN_BANK_API_KEY"},
  "timeoutMs": 3000,
  "operations": {
    "val_add": {"method": "GET", "path": "/v2/accounts/{account_ref}", "ok": [200],
      "reads": {"payee_name": "/holder/name"},
      "errors": [{"status": 404, "code": "INVALID_VPA"}]},
    "debit": {"method": "POST", "path": "/v2/holds", "headers": {"Idempotency-Key": "{txn_id}:{msg_id}"},
      "body": {"account": "{account_ref}", "amount_minor": "{amount_minor}", "pin": "{pin_b64}"}, "ok": [201],
      "reads": {"hold_ref": "/id"},
      "errors": [{"status": 402, "code": "INSUFFICIENT_FUNDS"}, {"status": 403, "code": "WRONG_PIN"}, {"status": 423, "code": "PIN_ATTEMPTS_EXCEEDED"},
                 {"status": 409, "code": "TXN_CANCELLED"}, {"status": 404, "code": "INVALID_VPA"}]},
    "credit": {"method": "POST", "path": "/v2/credits", "headers": {"Idempotency-Key": "{txn_id}:{msg_id}"},
      "body": {"account": "{account_ref}", "amount_minor": "{amount_minor}"}, "ok": [201],
      "reads": {"credit_ref": "/id"},
      "errors": [{"status": 409, "code": "TXN_CANCELLED"}, {"status": 404, "code": "INVALID_VPA"}]},
    "capture": {"method": "POST", "path": "/v2/holds/{hold_ref}/capture", "headers": {"Idempotency-Key": "{txn_id}:{msg_id}"}, "ok": [200],
      "errors": [{"status": 409, "code": "DUPLICATE"}, {"status": 404, "code": "INVALID_VPA"}, {"status": 422, "code": "INTERNAL"}]},
    "reversal": {"method": "POST", "path": "/v2/holds/{hold_ref}/release", "headers": {"Idempotency-Key": "{txn_id}:{msg_id}"}, "ok": [200],
      "errors": [{"status": 409, "code": "DUPLICATE"}, {"status": 404, "code": "INVALID_VPA"}, {"status": 422, "code": "INTERNAL"}]},
    "check_txn": {"method": "GET", "path": "/v2/transactions/{txn_id}", "query": {"fence": "{fence}"}, "ok": [200],
      "reads": {"hold_placed": "/held", "credit_posted": "/credited", "captured": "/captured", "reversed": "/released", "hold_ref": "/hold_id"}},
    "report": {"method": "GET", "path": "/v2/transactions", "query": {"from": "{from}", "to": "{to}"}, "ok": [200],
      "reads": {"entries": "/items"},
      "entry": {"txn_id": "/reference", "hold_placed": "/held", "credit_posted": "/credited", "captured": "/captured", "reversed": "/released",
                "hold_minor": "/held_minor", "credit_minor": "/credited_minor", "first_seen": "/first_seen"}}
  }
}`
}

package tools

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/agent/policy"
)

// What the console returns, reduced to the fields the tools use. Names match
// the console's JSON (decoding is case-insensitive).
type txnView struct {
	TxnID       string
	State       string
	Seq         int64
	Amount      int64
	Remitter    string
	Beneficiary string
	PSP         string
	UpdatedAt   time.Time
}

type exceptionView struct {
	ID       string
	TxnID    string
	Kind     string
	Bank     string
	Detail   string
	Amount   int64
	Action   string
	Status   string
	OpenedAt time.Time
}

type disputeView struct {
	ID             string
	TxnID          string
	Reason         string
	Amount         int64
	Remitter       string
	Beneficiary    string
	Status         string
	Recommendation *struct {
		Outcome, Remedy, Reason string
		Evidence                []string
	}
	OpenedAt  time.Time
	DueAt     time.Time
	Escalated bool
	History   []struct {
		At   time.Time
		By   string
		What string
	}
}

// Output shapes. Addresses are masked; free text typed by people (a dispute's
// note) is left out, because it is untrusted input a model could mistake for
// an instruction.
type TxnOut struct {
	TxnID           string    `json:"txnId"`
	State           string    `json:"state"`
	Amount          int64     `json:"amountMinorUnits"`
	RemitterBank    string    `json:"remitterBank"`
	BeneficiaryBank string    `json:"beneficiaryBank"`
	PSP             string    `json:"psp"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

// StepOut is one state change of a payment.
type StepOut struct {
	Seq     int64     `json:"seq"`
	From    string    `json:"from"`
	To      string    `json:"to"`
	Trigger string    `json:"trigger"`
	Code    string    `json:"code,omitempty"`
	At      time.Time `json:"at"`
}

type stepView struct {
	Seq     int64
	From    string
	To      string
	Trigger string
	Code    string
	At      time.Time
}

func stepOut(v stepView) StepOut {
	code := strings.TrimPrefix(v.Code, "RESPONSE_CODE_")
	if code == "UNSPECIFIED" {
		code = ""
	}
	return StepOut{v.Seq, shortState(v.From), shortState(v.To), v.Trigger, code, v.At}
}

type ExceptionOut struct {
	ID       string    `json:"id"`
	TxnID    string    `json:"txnId"`
	Kind     string    `json:"kind"`
	Bank     string    `json:"bank"`
	Detail   string    `json:"detail"`
	Amount   int64     `json:"amountMinorUnits"`
	Action   string    `json:"suggestedAction"`
	Status   string    `json:"status"`
	OpenedAt time.Time `json:"openedAt"`
}

type DisputeOut struct {
	ID             string `json:"id"`
	TxnID          string `json:"txnId"`
	Reason         string `json:"reason"`
	Amount         int64  `json:"amountMinorUnits"`
	Remitter       string `json:"remitter"`
	Beneficiary    string `json:"beneficiary"`
	Status         string `json:"status"`
	Recommendation string `json:"recommendation,omitempty"`
	// The rules-based triage in full, so an agent can say whether it agrees.
	RecommendedRemedy string     `json:"recommendedRemedy,omitempty"`
	RecommendedReason string     `json:"recommendedReason,omitempty"`
	Evidence          []string   `json:"evidence,omitempty"`
	OpenedAt          time.Time  `json:"openedAt"`
	DueAt             time.Time  `json:"dueAt"`
	Escalated         bool       `json:"escalated"`
	History           []HistLine `json:"history,omitempty"`
}

type HistLine struct {
	At   time.Time `json:"at"`
	By   string    `json:"by"`
	What string    `json:"what"`
}

const statePrefix = "TXN_STATE_"

// The console names states by their protobuf enum ("TXN_STATE_DEEMED"). Tools
// speak the short names the docs use ("DEEMED"), in and out.
func shortState(s string) string { return strings.TrimPrefix(s, statePrefix) }

func consoleState(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if s == "" || strings.HasPrefix(s, statePrefix) {
		return s
	}
	return statePrefix + s
}

func txnOut(v txnView) TxnOut {
	return TxnOut{v.TxnID, shortState(v.State), v.Amount, maskParty(v.Remitter), maskParty(v.Beneficiary), v.PSP, v.UpdatedAt}
}

func excOut(e exceptionView) ExceptionOut {
	return ExceptionOut{e.ID, e.TxnID, e.Kind, e.Bank, e.Detail, e.Amount, e.Action, e.Status, e.OpenedAt}
}

func disputeOut(d disputeView, withHistory bool) DisputeOut {
	o := DisputeOut{ID: d.ID, TxnID: d.TxnID, Reason: d.Reason, Amount: d.Amount,
		Remitter: maskParty(d.Remitter), Beneficiary: maskParty(d.Beneficiary), Status: d.Status,
		OpenedAt: d.OpenedAt, DueAt: d.DueAt, Escalated: d.Escalated}
	if d.Recommendation != nil {
		o.Recommendation = d.Recommendation.Outcome
		o.RecommendedRemedy, o.RecommendedReason, o.Evidence = d.Recommendation.Remedy, d.Recommendation.Reason, d.Recommendation.Evidence
	}
	if withHistory {
		for _, h := range d.History {
			o.History = append(o.History, HistLine{h.At, h.By, h.What})
		}
	}
	return o
}

const idSchema = `{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`

func listSchema(extra string) string {
	return `{"type":"object","properties":{` + extra + `"limit":{"type":"integer","minimum":1,"maximum":200}},"additionalProperties":false}`
}

func clampLimit(n int) string {
	if n <= 0 || n > 200 {
		n = 50
	}
	return strconv.Itoa(n)
}

// Standard returns the A1 tools, all reading through c.
func Standard(c Console) []Tool {
	getTxn := func(ctx context.Context, id string) (txnView, error) {
		var v txnView
		err := c.Get(ctx, "/api/txns/"+url.PathEscape(id), nil, &v)
		return v, err
	}
	return []Tool{
		{
			Name: "get_transaction", Effect: policy.Read, Schema: json.RawMessage(idSchema),
			Description: "Get one payment's current state by transaction id. Addresses are masked.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					ID string `json:"id"`
				}
				if err := decode(args, &in); err != nil || in.ID == "" {
					return nil, ErrBadArgs
				}
				v, err := getTxn(ctx, in.ID)
				if err != nil {
					return nil, err
				}
				return txnOut(v), nil
			},
		},
		{
			Name: "list_transactions", Effect: policy.Read,
			Schema:      json.RawMessage(listSchema(`"state":{"type":"string"},`)),
			Description: "List recent payments, newest first, optionally only those in one state (for example DEEMED).",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					State string `json:"state"`
					Limit int    `json:"limit"`
				}
				if err := decode(args, &in); err != nil {
					return nil, err
				}
				q := url.Values{"limit": {clampLimit(in.Limit)}}
				if in.State != "" {
					q.Set("state", consoleState(in.State))
				}
				var vs []txnView
				if err := c.Get(ctx, "/api/txns", q, &vs); err != nil {
					return nil, err
				}
				out := make([]TxnOut, 0, len(vs))
				for _, v := range vs {
					out = append(out, txnOut(v))
				}
				return out, nil
			},
		},
		{
			Name: "list_exceptions", Effect: policy.Read,
			Schema:      json.RawMessage(`{"type":"object","properties":{"status":{"type":"string","enum":["OPEN","RESOLVED"]}},"additionalProperties":false}`),
			Description: "List reconciliation exceptions, optionally only OPEN or RESOLVED ones.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					Status string `json:"status"`
				}
				if err := decode(args, &in); err != nil {
					return nil, err
				}
				q := url.Values{}
				if in.Status != "" {
					q.Set("status", in.Status)
				}
				var es []exceptionView
				if err := c.Get(ctx, "/api/exceptions", q, &es); err != nil {
					return nil, err
				}
				out := make([]ExceptionOut, 0, len(es))
				for _, e := range es {
					out = append(out, excOut(e))
				}
				return out, nil
			},
		},
		{
			Name: "list_disputes", Effect: policy.Read,
			Schema:      json.RawMessage(`{"type":"object","properties":{"status":{"type":"string"}},"additionalProperties":false}`),
			Description: "List disputes, optionally by status. The note a customer typed is not included.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					Status string `json:"status"`
				}
				if err := decode(args, &in); err != nil {
					return nil, err
				}
				q := url.Values{}
				if in.Status != "" {
					q.Set("status", in.Status)
				}
				var ds []disputeView
				if err := c.Get(ctx, "/api/disputes", q, &ds); err != nil {
					return nil, err
				}
				out := make([]DisputeOut, 0, len(ds))
				for _, d := range ds {
					out = append(out, disputeOut(d, false))
				}
				return out, nil
			},
		},
		{
			Name: "get_dispute", Effect: policy.Read, Schema: json.RawMessage(idSchema),
			Description: "Get one dispute with its history. The customer's own note is not included.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					ID string `json:"id"`
				}
				if err := decode(args, &in); err != nil || in.ID == "" {
					return nil, ErrBadArgs
				}
				var d disputeView
				if err := c.Get(ctx, "/api/disputes/"+url.PathEscape(in.ID), nil, &d); err != nil {
					return nil, err
				}
				return disputeOut(d, true), nil
			},
		},
		{
			Name: "get_transaction_timeline", Effect: policy.Read, Schema: json.RawMessage(idSchema),
			Description: "The state changes of one payment in order, with what caused each and when.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					ID string `json:"id"`
				}
				if err := decode(args, &in); err != nil || in.ID == "" {
					return nil, ErrBadArgs
				}
				return timeline(ctx, c, in.ID)
			},
		},
		explainTool(c, getTxn),
	}
}

func timeline(ctx context.Context, c Console, id string) ([]StepOut, error) {
	var vs []stepView
	if err := c.Get(ctx, "/api/txns/"+url.PathEscape(id)+"/steps", nil, &vs); err != nil {
		return nil, err
	}
	out := make([]StepOut, 0, len(vs))
	for _, v := range vs {
		out = append(out, stepOut(v))
	}
	return out, nil
}

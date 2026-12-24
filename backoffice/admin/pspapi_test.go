package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
)

func TestAPSPSeesOnlyTheDisputesItNamesAndAddsEvidence(t *testing.T) {
	c, _ := newConsole(t)
	c.PSPToken = "psp-tok"
	srv := httptestServer(t, c)
	addTxn(c, "t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	addTxn(c, "t2", openupiv1.TxnState_TXN_STATE_SUCCESS, 700)
	ctx := context.Background()
	d1, _ := c.Disputes.Raise(ctx, dispute.RaiseRequest{TxnID: "t1", Reason: dispute.ReasonWrongAmount, RaisedBy: "psp-alpha", Note: "charged twice?"})
	c.Disputes.Raise(ctx, dispute.RaiseRequest{TxnID: "t2", Reason: dispute.ReasonOther, RaisedBy: "psp-alpha"})
	c.Disputes.Triage(ctx, d1.ID) // an operator note the shop must not see

	if code, _ := call(t, srv, "POST", "/psp/disputes/find", "", map[string]any{"txns": []string{"t1"}}, "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
	if code, _ := call(t, srv, "GET", "/api/disputes", "", nil, "psp-tok"); code != http.StatusUnauthorized {
		t.Fatalf("the PSP token opened the operator API: %d", code)
	}
	code, body := call(t, srv, "POST", "/psp/disputes/find", "", map[string]any{"txns": []string{"t1"}}, "psp-tok")
	list, _ := body["disputes"].([]any)
	if code != 200 || len(list) != 1 {
		t.Fatalf("find: %d %v", code, body)
	}
	one := list[0].(map[string]any)
	if one["txnId"] != "t1" || one["note"] != "charged twice?" {
		t.Fatalf("dispute: %v", one)
	}
	if code, _ := call(t, srv, "POST", "/psp/disputes/"+d1.ID+"/evidence", "", map[string]any{"txnId": "t2", "by": "owner@shop", "text": "delivered"}, "psp-tok"); code != http.StatusNotFound {
		t.Fatalf("evidence with another transaction: %d", code)
	}
	code, body = call(t, srv, "POST", "/psp/disputes/"+d1.ID+"/evidence", "", map[string]any{"txnId": "t1", "by": "owner@shop", "text": "Invoice DS/2026-27/0001, delivered 28 Oct"}, "psp-tok")
	ev, _ := body["evidence"].([]any)
	if code != 200 || len(ev) != 1 || !strings.Contains(ev[0].(string), "owner@shop: Invoice DS/2026-27/0001") {
		t.Fatalf("evidence: %d %v", code, body)
	}
	got, _ := c.Disputes.Get(ctx, d1.ID)
	if last := got.History[len(got.History)-1]; last.By != "shop:owner@shop" || got.Status == dispute.StatusRejected {
		t.Fatalf("history: %+v", last)
	}
	// The operator still decides; the shop's words are history, not a decision.
	c.Disputes.Decide(ctx, d1.ID, dispute.Decision{Outcome: dispute.OutcomeReject, By: "ops@bo", Note: "evidence holds"})
	if code, _ := call(t, srv, "POST", "/psp/disputes/"+d1.ID+"/evidence", "", map[string]any{"txnId": "t1", "by": "x", "text": "more"}, "psp-tok"); code != http.StatusConflict {
		t.Fatalf("evidence after the decision: %d", code)
	}
}

func TestThePSPWindowIsOffWithoutAToken(t *testing.T) {
	c, _ := newConsole(t)
	srv := httptestServer(t, c)
	if code, _ := call(t, srv, "POST", "/psp/disputes/find", "", map[string]any{"txns": []string{}}, ""); code != http.StatusNotFound {
		t.Fatalf("off: %d", code)
	}
}

func httptestServer(t *testing.T, c *Console) *httptest.Server {
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	return srv
}

package app_test

import (
	"strings"
	"testing"
)

func paidOrder(t *testing.T, g *gw, ref, amount string) string {
	t.Helper()
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"`+ref+`","amount":"`+amount+`"}`)
	id := orderID(b)
	if c, pb := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); c != 200 || !strings.Contains(pb, "PAID") {
		t.Fatalf("pay: %d %s", c, pb)
	}
	return id
}

func TestARefundAboveTheLimitWaitsForASecondPerson(t *testing.T) {
	g := newGW(t, false, paidReply)
	owner := &browser{g: g}
	owner.register(t, "owner@shop.example", key)
	fin := member(t, g, owner, "fin@shop.example", "finance")
	fin2 := member(t, g, owner, "fin2@shop.example", "finance")
	sup := member(t, g, owner, "sup@shop.example", "support")

	if c, _, _ := fin.do(t, "POST", "/gw/v1/settings", fin.csrf, `{"refundApprovalOver":"100.00"}`); c != 403 {
		t.Fatalf("finance set the limit: %d", c)
	}
	if c, _, b := owner.do(t, "POST", "/gw/v1/settings", owner.csrf, `{"refundApprovalOver":"100.00"}`); c != 200 || !strings.Contains(b, `"refundApprovalOverPaise":10000`) {
		t.Fatalf("owner set the limit: %d %s", c, b)
	}
	big := paidOrder(t, g, "B1", "500.00")
	before := len(g.sw.seen)
	c, _, body := fin.do(t, "POST", "/gw/v1/orders/"+big+"/refunds", fin.csrf, `{"refundId":"rf-1","pin":"1234"}`)
	if c != 202 || !strings.Contains(body, `"status":"PENDING"`) || !strings.Contains(body, `"amountPaise":50000`) {
		t.Fatalf("big refund: %d %s", c, body)
	}
	if len(g.sw.seen) != before {
		t.Fatal("money moved before a second person approved")
	}
	if c, _, b := fin.do(t, "POST", "/gw/v1/refund-requests/rf-1/approve", fin.csrf, `{"pin":"1234"}`); c != 400 || !strings.Contains(b, "second person") {
		t.Fatalf("the requester approved their own refund: %d %s", c, b)
	}
	if c, _, _ := sup.do(t, "POST", "/gw/v1/refund-requests/rf-1/approve", sup.csrf, `{"pin":"1234"}`); c != 403 {
		t.Fatalf("support approved a refund: %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/refund-requests/rf-1/approve", key, `{"pin":"1234"}`); c != 403 {
		t.Fatalf("the API key approved as if it were a person: %d", c)
	}
	c, _, body = fin2.do(t, "POST", "/gw/v1/refund-requests/rf-1/approve", fin2.csrf, `{"pin":"1234"}`)
	if c != 200 || !strings.Contains(body, `"status":"APPROVED"`) || !strings.Contains(body, `"decidedBy":"fin2@shop.example"`) {
		t.Fatalf("second person approved: %d %s", c, body)
	}
	if len(g.sw.seen) != before+1 {
		t.Fatalf("the approved refund did not move money once: %d", len(g.sw.seen)-before)
	}
	if c, _, _ := owner.do(t, "POST", "/gw/v1/refund-requests/rf-1/approve", owner.csrf, `{"pin":"1234"}`); c != 409 || len(g.sw.seen) != before+1 {
		t.Fatalf("approved twice: %d", c)
	}
}

func TestBelowTheLimitAndByKeyARefundIsImmediateAndRejectsAreFinal(t *testing.T) {
	g := newGW(t, false, paidReply)
	owner := &browser{g: g}
	owner.register(t, "owner@shop.example", key)
	owner.do(t, "POST", "/gw/v1/settings", owner.csrf, `{"refundApprovalOver":"100.00"}`)
	small := paidOrder(t, g, "S1", "50.00")
	if c, _, b := owner.do(t, "POST", "/gw/v1/orders/"+small+"/refunds", owner.csrf, `{"refundId":"rf-s","pin":"1234"}`); c != 200 || strings.Contains(b, "PENDING") {
		t.Fatalf("a small refund was held: %d %s", c, b)
	}
	big := paidOrder(t, g, "B2", "500.00")
	if c, b := g.do(t, "POST", "/gw/v1/orders/"+big+"/refunds", key, `{"refundId":"rf-k","amount":"200.00","pin":"1234"}`); c != 200 || strings.Contains(b, "PENDING") {
		t.Fatalf("a server's refund was held: %d %s", c, b)
	}
	fin := member(t, g, owner, "fin@shop.example", "finance")
	fin.do(t, "POST", "/gw/v1/orders/"+big+"/refunds", fin.csrf, `{"refundId":"rf-r","amount":"150.00","pin":"1234"}`)
	if c, _, b := owner.do(t, "POST", "/gw/v1/refund-requests/rf-r/reject", owner.csrf, ""); c != 200 || !strings.Contains(b, "REJECTED") {
		t.Fatalf("reject: %d %s", c, b)
	}
	if c, _, _ := owner.do(t, "POST", "/gw/v1/refund-requests/rf-r/approve", owner.csrf, `{"pin":"1234"}`); c != 409 {
		t.Fatalf("a rejected request was approved: %d", c)
	}
	_, _, list := owner.do(t, "GET", "/gw/v1/refund-requests", "", "")
	if !strings.Contains(list, `"rf-r"`) {
		t.Fatalf("list: %s", list)
	}
}

func TestTheLimitAndAWaitingRequestSurviveARestart(t *testing.T) {
	g, _ := newDurable(t, false, paidReply)
	owner := &browser{g: g}
	owner.register(t, "owner@shop.example", key)
	owner.do(t, "POST", "/gw/v1/settings", owner.csrf, `{"refundApprovalOver":"10.00"}`)
	fin := member(t, g, owner, "fin@shop.example", "finance")
	id := paidOrder(t, g, "D1", "50.00")
	fin.do(t, "POST", "/gw/v1/orders/"+id+"/refunds", fin.csrf, `{"refundId":"rf-d","pin":"1234"}`)
	g.restart(t)
	if _, _, b := owner.do(t, "GET", "/gw/v1/settings", "", ""); !strings.Contains(b, `"refundApprovalOverPaise":1000`) {
		t.Fatalf("limit after restart: %s", b)
	}
	if c, _, b := owner.do(t, "POST", "/gw/v1/refund-requests/rf-d/approve", owner.csrf, `{"pin":"1234"}`); c != 200 || !strings.Contains(b, "APPROVED") {
		t.Fatalf("approve after restart: %d %s", c, b)
	}
}

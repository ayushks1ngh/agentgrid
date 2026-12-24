package app_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

// fakeDisputes plays the back office: it answers about any transaction asked, and also
// (wrongly) about one not asked, which the PSP must not pass on.
type fakeDisputes struct {
	asked    []string
	evidence []string
}

func (f *fakeDisputes) Find(_ context.Context, txns []string) ([]app.ShopDispute, error) {
	f.asked = txns
	out := []app.ShopDispute{{ID: "D-other", TxnID: "someone-elses-txn", Status: "OPEN"}}
	for _, t := range txns {
		out = append(out, app.ShopDispute{ID: "D-" + t[:6], TxnID: t, Status: "INVESTIGATING", Reason: "WRONG_AMOUNT"})
	}
	return out, nil
}

func (f *fakeDisputes) AddEvidence(_ context.Context, id, txn, by, text string) (app.ShopDispute, error) {
	f.evidence = append(f.evidence, id+"|"+txn+"|"+by+"|"+text)
	return app.ShopDispute{ID: id, TxnID: txn, Evidence: []string{by + ": " + text}}, nil
}

func TestAShopSeesDisputesAboutItsOwnPaymentsOnly(t *testing.T) {
	g := newGW(t, false, paidReply)
	fd := &fakeDisputes{}
	g.cfg.Gateway.Disputes = fd
	g.start(t)
	owner := &browser{g: g}
	owner.register(t, "owner@shop.example", key)
	paidOrder(t, g, "O1", "40.00")
	c, b := g.do(t, "GET", "/gw/v1/disputes", key, "")
	var out struct{ Disputes []app.ShopDispute }
	json.Unmarshal([]byte(b), &out)
	if c != 200 || len(out.Disputes) != 1 || out.Disputes[0].OrderID != "O1" || len(fd.asked) != 1 {
		t.Fatalf("disputes: %d %s (asked %v)", c, b, fd.asked)
	}
	id := out.Disputes[0].ID
	if c, _ := g.do(t, "POST", "/gw/v1/disputes/D-other/evidence", key, `{"text":"not mine"}`); c != 404 {
		t.Fatalf("evidence on another shop's dispute: %d", c)
	}
	c, _, eb := owner.do(t, "POST", "/gw/v1/disputes/"+id+"/evidence", owner.csrf, `{"text":"Delivered on 28 Oct, signed receipt"}`)
	if c != 200 || len(fd.evidence) != 1 || !strings.HasSuffix(fd.evidence[0], "|owner@shop.example|Delivered on 28 Oct, signed receipt") || !strings.Contains(fd.evidence[0], fd.asked[0]) {
		t.Fatalf("evidence: %d %s %v", c, eb, fd.evidence)
	}
}

func TestDisputesAreOffWhenNotConnected(t *testing.T) {
	g := newGW(t, false, paidReply)
	if c, b := g.do(t, "GET", "/gw/v1/disputes", key, ""); c != 200 || !strings.Contains(b, `"connected":false`) {
		t.Fatalf("not connected: %d %s", c, b)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/disputes/D-1/evidence", key, `{"text":"x"}`); c != 400 {
		t.Fatalf("evidence when not connected: %d", c)
	}
}

func TestTheBackofficeAdapterSpeaksItsWindow(t *testing.T) {
	var gotAuth, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		var b strings.Builder
		buf := make([]byte, 512)
		n, _ := r.Body.Read(buf)
		b.Write(buf[:n])
		gotBody = b.String()
		switch r.URL.Path {
		case "/psp/disputes/find":
			w.Write([]byte(`{"disputes":[{"id":"D-1","txnId":"t1","status":"OPEN","amountPaise":500,"evidence":[]}]}`))
		case "/psp/disputes/D-9/evidence":
			w.WriteHeader(http.StatusConflict)
		default:
			w.Write([]byte(`{"id":"D-1","txnId":"t1","evidence":["x"]}`))
		}
	}))
	defer srv.Close()
	b := app.BackofficeDisputes{URL: srv.URL, Token: "tok"}
	ds, err := b.Find(context.Background(), []string{"t1"})
	if err != nil || len(ds) != 1 || ds[0].Amount != 500 || gotAuth != "Bearer tok" || gotBody != `{"txns":["t1"]}` {
		t.Fatalf("find: %v %+v %q %q", err, ds, gotAuth, gotBody)
	}
	if _, err := b.AddEvidence(context.Background(), "D-1", "t1", "me", "text"); err != nil || gotPath != "/psp/disputes/D-1/evidence" {
		t.Fatalf("evidence: %v %s", err, gotPath)
	}
	if _, err := b.AddEvidence(context.Background(), "D-9", "t1", "me", "text"); err == nil || !strings.Contains(err.Error(), "decided") {
		t.Fatalf("conflict: %v", err)
	}
}

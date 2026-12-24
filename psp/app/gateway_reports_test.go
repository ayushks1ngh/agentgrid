package app_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

func TestTheStatementAddsPaymentsAndRefundsAndKeepsDoubtApart(t *testing.T) {
	g := newGW(t, false, paidReply)
	paid := paidOrder(t, g, "-SUM.A1", "100.00") // a shop id a spreadsheet would read as a formula
	paidOrder(t, g, "B2", "50.00")
	if c, b := g.do(t, "POST", "/gw/v1/orders/"+paid+"/refunds", key, `{"refundId":"r1","amount":"30.00","pin":"1234"}`); c != 200 {
		t.Fatalf("refund: %d %s", c, b)
	}
	// One more order whose payment the bank has not answered.
	g.sw.reply = func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		return &openupiv1.PayResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_DEEMED, State: openupiv1.TxnState_TXN_STATE_DEEMED}, nil
	}
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"C3","amount":"20.00"}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(b)+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)

	c, body := g.do(t, "GET", "/gw/v1/reports/statement?from=2026-10-01&to=2026-10-31", key, "")
	var st struct {
		Paid, Refunded, Net, InDoubt int64 `json:"-"`
		PaidP                        int64 `json:"paidPaise"`
		RefP                         int64 `json:"refundedPaise"`
		NetP                         int64 `json:"netPaise"`
		DoubtP                       int64 `json:"inDoubtPaise"`
		Payments, Refunds            int
		Days                         map[string]int64
	}
	json.Unmarshal([]byte(body), &st)
	if c != 200 || st.PaidP != 15000 || st.RefP != 3000 || st.NetP != 12000 || st.DoubtP != 2000 || st.Payments != 2 || st.Refunds != 1 || st.Days["2026-10-27"] != 12000 {
		t.Fatalf("statement: %d %s", c, body)
	}
	if _, empty := g.do(t, "GET", "/gw/v1/reports/statement?from=2026-09-01&to=2026-09-30", key, ""); !strings.Contains(empty, `"paidPaise":0`) {
		t.Fatalf("another month: %s", empty)
	}
	for _, bad := range []string{"from=2026-10-31&to=2026-10-01", "from=yesterday&to=2026-10-01", "from=2024-01-01&to=2026-10-01"} {
		if c, _ := g.do(t, "GET", "/gw/v1/reports/statement?"+bad, key, ""); c != 400 {
			t.Errorf("%s: %d", bad, c)
		}
	}

	_, csvBody := g.do(t, "GET", "/gw/v1/reports/statement?from=2026-10-01&to=2026-10-31&format=csv", key, "")
	if !strings.Contains(csvBody, "'-SUM.A1") || strings.Contains(csvBody, ",-SUM") || !strings.Contains(csvBody, "Net,,,,,,,,120.00") || !strings.Contains(csvBody, "IN_DOUBT") {
		t.Fatalf("csv:\n%s", csvBody)
	}

	resp, err := http.Get(g.ts.URL + "/gw/v1/reports/statement?from=2026-10-01&to=2026-10-31&format=xlsx")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("a statement without the key: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", g.ts.URL+"/gw/v1/reports/statement?from=2026-10-01&to=2026-10-31&format=xlsx", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("xlsx is not a zip: %v", err)
	}
	var sheet string
	for _, f := range zr.File {
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		if err := xml.Unmarshal(data, new(struct{})); err != nil && !strings.HasSuffix(f.Name, ".rels") {
			t.Errorf("%s is not well-formed XML: %v", f.Name, err)
		}
		if f.Name == "xl/worksheets/sheet1.xml" {
			sheet = string(data)
		}
	}
	if !strings.Contains(sheet, "<v>100.00</v>") || !strings.Contains(sheet, "<v>-30.00</v>") || !strings.Contains(sheet, "'-SUM.A1") {
		t.Fatalf("sheet: %s", sheet)
	}
	_ = time.Now
}

func TestAStatementShowsOnlyTheCallersMode(t *testing.T) {
	g := newGW(t, false, paidReply)
	tk := testKey(t, g)
	id := testOrder(t, g, tk, "T9")
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"success@sandbox","pin":"1234"}`)
	if _, b := g.do(t, "GET", "/gw/v1/reports/statement?from=2026-10-01&to=2026-10-31", key, ""); strings.Contains(b, "T9") {
		t.Fatal("the live statement shows a test payment")
	}
	if _, b := g.do(t, "GET", "/gw/v1/reports/statement?from=2026-10-01&to=2026-10-31", tk, ""); !strings.Contains(b, "T9") {
		t.Fatal("the test statement misses its payment")
	}
}

package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/app"
)

// A shop's books (ADR-092): an agent proposes a bill, a key can neither pay nor decline it, a
// person pays it with the shop's PIN, the forecast shows what is due and flags it, and the agent
// log exports without personal details.
func TestAShopsBillsArePaidByAPersonAndForecast(t *testing.T) {
	sw, w := liteNet(t)
	sum := sha256.Sum256([]byte("shop-key"))
	shop := app.Merchant{ID: "shop-1", Name: "Bob Stores", VPA: "bob@beta", KeySHA256: hex.EncodeToString(sum[:])}
	psp := app.New(app.Config{ID: "psp-alpha", Cell: uint(cell), Timeout: 2 * time.Second, Gateway: app.GatewayConfig{Merchants: []app.Merchant{shop}, PublicURL: "https://pay.example"}}, sw, nil)
	srv := httptest.NewServer(psp.Handler())
	t.Cleanup(srv.Close)
	call := func(method, path string, body any) (int, []byte) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer shop-key")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		return r.StatusCode, buf.Bytes()
	}
	// The forecast counts days in India time, so this must too, or it fails on a UTC machine at night.
	tomorrow := time.Now().In(time.FixedZone("IST", 5*3600+1800)).AddDate(0, 0, 1).Format("2006-01-02")
	code, raw := call("POST", "/gw/v1/bills", map[string]string{"vendor": "Asha Traders", "payTo": "alice@alpha", "amount": "30.00", "due": tomorrow, "note": "Call 9876543210 about delivery"})
	var bill app.ShopBill
	_ = json.Unmarshal(raw, &bill)
	if code != 200 || bill.Status != "OPEN" {
		t.Fatalf("add bill: %d %s", code, raw)
	}
	if code, _ := call("POST", "/gw/v1/bills/"+bill.ID+"/pay", map[string]string{"pin": pin}); code != 403 {
		t.Fatalf("a key paid a bill: %d", code)
	}

	// The forecast shows the bill tomorrow, and flags it: nothing is expected in to cover it.
	_, fr := call("GET", "/gw/v1/forecast", nil)
	var f app.Forecast
	_ = json.Unmarshal(fr, &f)
	if len(f.Days) != 14 || f.Days[1].Out != 3000 || len(f.Flags) == 0 || f.Flags[0].Kind != "bills_exceed_income" {
		t.Fatalf("forecast: %s", fr)
	}

	// A person pays it with the shop's PIN; a wrong PIN pays nothing.
	if b, err := psp.PayBill(context.Background(), shop, bill.ID, "0000", "owner@shop"); err == nil && b.Status == "PAID" {
		t.Fatal("a wrong PIN paid the bill")
	}
	alice0, _, _ := w.balances()
	b, err := psp.PayBill(context.Background(), shop, bill.ID, pin, "owner@shop")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20 && b.Status != "PAID"; i++ {
		time.Sleep(50 * time.Millisecond)
		for _, x := range psp.Bills(shop) {
			if x.ID == bill.ID {
				b = x
			}
		}
	}
	if alice1, _, _ := w.balances(); b.Status != "PAID" || b.DecidedBy != "owner@shop" || alice1 != alice0+3000 {
		t.Fatalf("paid bill: %+v, Alice %d -> %d", b, alice0, alice1)
	}
	if _, again := call("POST", "/gw/v1/bills/"+bill.ID+"/decline", nil); !strings.Contains(string(again), "error") {
		t.Fatalf("a paid bill was declined: %s", again)
	}

	// The agent log exports without the phone number in the bill's note or any address.
	_, csvOut := call("GET", "/gw/v1/agent/audit.csv", nil)
	if !strings.HasPrefix(string(csvOut), "at,agent,tool,outcome,reason,args_sha256") || strings.Contains(string(csvOut), "9876543210") || strings.Contains(string(csvOut), "alice@alpha") {
		t.Fatalf("export: %s", csvOut)
	}
	w.expectJournalsBalance()
}

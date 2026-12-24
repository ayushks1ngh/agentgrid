package e2e

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/backoffice/admin"
	"github.com/ayushks1ngh/npci/backoffice/gatewayops"
	"github.com/ayushks1ngh/npci/psp/app"
)

// The console's Shops page, end to end: a real PSP with the merchant gateway on, the back office's own
// client reading its operator summary with the token, and the console route that serves it. Nothing a
// shop or a customer owns (key, PIN, full address) crosses.
func TestTheConsoleShowsTheShopsAPSPServes(t *testing.T) {
	m := app.Merchant{ID: "shop-1", Name: "Corner Shop", VPA: "shop@beta", KeySHA256: strings.Repeat("a", 64)}
	psp := app.New(app.Config{ID: "psp-alpha", Cell: 1, Gateway: app.GatewayConfig{Merchants: []app.Merchant{m}, OpsToken: "ops-token", PublicURL: "https://pay.example"}}, nil, nil)
	if _, err := psp.CreateOrder(m, app.OrderInput{OrderID: "A1", Amount: "499.00"}); err != nil {
		t.Fatal(err)
	}
	pspSrv := httptest.NewServer(psp.Handler())
	defer pspSrv.Close()

	console := &admin.Console{Token: "console-token", Gateway: &gatewayops.Source{PSPs: map[string]string{"psp-alpha": pspSrv.URL}, Token: "ops-token"}}
	conSrv := httptest.NewServer(console.Handler())
	defer conSrv.Close()

	req, _ := http.NewRequest("GET", conSrv.URL+"/api/gateway", nil)
	req.Header.Set("Authorization", "Bearer console-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	body := string(raw)
	if resp.StatusCode != 200 || !strings.Contains(body, `"psp":"psp-alpha"`) || !strings.Contains(body, `"name":"Corner Shop"`) || !strings.Contains(body, `"CREATED":1`) || !strings.Contains(body, `"orderRef":"A1"`) {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	for _, bad := range []string{"ops-token", "console-token", strings.Repeat("a", 64), "keySha256"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page's data contains %q", bad)
		}
	}

	// A console holding the wrong operator token sees the refusal as a reason, not a crash.
	bad := &admin.Console{Token: "console-token", Gateway: &gatewayops.Source{PSPs: map[string]string{"psp-alpha": pspSrv.URL}, Token: "wrong"}}
	badSrv := httptest.NewServer(bad.Handler())
	defer badSrv.Close()
	req2, _ := http.NewRequest("GET", badSrv.URL+"/api/gateway", nil)
	req2.Header.Set("Authorization", "Bearer console-token")
	r2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	raw2, _ := io.ReadAll(r2.Body)
	if r2.StatusCode != 200 || !strings.Contains(string(raw2), "refused the operator token") {
		t.Fatalf("%d %s", r2.StatusCode, raw2)
	}
}

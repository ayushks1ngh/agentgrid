package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type invJSON struct {
	ID, Number, Status, PayURL, Page string
	Taxable                          int64 `json:"taxablePaise"`
	CGST                             int64 `json:"cgstPaise"`
	SGST                             int64 `json:"sgstPaise"`
	IGST                             int64 `json:"igstPaise"`
	Total                            int64 `json:"totalPaise"`
	LinkID                           string
}

func inv(t *testing.T, body string) invJSON {
	t.Helper()
	var v invJSON
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return v
}

func setupBilling(t *testing.T, g *gw, custState string) (cust, prod string) {
	t.Helper()
	if c, b := g.do(t, "POST", "/gw/v1/billing", key, `{"legalName":"Dev Shop Pvt Ltd","gstin":"29ABCDE1234F1Z5","address":"1 MG Road, Bengaluru","invoicePrefix":"DS"}`); c != 200 || !strings.Contains(b, `"state":"29"`) {
		t.Fatalf("billing: %d %s", c, b)
	}
	_, b := g.do(t, "POST", "/gw/v1/customers", key, `{"name":"Asha Traders","email":"a@asha.example","state":"`+custState+`"}`)
	cust = idOf(t, b, "cus_")
	_, b = g.do(t, "POST", "/gw/v1/products", key, `{"name":"Cotton tee","price":"333.33","gstRate":5,"hsn":"6109"}`)
	return cust, idOf(t, b, "prod_")
}

func TestAnIntraStateInvoiceSplitsGSTAndAddsUpToThePaisa(t *testing.T) {
	g := newGW(t, false, paidReply)
	cust, prod := setupBilling(t, g, "29")
	c, b := g.do(t, "POST", "/gw/v1/invoices", key, `{"customerId":"`+cust+`","lines":[{"productId":"`+prod+`","qty":3},{"name":"Delivery","price":"49.99","gstRate":18,"qty":1}]}`)
	if c != 200 {
		t.Fatalf("draft: %d %s", c, b)
	}
	v := inv(t, b)
	// 3 x 333.33 = 999.99 at 5% = 50.00 (49.9995 rounds up); 49.99 at 18% = 9.00 (8.9982)
	if v.Taxable != 104998 || v.CGST+v.SGST != 5000+900 || v.IGST != 0 || v.Total != 104998+5900 || v.Status != "DRAFT" || v.Number != "" {
		t.Fatalf("totals: %+v", v)
	}
}

func TestAnInterStateInvoiceIsIGST(t *testing.T) {
	g := newGW(t, false, paidReply)
	cust, prod := setupBilling(t, g, "27")
	_, b := g.do(t, "POST", "/gw/v1/invoices", key, `{"customerId":"`+cust+`","lines":[{"productId":"`+prod+`","qty":1}]}`)
	if v := inv(t, b); v.IGST != 1667 || v.CGST != 0 || v.SGST != 0 {
		t.Fatalf("igst: %+v", v)
	}
}

func TestIssuingNumbersInvoicesInOrderAndMakesOneLink(t *testing.T) {
	g := newGW(t, false, paidReply)
	cust, prod := setupBilling(t, g, "29")
	draft := func() string {
		_, b := g.do(t, "POST", "/gw/v1/invoices", key, `{"customerId":"`+cust+`","lines":[{"productId":"`+prod+`","qty":1}]}`)
		return inv(t, b).ID
	}
	a, b2 := draft(), draft()
	_, x := g.do(t, "POST", "/gw/v1/invoices/"+b2+"/issue", key, "")
	_, y := g.do(t, "POST", "/gw/v1/invoices/"+a+"/issue", key, "")
	first, second := inv(t, x), inv(t, y)
	if first.Number != "DS/2026-27/0001" || second.Number != "DS/2026-27/0002" || first.Status != "ISSUED" || first.PayURL == "" {
		t.Fatalf("numbers: %q %q %+v", first.Number, second.Number, first)
	}
	_, again := g.do(t, "POST", "/gw/v1/invoices/"+b2+"/issue", key, "")
	if inv(t, again).Number != first.Number || inv(t, again).LinkID != first.LinkID {
		t.Fatal("issuing again gave a new number or link")
	}
	_, links := g.do(t, "GET", "/gw/v1/links", key, "")
	if strings.Count(links, "Invoice DS/2026-27/") != 2 {
		t.Fatalf("links: %s", links)
	}
}

func TestAPaidLinkMarksTheInvoicePaidAndAVoidIsFinal(t *testing.T) {
	g := newGW(t, false, paidReply)
	cust, prod := setupBilling(t, g, "29")
	_, b := g.do(t, "POST", "/gw/v1/invoices", key, `{"customerId":"`+cust+`","lines":[{"productId":"`+prod+`","qty":1}]}`)
	id := inv(t, b).ID
	_, b = g.do(t, "POST", "/gw/v1/invoices/"+id+"/issue", key, "")
	v := inv(t, b)
	// The customer opens the link, which makes an order, and pays it.
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Get(g.ts.URL + "/pay/" + v.LinkID)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	order := strings.TrimPrefix(resp.Header.Get("Location"), "https://pay.example/checkout/")
	order = strings.TrimPrefix(order, "/checkout/")
	if c, pb := g.do(t, "POST", "/gw/v1/public/orders/"+order+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); c != 200 || !strings.Contains(pb, "PAID") {
		t.Fatalf("pay: %d %s (location %q)", c, pb, resp.Header.Get("Location"))
	}
	if _, b := g.do(t, "GET", "/gw/v1/invoices/"+id, key, ""); inv(t, b).Status != "PAID" {
		t.Fatalf("after payment: %s", b)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/invoices/"+id+"/void", key, ""); c != 409 {
		t.Fatalf("a paid invoice was voided: %d", c)
	}
	_, b = g.do(t, "POST", "/gw/v1/invoices", key, `{"customerId":"`+cust+`","lines":[{"productId":"`+prod+`","qty":1}]}`)
	other := inv(t, b).ID
	g.do(t, "POST", "/gw/v1/invoices/"+other+"/issue", key, "")
	if _, b := g.do(t, "POST", "/gw/v1/invoices/"+other+"/void", key, ""); inv(t, b).Status != "VOID" {
		t.Fatalf("void: %s", b)
	}
	if _, b := g.do(t, "GET", "/gw/v1/public/invoices/"+other, "", ""); strings.Contains(b, "/pay/") {
		t.Fatal("a void invoice still offers a pay link")
	}
}

func TestTheCustomerSeesAnIssuedInvoiceAndItsPDFButNotADraft(t *testing.T) {
	g := newGW(t, false, paidReply)
	cust, prod := setupBilling(t, g, "29")
	_, b := g.do(t, "POST", "/gw/v1/invoices", key, `{"customerId":"`+cust+`","lines":[{"productId":"`+prod+`","qty":2}],"notes":"Thank you (and see you again)"}`)
	id := inv(t, b).ID
	if c, _ := g.do(t, "GET", "/gw/v1/public/invoices/"+id, "", ""); c != 404 {
		t.Fatalf("a draft was public: %d", c)
	}
	g.do(t, "POST", "/gw/v1/invoices/"+id+"/issue", key, "")
	c, pub := g.do(t, "GET", "/gw/v1/public/invoices/"+id, "", "")
	if c != 200 || !strings.Contains(pub, `"number":"DS/2026-27/0001"`) || strings.Contains(pub, "a@asha.example") || !strings.Contains(pub, `"payUrl":"https://pay.example/pay/`) {
		t.Fatalf("public: %d %s", c, pub)
	}
	resp, err := http.Get(g.ts.URL + "/gw/v1/public/invoices/" + id + "/pdf")
	if err != nil {
		t.Fatal(err)
	}
	pdf, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "application/pdf" || !bytes.HasPrefix(pdf, []byte("%PDF-1.4")) || !bytes.HasSuffix(bytes.TrimSpace(pdf), []byte("%%EOF")) ||
		!bytes.Contains(pdf, []byte("TAX INVOICE")) || !bytes.Contains(pdf, []byte("GSTIN 29ABCDE1234F1Z5")) || !bytes.Contains(pdf, []byte(`Thank you \(and see you again\)`)) {
		t.Fatalf("pdf: %s %q", resp.Header.Get("Content-Type"), pdf[:min(len(pdf), 300)])
	}
	if c, page := g.do(t, "GET", "/invoice/"+id, "", ""); c != 200 || !strings.Contains(page, "<title>") {
		t.Fatalf("page: %d", c)
	}
}

func TestARemindAlwaysGivesAShareLinkAndMailsAtMostHourly(t *testing.T) {
	g := newGW(t, false, paidReply)
	mm := &mailRec{}
	g.cfg.Gateway.Mailer = mm
	g.start(t)
	cust, prod := setupBilling(t, g, "29")
	_, b := g.do(t, "POST", "/gw/v1/invoices", key, `{"customerId":"`+cust+`","lines":[{"productId":"`+prod+`","qty":1}]}`)
	id := inv(t, b).ID
	if c, _ := g.do(t, "POST", "/gw/v1/invoices/"+id+"/remind", key, ""); c != 409 {
		t.Fatalf("a draft was reminded: %d", c)
	}
	g.do(t, "POST", "/gw/v1/invoices/"+id+"/issue", key, "")
	_, r1 := g.do(t, "POST", "/gw/v1/invoices/"+id+"/remind", key, "")
	_, r2 := g.do(t, "POST", "/gw/v1/invoices/"+id+"/remind", key, "")
	if !strings.Contains(r1, `"mailed":true`) || !strings.Contains(r1, "https://wa.me/?text=") || strings.Contains(r2, `"mailed":true`) || len(mm.sent) != 1 {
		t.Fatalf("remind: %s / %s / %d", r1, r2, len(mm.sent))
	}
	g.advance(61 * time.Minute)
	g.do(t, "POST", "/gw/v1/invoices/"+id+"/remind", key, "")
	if len(mm.sent) != 2 || !strings.Contains(mm.sent[0], "/invoice/"+id) {
		t.Fatalf("mails: %v", mm.sent)
	}
}

type mailRec struct{ sent []string }

func (m *mailRec) Send(_ context.Context, to, subject, body string) error {
	m.sent = append(m.sent, to+"|"+subject+"|"+body)
	return nil
}

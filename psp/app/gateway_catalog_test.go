package app_test

import (
	"regexp"
	"strings"
	"testing"
)

func idOf(t *testing.T, body, prefix string) string {
	t.Helper()
	m := regexp.MustCompile(`"id":"(` + prefix + `[0-9a-f]+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no %s id in %s", prefix, body)
	}
	return m[1]
}

func TestCustomersAreCheckedSavedAndFound(t *testing.T) {
	g, _ := newDurable(t, false, paidReply)
	c, b := g.do(t, "POST", "/gw/v1/customers", key, `{"name":"Asha Traders","email":"Accounts@Asha.example","phone":"+919876543210","vpa":"asha@beta","gstin":"29ABCDE1234F1Z5"}`)
	if c != 200 || !strings.Contains(b, `"state":"29"`) || !strings.Contains(b, `"email":"accounts@asha.example"`) {
		t.Fatalf("create: %d %s", c, b)
	}
	id := idOf(t, b, "cus_")
	for name, body := range map[string]string{
		"no name":   `{"name":""}`,
		"bad email": `{"name":"x","email":"not an email"}`,
		"bad phone": `{"name":"x","phone":"98765"}`,
		"bad vpa":   `{"name":"x","vpa":"nope"}`,
		"bad gstin": `{"name":"x","gstin":"29ABCDE1234F1Z"}`,
		"bad state": `{"name":"x","state":"99"}`,
	} {
		if c, _ := g.do(t, "POST", "/gw/v1/customers", key, body); c != 400 {
			t.Errorf("%s: %d", name, c)
		}
	}
	if c, b := g.do(t, "POST", "/gw/v1/customers/"+id, key, `{"name":"Asha Traders Pvt Ltd","email":"accounts@asha.example"}`); c != 200 || !strings.Contains(b, "Pvt Ltd") || !strings.Contains(b, id) {
		t.Fatalf("update: %d %s", c, b)
	}
	g.do(t, "POST", "/gw/v1/customers", key, `{"name":"Bala Stores"}`)
	if _, b := g.do(t, "GET", "/gw/v1/customers?q=asha", key, ""); !strings.Contains(b, "Asha") || strings.Contains(b, "Bala") {
		t.Fatalf("search: %s", b)
	}
	g.restart(t)
	if c, b := g.do(t, "GET", "/gw/v1/customers/"+id, key, ""); c != 200 || !strings.Contains(b, "Pvt Ltd") {
		t.Fatalf("after restart: %d %s", c, b)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/customers/cus_nope", key, ""); c != 404 {
		t.Fatalf("unknown: %d", c)
	}
}

func TestProductsCarryGSTAndCanBeArchived(t *testing.T) {
	g, _ := newDurable(t, false, paidReply)
	c, b := g.do(t, "POST", "/gw/v1/products", key, `{"name":"Cotton tee","price":"499.00","unit":"piece","gstRate":5,"hsn":"6109"}`)
	if c != 200 || !strings.Contains(b, `"pricePaise":49900`) || !strings.Contains(b, `"gstRate":5`) || !strings.Contains(b, `"active":true`) {
		t.Fatalf("create: %d %s", c, b)
	}
	id := idOf(t, b, "prod_")
	if _, b := g.do(t, "POST", "/gw/v1/products", key, `{"name":"Design work","price":"1000"}`); !strings.Contains(b, `"gstRate":18`) {
		t.Fatalf("default GST: %s", b)
	}
	for name, body := range map[string]string{
		"bad rate":  `{"name":"x","price":"1","gstRate":7}`,
		"bad hsn":   `{"name":"x","price":"1","hsn":"12"}`,
		"bad price": `{"name":"x","price":"-1"}`,
		"no name":   `{"price":"1"}`,
	} {
		if c, _ := g.do(t, "POST", "/gw/v1/products", key, body); c != 400 {
			t.Errorf("%s: %d", name, c)
		}
	}
	g.do(t, "POST", "/gw/v1/products/"+id, key, `{"name":"Cotton tee","price":"499.00","gstRate":5,"active":false}`)
	if _, b := g.do(t, "GET", "/gw/v1/products", key, ""); strings.Contains(b, id) {
		t.Fatal("an archived product is listed")
	}
	g.restart(t)
	if _, b := g.do(t, "GET", "/gw/v1/products?all=true", key, ""); !strings.Contains(b, id) || !strings.Contains(b, `"active":false`) {
		t.Fatalf("all after restart: %s", b)
	}
}

func TestSupportKeepsCustomersButNotTheCatalogue(t *testing.T) {
	g := newGW(t, false, paidReply)
	owner := &browser{g: g}
	owner.register(t, "owner@shop.example", key)
	sup := member(t, g, owner, "sup@shop.example", "support")
	if c, _, _ := sup.do(t, "POST", "/gw/v1/customers", sup.csrf, `{"name":"Walk-in"}`); c != 200 {
		t.Fatalf("support adding a customer: %d", c)
	}
	if c, _, _ := sup.do(t, "POST", "/gw/v1/products", sup.csrf, `{"name":"x","price":"1"}`); c != 403 {
		t.Fatalf("support changed the catalogue: %d", c)
	}
}

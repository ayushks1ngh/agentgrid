package app_test

import (
	"strings"
	"testing"
	"time"
)

func TestShopsPostOffersAndPayersSeeTheActiveOnes(t *testing.T) {
	g, _ := newDurable(t, false, paidReply)
	c, b := g.do(t, "POST", "/gw/v1/offers", key, `{"title":"10% off tees","details":"On orders over ₹500","code":"tee10","until":"2026-11-30"}`)
	if c != 200 || !strings.Contains(b, `"code":"TEE10"`) {
		t.Fatalf("post: %d %s", c, b)
	}
	id := idOf(t, b, "off_")
	g.do(t, "POST", "/gw/v1/offers", key, `{"title":"Free delivery","until":"2026-10-28"}`)
	for name, body := range map[string]string{
		"no title":    `{"until":"2026-11-30"}`,
		"in the past": `{"title":"x","until":"2026-10-01"}`,
		"too far":     `{"title":"x","until":"2027-12-31"}`,
		"bad code":    `{"title":"x","code":"<b>","until":"2026-11-30"}`,
		"two lines":   `{"title":"a\nb","until":"2026-11-30"}`,
	} {
		if c, _ := g.do(t, "POST", "/gw/v1/offers", key, body); c != 400 {
			t.Errorf("%s: %d", name, c)
		}
	}
	_, pub := g.do(t, "GET", "/api/offers", "", "")
	if !strings.Contains(pub, "10% off tees") || !strings.Contains(pub, "Free delivery") || strings.Contains(pub, "m1") {
		t.Fatalf("payer list: %s", pub)
	}
	g.advance(2 * 24 * time.Hour) // Free delivery ended on the 28th
	if _, pub := g.do(t, "GET", "/api/offers", "", ""); strings.Contains(pub, "Free delivery") {
		t.Fatal("an ended offer is still shown")
	}
	g.do(t, "POST", "/gw/v1/offers/"+id+"/withdraw", key, "")
	g.restart(t)
	if _, pub := g.do(t, "GET", "/api/offers", "", ""); strings.Contains(pub, "10% off tees") {
		t.Fatal("a withdrawn offer came back after a restart")
	}
	if _, own := g.do(t, "GET", "/gw/v1/offers", key, ""); !strings.Contains(own, `"withdrawn":true`) {
		t.Fatalf("the shop's own list: %s", own)
	}
}

func TestAShopHasAtMostTenActiveOffers(t *testing.T) {
	g := newGW(t, false, paidReply)
	for i := 0; i < 10; i++ {
		if c, _ := g.do(t, "POST", "/gw/v1/offers", key, `{"title":"Offer","until":"2026-11-30"}`); c != 200 {
			t.Fatalf("offer %d: %d", i, c)
		}
	}
	if c, _ := g.do(t, "POST", "/gw/v1/offers", key, `{"title":"One more","until":"2026-11-30"}`); c != 400 {
		t.Fatalf("an eleventh offer: %d", c)
	}
}

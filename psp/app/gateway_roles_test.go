package app_test

import (
	"github.com/ayushks1ngh/npci/psp/app"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// member makes a teammate with role through the real invite routes and returns them signed in.
func member(t *testing.T, g *gw, owner *browser, email, role string) *browser {
	t.Helper()
	c, _, body := owner.do(t, "POST", "/auth/team/invite", owner.csrf, `{"email":"`+email+`","role":"`+role+`"}`)
	if c != 200 {
		t.Fatalf("invite: %d %s", c, body)
	}
	b := &browser{g: g}
	c, _, acc := b.do(t, "POST", "/auth/invite/accept", "", `{"token":"`+field(t, body, "token")+`","password":"a long enough password"}`)
	if c != 200 {
		t.Fatalf("accept: %d %s", c, acc)
	}
	c, _, en := b.do(t, "POST", "/auth/enrol", "", `{"token":"`+field(t, acc, "token")+`","code":"`+codeFor(t, field(t, acc, "secret"))+`"}`)
	if c != 200 {
		t.Fatalf("enrol: %d %s", c, en)
	}
	b.csrf = field(t, en, "csrf")
	return b
}

func TestEachRoleCanDoOnlyItsPartOfTheShop(t *testing.T) {
	g := newGW(t, false, paidReply)
	owner := &browser{g: g}
	owner.register(t, "owner@shop.example", key)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"R1","amount":"10.00"}`)
	id := orderID(b)
	sup := member(t, g, owner, "sup@shop.example", "support")
	fin := member(t, g, owner, "fin@shop.example", "finance")
	dev := member(t, g, owner, "dev@shop.example", "developer")

	for name, c := range map[string]struct {
		who        *browser
		method     string
		path, body string
		want       int
	}{
		"support reads orders":        {sup, "GET", "/gw/v1/orders", "", 200},
		"support cannot refund":       {sup, "POST", "/gw/v1/orders/" + id + "/refunds", `{"refundId":"x","pin":"1234"}`, 403},
		"support cannot rotate keys":  {sup, "POST", "/gw/v1/keys/rotate", `{"graceHours":1}`, 403},
		"support cannot create order": {sup, "POST", "/gw/v1/orders", `{"orderId":"S1","amount":"1.00"}`, 403},
		"developer cannot refund":     {dev, "POST", "/gw/v1/orders/" + id + "/refunds", `{"refundId":"x","pin":"1234"}`, 403},
		"developer cannot cancel":     {dev, "POST", "/gw/v1/orders/" + id + "/cancel", "", 403},
		"finance cannot rotate keys":  {fin, "POST", "/gw/v1/keys/rotate", `{"graceHours":1}`, 403},
		"finance makes a link":        {fin, "POST", "/gw/v1/links", `{"linkId":"L1","amount":"5.00"}`, 200},
		"support cancels an order":    {sup, "POST", "/gw/v1/orders/" + id + "/cancel", "", 200},
	} {
		code, _, body := c.who.do(t, c.method, c.path, c.who.csrf, c.body)
		if code != c.want {
			t.Errorf("%s: %d, want %d (%s)", name, code, c.want, body)
		}
		if c.want == 403 && !strings.Contains(body, "does not allow") {
			t.Errorf("%s: unclear refusal %s", name, body)
		}
	}
	// The API key is the shop, not a person: it is not limited by roles.
	if c, _ := g.do(t, "GET", "/gw/v1/keys", key, ""); c != 200 {
		t.Fatalf("the key was limited: %d", c)
	}
	// Support cannot manage the team either.
	if c, _, _ := sup.do(t, "POST", "/auth/team/invite", sup.csrf, `{"email":"x@shop.example","role":"support"}`); c != 400 && c != 403 {
		t.Fatalf("support invited someone: %d", c)
	}
}

// Every change route of the shop API is placed in the role table; a new route that is not
// would refuse every person, and this test says which one to place.
func TestEveryShopChangeRouteHasRoles(t *testing.T) {
	re := regexp.MustCompile(`mux\.HandleFunc\("(POST /gw/v1/[^"]+)"`)
	var routes []string
	files, _ := filepath.Glob("gateway*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			if !strings.Contains(m[1], "/public/") {
				routes = append(routes, m[1])
			}
		}
	}
	if len(routes) < 8 {
		t.Fatalf("found only %d routes: %v", len(routes), routes)
	}
	for _, r := range routes {
		if !app.RoleCanDo("owner", r) {
			t.Errorf("%s is not in the role table (gateway_roles.go)", r)
		}
	}
}

// shopRoutes lists every POST and GET /gw/v1 route outside the public ones.
func shopRoutes(t *testing.T) []string {
	t.Helper()
	re := regexp.MustCompile(`mux\.HandleFunc\("((GET|POST) /gw/v1/[^"]+)"`)
	files, _ := filepath.Glob("gateway*.go")
	var out []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, _ := os.ReadFile(f)
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			if !strings.Contains(m[1], "/public/") && m[1] != "GET /gw/v1/events" {
				out = append(out, m[1])
			}
		}
	}
	return out
}

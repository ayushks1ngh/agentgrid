package app_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

func TestTheStatusSaysSoWhenTheSwitchIsNotAnswering(t *testing.T) {
	for _, c := range []struct {
		code connect.Code
		want string
	}{{connect.CodeUnavailable, "outage"}, {connect.CodeDeadlineExceeded, "outage"}, {connect.CodeInternal, "outage"},
		{connect.CodeNotFound, "operational"}, {connect.CodeResourceExhausted, "operational"}} {
		g := newGW(t, false, paidReply)
		g.sw.mu.Lock()
		g.sw.status = func(string) (*openupiv1.GetTxnStatusResponse, error) { return nil, connect.NewError(c.code, nil) }
		g.sw.mu.Unlock()
		s := pubStatus(t, g)
		if p := part(s, "payments"); p.State != c.want || s.State != c.want || (c.want == "outage") != strings.Contains(p.Message, "not lost") {
			t.Errorf("the switch answers %s: %+v", c.code, s)
		}
		if part(s, "test").State != "operational" {
			t.Errorf("test mode does not need the switch: %+v", s)
		}
	}
}

func TestABrowserGetsAPageWhereThereIsNothingAndAProgramShortText(t *testing.T) {
	g := newGW(t, false, paidReply)
	get := func(accept string) (*http.Response, string) {
		req, _ := http.NewRequest("GET", g.ts.URL+"/nope<script>", nil)
		req.Header.Set("Accept", accept)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	resp, b := get("text/html,application/xhtml+xml")
	if resp.StatusCode != 404 || !strings.Contains(b, "There is no page here") || !strings.Contains(b, "/tokens.css") || strings.Contains(b, "nope") || resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("a browser: %d %s", resp.StatusCode, b)
	}
	if resp, b := get("application/json"); resp.StatusCode != 404 || strings.Contains(b, "<html") {
		t.Fatalf("a program: %d %s", resp.StatusCode, b)
	}
}

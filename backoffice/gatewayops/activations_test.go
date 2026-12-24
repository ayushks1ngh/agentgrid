package gatewayops

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ADR-101: the back office lists each PSP's requests to go live and passes a decision on with the
// operator token and the deciding person's name; a refusal's reason comes back as the PSP said it.
func TestActivationsAreListedAndDecisionsPassedOn(t *testing.T) {
	var got map[string]string
	psp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/gw/ops/activations":
			_, _ = w.Write([]byte(`{"activations":[{"shopId":"chai-1","state":"submitted"}]}`))
		case r.Method == "POST" && r.URL.Path == "/gw/ops/activations/chai-1/decide":
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &got)
			if got["decision"] == "reject" && got["note"] == "" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"give the shop a reason"}`))
				return
			}
			_, _ = w.Write([]byte(`{"shopId":"chai-1","state":"approved"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer psp.Close()
	s := &Source{PSPs: map[string]string{"psp-alpha": psp.URL, "psp-down": "http://127.0.0.1:1"}, Token: "tok"}
	list := s.Activations(context.Background())
	if len(list) != 2 || list[0].PSP != "psp-alpha" || len(list[0].Activations) != 1 || list[1].Error == "" {
		t.Fatalf("list: %+v", list)
	}
	code, body, err := s.DecideActivation(context.Background(), "psp-alpha", "chai-1", "approve", "", "asha (ops)")
	if err != nil || code != 200 || !strings.Contains(string(body), "approved") || got["by"] != "asha (ops)" {
		t.Fatalf("approve: %d %s %v %v", code, body, err, got)
	}
	if code, body, _ := s.DecideActivation(context.Background(), "psp-alpha", "chai-1", "reject", "", "asha"); code != 400 || !strings.Contains(string(body), "reason") {
		t.Fatalf("a refusal without a reason: %d %s", code, body)
	}
	if code, _, err := s.DecideActivation(context.Background(), "nope", "chai-1", "approve", "", "asha"); code != 404 || err == nil {
		t.Fatal("an unknown PSP was asked")
	}
}

package agentgrid

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"
)

var V struct {
	Rupees struct {
		OK  [][2]any `json:"ok"`
		Bad []string `json:"bad"`
	} `json:"rupees"`
	Requests []struct {
		Call, Method, Path string
		Args               map[string]any
		Body               map[string]any
	} `json:"requests"`
	Webhooks struct {
		Secret string
		Cases  []struct {
			Name, Body, Timestamp, Signature, Error string
			Now                                     int64
			OK                                      bool
		}
	} `json:"webhooks"`
}

func TestMain(m *testing.M) {
	raw, err := os.ReadFile("../conformance/vectors.json")
	if err != nil {
		panic(err)
	}
	if err := json.Unmarshal(raw, &V); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func TestConformanceAmounts(t *testing.T) {
	for _, c := range V.Rupees.OK {
		var in string
		switch x := c[0].(type) {
		case string:
			in = x
		case float64:
			in = json.Number(jsonNum(x)).String()
		}
		if got, err := Rupees(in); err != nil || got != c[1] {
			t.Errorf("%v: %q %v", c[0], got, err)
		}
	}
	for _, bad := range V.Rupees.Bad {
		var e *Error
		if _, err := Rupees(bad); !errors.As(err, &e) || e.Code != "BAD_AMOUNT" {
			t.Errorf("%q accepted", bad)
		}
	}
}

func jsonNum(f float64) string { b, _ := json.Marshal(f); return string(b) }

func TestConformanceRequests(t *testing.T) {
	type seen struct {
		method, path, auth string
		body               map[string]any
	}
	var last seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		last = seen{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), nil}
		if len(b) > 0 {
			json.Unmarshal(b, &last.body)
		}
		w.Write([]byte(`{"orders":[]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "k")
	ctx := context.Background()
	s := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	n := func(m map[string]any, k string) int { v, _ := m[k].(float64); return int(v) }
	for _, r := range V.Requests {
		a := r.Args
		var err error
		switch r.Call {
		case "createOrder":
			_, err = c.CreateOrder(ctx, OrderInput{OrderID: s(a, "orderId"), Amount: s(a, "amount"), Note: s(a, "note")})
		case "getOrder":
			_, err = c.GetOrder(ctx, s(a, "id"))
		case "listOrders":
			_, err = c.ListOrders(ctx, s(a, "status"), n(a, "limit"))
		case "cancelOrder":
			_, err = c.CancelOrder(ctx, s(a, "id"))
		case "refund":
			_, err = c.Refund(ctx, s(a, "id"), s(a, "refundId"), s(a, "amount"), s(a, "reason"), s(a, "pin"))
		case "createLink":
			_, err = c.CreateLink(ctx, s(a, "linkId"), s(a, "amount"), s(a, "note"), 0)
		case "cancelLink":
			err = c.CancelLink(ctx, s(a, "id"))
		case "resendWebhook":
			err = c.ResendWebhook(ctx, s(a, "orderId"), s(a, "deliveryId"))
		case "rotateKey":
			_, err = c.RotateKey(ctx, n(a, "graceHours"))
		default:
			t.Fatalf("unknown call %s", r.Call)
		}
		if err != nil {
			t.Fatalf("%s: %v", r.Call, err)
		}
		if last.method != r.Method || last.path != r.Path || last.auth != "Bearer k" {
			t.Errorf("%s: %s %s", r.Call, last.method, last.path)
		}
		if r.Body != nil && !reflect.DeepEqual(last.body, r.Body) {
			t.Errorf("%s body: %v, want %v", r.Call, last.body, r.Body)
		}
	}
}

func TestConformanceWebhooks(t *testing.T) {
	c := New("http://x", "k")
	c.WebhookSecret = V.Webhooks.Secret
	for _, w := range V.Webhooks.Cases {
		h := http.Header{}
		h.Set("X-Gateway-Timestamp", w.Timestamp)
		if w.Signature != "" {
			h.Set("X-Gateway-Signature-V2", w.Signature)
		}
		ev, err := c.VerifyWebhook([]byte(w.Body), h, 0, time.Unix(w.Now, 0))
		if w.OK {
			if err != nil || ev["deliveryId"] != "d1" {
				t.Errorf("%s: %v", w.Name, err)
			}
			continue
		}
		var e *Error
		if !errors.As(err, &e) || e.Code != w.Error {
			t.Errorf("%s: %v, want %s", w.Name, err, w.Error)
		}
	}
}

package httpbank_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/bank/conformance"
	"github.com/ayushks1ngh/npci/bank/foreignbank"
	"github.com/ayushks1ngh/npci/bank/httpbank"
	"github.com/ayushks1ngh/npci/bank/ledger"
)

func fixtures() conformance.Fixtures {
	return conformance.Fixtures{Participant: "switch-1", RichAccount: "acct-rich", PoorAccount: "acct-poor", PINAccount: "acct-pin",
		PayeeAccount: "acct-payee", PayeeName: "Payee", UnknownAccount: "acct-nobody", Amount: 1000, PIN: []byte("1234"), WrongPIN: []byte("0000"),
		Timeout: 5 * time.Second}
}

func sampleBank() *bank.Service {
	l := ledger.New("F")
	l.Open("acct-rich", "Rich", 1_000_000)
	l.Open("acct-poor", "Poor", 10)
	l.Open("acct-pin", "Pin", 1_000_000)
	l.Open("acct-payee", "Payee", 0)
	return bank.New("bank-f", l, bank.StaticPIN("1234"), bank.Profile{})
}

func secrets(ref string) (string, bool) {
	if ref == "FOREIGN_BANK_API_KEY" {
		return foreignbank.APIKey, true
	}
	return "", false
}

func gateway(t *testing.T, spec string, srv *httptest.Server) *httpbank.Gateway {
	t.Helper()
	s, err := httpbank.Parse([]byte(spec))
	if err != nil {
		t.Fatal(err)
	}
	g, err := httpbank.New(httpbank.Config{Spec: s, BaseURL: srv.URL, Secret: secrets})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func failedIDs(rep conformance.Report) string {
	var ids []string
	for _, r := range rep.Results {
		if r.Status != conformance.Pass {
			ids = append(ids, r.ID)
		}
	}
	return strings.Join(ids, ",")
}

func startForeign(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(foreignbank.Handler(sampleBank()))
	t.Cleanup(srv.Close)
	return srv
}

// The correct spec, run by the engine against a bank with a different API,
// satisfies every guarantee the network needs.
func TestTheCorrectSpecPassesTheConformanceSuiteThroughRealHTTP(t *testing.T) {
	srv := startForeign(t)
	g := gateway(t, foreignbank.Spec("bank-f"), srv)
	rep := conformance.Run(context.Background(), g, fixtures())
	for _, r := range rep.Results {
		if r.Status != conformance.Pass {
			t.Errorf("%s %s: %s", r.ID, r.Title, r.Detail)
		}
	}
	if !rep.Passed {
		t.Fatal(rep.Summary())
	}
}

// Mistakes a person or an agent might make reading a bank's documentation. The
// suite names which guarantee each one breaks.
func TestSpecMistakesAreCaughtByTheSuite(t *testing.T) {
	good := foreignbank.Spec("bank-f")
	for name, c := range map[string]struct {
		edit func(string) string
		want string
	}{
		"forgot the idempotency header on debit": {func(s string) string {
			return strings.Replace(s, `"debit": {"method": "POST", "path": "/v2/holds", "headers": {"Idempotency-Key": "{txn_id}:{msg_id}"},`, `"debit": {"method": "POST", "path": "/v2/holds",`, 1)
		}, "C03,C04,C05,C06,C07,C08,C11,C12"},
		"fence flag not sent": {func(s string) string {
			return strings.Replace(s, `"query": {"fence": "{fence}"}`, `"query": {"fence": "false"}`, 1)
		}, "C11"},
		"insufficient funds mapped to the wrong code": {func(s string) string {
			return strings.Replace(s, `{"status": 402, "code": "INSUFFICIENT_FUNDS"}`, `{"status": 402, "code": "LIMIT_EXCEEDED"}`, 1)
		}, "C05"},
		"wrong pointer for the payee name": {func(s string) string {
			return strings.Replace(s, `"/holder/name"`, `"/holder/fullname"`, 1)
		}, "C01"},
		"unknown account not mapped (a lost reply, not a refusal)": {func(s string) string {
			return strings.Replace(s, `"errors": [{"status": 404, "code": "INVALID_VPA"}]},
    "debit"`, `"errors": []},
    "debit"`, 1)
		}, "C02"},
	} {
		edited := c.edit(good)
		if edited == good {
			t.Fatalf("%s: the edit did not apply", name)
		}
		g := gateway(t, edited, startForeign(t)) // a fresh bank for each, so one run cannot disturb another
		rep := conformance.Run(context.Background(), g, fixtures())
		if rep.Passed || failedIDs(rep) != c.want {
			t.Errorf("%s: failed %q, want %q", name, failedIDs(rep), c.want)
		}
	}
}

func TestTheSpecIsCheckedBeforeAnythingRuns(t *testing.T) {
	good := foreignbank.Spec("bank-f")
	for name, edit := range map[string]func(string) string{
		"unknown field": func(s string) string {
			return strings.Replace(s, `"timeoutMs": 3000,`, `"timeoutMs": 3000, "baseUrl": "https://evil.example",`, 1)
		},
		"credential in the spec": func(s string) string {
			return strings.Replace(s, `"credentialRef": "FOREIGN_BANK_API_KEY"`, `"credentialRef": "sk_live_abcdef"`, 1)
		},
		"absolute url in a path": func(s string) string {
			return strings.Replace(s, `"path": "/v2/accounts/{account_ref}"`, `"path": "https://evil.example/x"`, 1)
		},
		"dot dot in a path": func(s string) string {
			return strings.Replace(s, `"/v2/accounts/{account_ref}"`, `"/v2/../admin/{account_ref}"`, 1)
		},
		"double slash host trick": func(s string) string {
			return strings.Replace(s, `"/v2/accounts/{account_ref}"`, `"//evil.example/{account_ref}"`, 1)
		},
		"query in a path": func(s string) string {
			return strings.Replace(s, `"/v2/accounts/{account_ref}"`, `"/v2/accounts/{account_ref}?admin=1"`, 1)
		},
		"unknown placeholder": func(s string) string {
			return strings.Replace(s, `"{account_ref}", "amount_minor"`, `"{account_ref}", "amount_minor": "{balance}", "x"`, 1)
		},
		"placeholder not available": func(s string) string {
			return strings.Replace(s, `/v2/holds/{hold_ref}/capture`, `/v2/holds/{pin_b64}/capture`, 1)
		},
		"authorization header": func(s string) string {
			return strings.Replace(s, `"path": "/v2/credits", "headers": {`, `"path": "/v2/credits", "headers": {"Authorization": "Bearer x", `, 1)
		},
		"host header": func(s string) string {
			return strings.Replace(s, `"path": "/v2/credits", "headers": {`, `"path": "/v2/credits", "headers": {"Host": "evil.example", `, 1)
		},
		"error maps to OK": func(s string) string {
			return strings.Replace(s, `{"status": 402, "code": "INSUFFICIENT_FUNDS"}`, `{"status": 402, "code": "OK"}`, 1)
		},
		"error maps to deemed": func(s string) string {
			return strings.Replace(s, `{"status": 402, "code": "INSUFFICIENT_FUNDS"}`, `{"status": 402, "code": "DEEMED"}`, 1)
		},
		"success is not 2xx": func(s string) string {
			return strings.Replace(s, `"ok": [201],
      "reads": {"hold_ref"`, `"ok": [500],
      "reads": {"hold_ref"`, 1)
		},
		"missing operation": func(s string) string { return strings.Replace(s, `"reversal": {`, `"reversalx": {`, 1) },
		"missing read":      func(s string) string { return strings.Replace(s, `"reads": {"credit_ref": "/id"},`, ``, 1) },
		"not a pointer":     func(s string) string { return strings.Replace(s, `"/holder/name"`, `"holder.name"`, 1) },
		"body on a GET": func(s string) string {
			return strings.Replace(s, `"/v2/accounts/{account_ref}", "ok"`, `"/v2/accounts/{account_ref}", "body": {"a": 1}, "ok"`, 1)
		},
		"bad auth":     func(s string) string { return strings.Replace(s, `"type": "header"`, `"type": "basic"`, 1) },
		"huge timeout": func(s string) string { return strings.Replace(s, `"timeoutMs": 3000`, `"timeoutMs": 600000`, 1) },
		"half an error mapping": func(s string) string {
			return strings.Replace(s, `{"status": 403, "code": "WRONG_PIN"}`, `{"status": 403, "pointer": "/error", "code": "WRONG_PIN"}`, 1)
		},
	} {
		doc := edit(good)
		if doc == good {
			t.Errorf("%s: the edit did not apply", name)
			continue
		}
		s, perr := httpbank.Parse([]byte(doc))
		if perr == nil {
			perr = s.Validate()
		}
		if perr == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A good spec validates, and several problems are all reported at once.
	s, err := httpbank.Parse([]byte(good))
	if err != nil || s.Validate() != nil {
		t.Fatalf("%v %v", err, s.Validate())
	}
	s.Version, s.BankID = 2, "Bad Bank"
	delete(s.Ops, "credit")
	err = s.Validate()
	if err == nil || strings.Count(err.Error(), ";") < 2 {
		t.Fatalf("%v", err)
	}
	if _, err := httpbank.Parse([]byte(strings.Repeat(" ", httpbank.MaxSpecBytes+1))); err == nil {
		t.Fatal("an oversized spec was read")
	}
	if _, err := httpbank.Parse([]byte(good + good)); err == nil {
		t.Fatal("two documents were read as one")
	}
}

func TestTheGatewayStaysOnItsHostAndKeepsSecretsOut(t *testing.T) {
	// A server that redirects to another host, and one that counts what it receives.
	var other int
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { other++ }))
	defer evil.Close()
	var sawKey string
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawKey = r.Header.Get("X-Api-Key")
		http.Redirect(w, r, evil.URL+"/steal", http.StatusFound)
	}))
	defer redirecting.Close()
	g := gateway(t, foreignbank.Spec("bank-f"), redirecting)
	_, err := g.ValAdd(context.Background(), valAdd("acct-rich"))
	if err == nil || other != 0 || sawKey != foreignbank.APIKey {
		t.Fatalf("redirect: err=%v other=%d key=%q", err, other, sawKey)
	}
	if strings.Contains(err.Error(), foreignbank.APIKey) {
		t.Fatalf("the secret is in the error: %v", err)
	}

	// The base URL is the deployer's, and is checked.
	s, _ := httpbank.Parse([]byte(foreignbank.Spec("bank-f")))
	for _, bad := range []string{"", "ftp://x", "http://user:pw@x", "http://x?a=1", "http://x#f", "/relative"} {
		if _, err := httpbank.New(httpbank.Config{Spec: s, BaseURL: bad, Secret: secrets}); err == nil {
			t.Errorf("base URL %q accepted", bad)
		}
	}
	if _, err := httpbank.New(httpbank.Config{Spec: s, BaseURL: "http://127.0.0.1:1", Secret: secrets, AllowHost: func(h string) bool { return h == "sandbox.bank.example" }}); err == nil {
		t.Error("a host outside the allow-list was accepted")
	}
	if _, err := httpbank.New(httpbank.Config{Spec: s, BaseURL: "http://127.0.0.1:1"}); err == nil {
		t.Error("a missing secret was accepted")
	}

	// Values that could break out of a path or a header never leave the gateway as such.
	var gotPath, gotKey string
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotKey = r.URL.EscapedPath(), r.Header.Get("Idempotency-Key")
		w.WriteHeader(404)
	}))
	defer probe.Close()
	g2 := gateway(t, foreignbank.Spec("bank-f"), probe)
	g2.ValAdd(context.Background(), valAdd("../../admin/x?y=1#z"))
	if strings.Contains(gotPath, "..") && !strings.Contains(gotPath, "%2F") || !strings.HasPrefix(gotPath, "/v2/accounts/") || strings.Count(gotPath, "/") != 3 {
		t.Fatalf("the account reference changed the path: %q", gotPath)
	}
	if _, err := g2.Debit(context.Background(), debitWith("t\r\nX-Evil: 1", "m1")); err == nil {
		t.Fatal("a control character in an id was sent")
	}
	_ = gotKey
}

func TestAnUnmappedReplyIsALostReplyNeverADecline(t *testing.T) {
	status := 500
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status); w.Write([]byte(`{"error":"?"}`)) }))
	defer srv.Close()
	g := gateway(t, foreignbank.Spec("bank-f"), srv)
	for _, st := range []int{500, 502, 503, 418, 429} {
		status = st
		if resp, err := g.Debit(context.Background(), debitWith("t1", "m1")); err == nil {
			t.Errorf("status %d produced a decline instead of an error: %v", st, resp)
		}
	}
	// A 200 where the spec expects 201 is also not a success.
	status = 200
	if _, err := g.Debit(context.Background(), debitWith("t1", "m1")); err == nil {
		t.Error("an unexpected success status was accepted")
	}
	// A success whose body lacks the field the spec points at is an error, not an empty reference.
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(201); w.Write([]byte(`{"ident":"h1"}`)) }))
	defer ok.Close()
	g2 := gateway(t, foreignbank.Spec("bank-f"), ok)
	if _, err := g2.Debit(context.Background(), debitWith("t1", "m1")); err == nil {
		t.Error("a hold without a reference was accepted")
	}
	// A mandate debit is not mapped and says so without calling the bank.
	called := false
	never := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer never.Close()
	g3 := gateway(t, foreignbank.Spec("bank-f"), never)
	d := debitWith("t1", "m1")
	d.MandateId = "mand-1"
	if resp, err := g3.Debit(context.Background(), d); err != nil || resp.Code.String() != "RESPONSE_CODE_MANDATE_INVALID" || called {
		t.Fatalf("%v %v called=%v", resp, err, called)
	}
	// Oversized replies are refused.
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte(`{"holder":{"name":"` + strings.Repeat("x", 2<<20) + `"}}`))
	}))
	defer big.Close()
	if _, err := gateway(t, foreignbank.Spec("bank-f"), big).ValAdd(context.Background(), valAdd("a")); err == nil {
		t.Error("a 2 MB reply was accepted")
	}
	// Even for an operation whose reply body is not read at all.
	bigOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte(strings.Repeat("x", 2<<20)))
	}))
	defer bigOK.Close()
	cap := &openupiv1.CaptureRequest{Header: &openupiv1.Header{TxnId: "t", MsgId: "m"}, HoldRef: "h"}
	if _, err := gateway(t, foreignbank.Spec("bank-f"), bigOK).Capture(context.Background(), cap); err == nil {
		t.Error("a 2 MB reply to a capture was accepted")
	}
	_ = json.Marshal
}

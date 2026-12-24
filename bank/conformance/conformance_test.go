package conformance_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"google.golang.org/protobuf/proto"

	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/bank/conformance"
	"github.com/ayushks1ngh/npci/bank/ledger"
)

func fixtures() conformance.Fixtures {
	return conformance.Fixtures{Participant: "switch-1", RichAccount: "acct-rich", PoorAccount: "acct-poor", PINAccount: "acct-pin",
		PayeeAccount: "acct-payee", PayeeName: "Payee", UnknownAccount: "acct-nobody", Amount: 1000, PIN: []byte("1234"), WrongPIN: []byte("0000")}
}

func sample() *bank.Service {
	l := ledger.New("T")
	l.Open("acct-rich", "Rich", 1_000_000)
	l.Open("acct-poor", "Poor", 10)
	l.Open("acct-pin", "Pin", 1_000_000)
	l.Open("acct-payee", "Payee", 0)
	return bank.New("bank-t", l, bank.StaticPIN("1234"), bank.Profile{})
}

// The sample bank is the reference implementation, so it must pass its own suite.
func TestTheSampleBankPassesTheSuite(t *testing.T) {
	rep := conformance.Run(context.Background(), sample(), fixtures())
	for _, r := range rep.Results {
		if r.Status != conformance.Pass {
			t.Errorf("%s %s: %s", r.ID, r.Title, r.Detail)
		}
	}
	if !rep.Passed || rep.Summary() != "all 12 checks passed" {
		t.Fatalf("%s", rep.Summary())
	}
	if len(conformance.Checks()) != 12 {
		t.Fatal("check list")
	}
}

func failed(rep conformance.Report) string {
	var ids []string
	for _, r := range rep.Results {
		if r.Status != conformance.Pass {
			ids = append(ids, r.ID)
		}
	}
	return strings.Join(ids, ",")
}

// Each broken bank breaks one guarantee and must fail the check for exactly that.
type noFence struct{ *bank.Service }

func (b noFence) CheckTxn(ctx context.Context, r *openupiv1.CheckTxnRequest) (*openupiv1.CheckTxnResponse, error) {
	r.Fence = false // never fences
	return b.Service.CheckTxn(ctx, r)
}

type acceptsAnyone struct{ *bank.Service }

func (b acceptsAnyone) ValAdd(ctx context.Context, r *openupiv1.ValAddRequest) (*openupiv1.ValAddResponse, error) {
	return &openupiv1.ValAddResponse{Header: r.Header, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, PayeeName: "Payee"}, nil
}

type panicsOnCapture struct{ *bank.Service }

func (b panicsOnCapture) Capture(context.Context, *openupiv1.CaptureRequest) (*openupiv1.CaptureResponse, error) {
	panic("nil pointer")
}

// appliesRepeats treats every debit as new: the same transaction and message
// twice holds twice.
type appliesRepeats struct {
	*bank.Service
	n int
}

func (b *appliesRepeats) Debit(ctx context.Context, r *openupiv1.DebitRequest) (*openupiv1.DebitResponse, error) {
	b.n++
	r2 := proto.Clone(r).(*openupiv1.DebitRequest)
	// A second call lands in the same transaction but is processed as a new message.
	r2.Header.MsgId = fmt.Sprintf("%s#%d", r.Header.MsgId, b.n)
	resp, err := b.Service.Debit(ctx, r2)
	if resp != nil {
		resp.HoldRef += fmt.Sprintf("-%d", b.n) // a different reference each time
	}
	return resp, err
}

// doubleCounts is a bank whose books show every hold twice, as if a repeated
// request had been applied again.
type doubleCounts struct{ *bank.Service }

func (b doubleCounts) Report(ctx context.Context, r *openupiv1.ReportRequest) (*openupiv1.ReportResponse, error) {
	resp, err := b.Service.Report(ctx, r)
	if resp != nil {
		for _, e := range resp.Entries {
			e.HoldMinor *= 2
			e.CreditMinor *= 2
		}
	}
	return resp, err
}

type forgetful struct{ *bank.Service }

func (b forgetful) CheckTxn(_ context.Context, r *openupiv1.CheckTxnRequest) (*openupiv1.CheckTxnResponse, error) {
	return &openupiv1.CheckTxnResponse{Header: r.Header, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}, nil
}

type slow struct{ *bank.Service }

func (b slow) Debit(ctx context.Context, r *openupiv1.DebitRequest) (*openupiv1.DebitResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestEachBrokenBankFailsTheCheckForWhatItBreaks(t *testing.T) {
	f := fixtures()
	f.Timeout = 200 * time.Millisecond
	for name, c := range map[string]struct {
		bank conformance.Bank
		want string
	}{
		"never fences":             {noFence{sample()}, "C11"},
		"accepts anyone":           {acceptsAnyone{sample()}, "C02"},
		"panics on capture":        {panicsOnCapture{sample()}, "C07,C08"},
		"applies repeats":          {&appliesRepeats{Service: sample()}, "C03,C04,C07,C08"},
		"books show amounts twice": {doubleCounts{sample()}, "C04,C07,C09,C12"},
		"forgets everything":       {forgetful{sample()}, "C03,C07,C08,C09,C11"},
		"never answers debit":      {slow{sample()}, "C03,C04,C05,C06,C07,C08,C11,C12"},
	} {
		rep := conformance.Run(context.Background(), c.bank, f)
		if rep.Passed || failed(rep) != c.want {
			t.Errorf("%s: failed %q, want %q", name, failed(rep), c.want)
		}
	}
	rep := conformance.Run(context.Background(), panicsOnCapture{sample()}, f)
	for _, r := range rep.Results {
		if r.ID == "C07" && !strings.Contains(r.Detail, "panicked") {
			t.Errorf("a panic should be reported as one: %q", r.Detail)
		}
	}
	if !strings.Contains(rep.Summary(), "2 of 12 checks failed: C07, C08") {
		t.Fatal(rep.Summary())
	}
}

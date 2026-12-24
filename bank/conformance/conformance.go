// Package conformance is what a bank must do to be on the network (ADR-028): a
// suite of checks over the bank side of the protocol, run against any
// implementation of Bank (the sample bank, a gateway to a real bank's API, a
// connect client). A bank that fails a check is not onboarded, whoever wrote
// its adapter, a person or an agent. The checks are deliberately about the
// guarantees the switch relies on (idempotency per transaction and message,
// holds before debits, a truthful CheckTxn, the fence), not about any one API.
package conformance

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Bank is the bank side of the protocol that the switch and reconciliation use.
type Bank interface {
	ValAdd(context.Context, *openupiv1.ValAddRequest) (*openupiv1.ValAddResponse, error)
	Debit(context.Context, *openupiv1.DebitRequest) (*openupiv1.DebitResponse, error)
	Credit(context.Context, *openupiv1.CreditRequest) (*openupiv1.CreditResponse, error)
	Capture(context.Context, *openupiv1.CaptureRequest) (*openupiv1.CaptureResponse, error)
	Reversal(context.Context, *openupiv1.ReversalRequest) (*openupiv1.ReversalResponse, error)
	CheckTxn(context.Context, *openupiv1.CheckTxnRequest) (*openupiv1.CheckTxnResponse, error)
	Report(context.Context, *openupiv1.ReportRequest) (*openupiv1.ReportResponse, error)
}

// Fixtures are the test accounts a bank (usually its sandbox) provides.
type Fixtures struct {
	Participant string // sent in every header
	// RichAccount can be debited Amount several times over; PoorAccount cannot be
	// debited Amount at all; PINAccount is used for the wrong-PIN check, because
	// some banks lock an account after a few wrong PINs (it may equal RichAccount
	// if the bank does not).
	RichAccount    string
	PoorAccount    string
	PINAccount     string
	PayeeAccount   string
	PayeeName      string // if set, ValAdd must return exactly this
	UnknownAccount string
	Amount         int64 // minor units used by the checks
	PIN, WrongPIN  []byte
	// Timeout bounds each call.
	Timeout time.Duration
}

// Status of one check.
type Status string

const (
	Pass Status = "PASS"
	Fail Status = "FAIL"
)

// Result is one check's outcome.
type Result struct {
	ID     string
	Title  string
	Status Status
	Detail string // why it failed; empty on a pass
}

// Report is the whole run.
type Report struct {
	Results []Result
	// Passed is true only if every check passed.
	Passed bool
	Ran    time.Time
}

// Summary is one line for a log or a prompt.
func (r Report) Summary() string {
	pass, fail := 0, 0
	var failed []string
	for _, x := range r.Results {
		if x.Status == Pass {
			pass++
		} else {
			fail++
			failed = append(failed, x.ID)
		}
	}
	if fail == 0 {
		return fmt.Sprintf("all %d checks passed", pass)
	}
	return fmt.Sprintf("%d of %d checks failed: %s", fail, pass+fail, strings.Join(failed, ", "))
}

type check struct {
	id, title string
	run       func(*runner) error
}

var counter atomic.Int64

type runner struct {
	ctx context.Context
	b   Bank
	f   Fixtures
}

func (r *runner) hdr(txn, msg string) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: "1", TxnId: txn, MsgId: msg, ParticipantId: r.f.Participant, SentAt: timestamppb.Now()}
}

func (r *runner) newTxn() string {
	return fmt.Sprintf("conf-%d-%d", time.Now().UnixNano(), counter.Add(1))
}

func (r *runner) amt() *openupiv1.Amount {
	return &openupiv1.Amount{MinorUnits: r.f.Amount, Currency: "INR"}
}

func ok(c openupiv1.ResponseCode) bool { return c == openupiv1.ResponseCode_RESPONSE_CODE_OK }

func (r *runner) debit(txn, msg, acct string, pin []byte) (*openupiv1.DebitResponse, error) {
	return r.b.Debit(r.ctx, &openupiv1.DebitRequest{Header: r.hdr(txn, msg), AccountRef: acct, Amount: r.amt(), EncryptedPinBlock: pin})
}

func (r *runner) credit(txn, msg string) (*openupiv1.CreditResponse, error) {
	return r.b.Credit(r.ctx, &openupiv1.CreditRequest{Header: r.hdr(txn, msg), AccountRef: r.f.PayeeAccount, Amount: r.amt()})
}

func (r *runner) status(txn string, fence bool) (*openupiv1.CheckTxnResponse, error) {
	return r.b.CheckTxn(r.ctx, &openupiv1.CheckTxnRequest{Header: r.hdr(txn, "chk-"+fmt.Sprint(counter.Add(1))), Fence: fence})
}

func (r *runner) reportFor(txn string) (*openupiv1.ReportEntry, error) {
	resp, err := r.b.Report(r.ctx, &openupiv1.ReportRequest{Header: r.hdr(txn, "rep-"+fmt.Sprint(counter.Add(1))),
		From: timestamppb.New(time.Now().Add(-10 * time.Minute)), To: timestamppb.New(time.Now().Add(10 * time.Minute))})
	if err != nil {
		return nil, err
	}
	if !ok(resp.GetCode()) {
		return nil, fmt.Errorf("Report answered %s", resp.GetCode())
	}
	for _, e := range resp.GetEntries() {
		if e.GetTxnId() == txn {
			return e, nil
		}
	}
	return nil, nil
}

func want(got openupiv1.ResponseCode, exp openupiv1.ResponseCode, what string) error {
	if got != exp {
		return fmt.Errorf("%s: got %s, want %s", what, got, exp)
	}
	return nil
}

var checks = []check{
	{"C01", "ValAdd on a real account returns OK and the holder's name", func(r *runner) error {
		resp, err := r.b.ValAdd(r.ctx, &openupiv1.ValAddRequest{Header: r.hdr(r.newTxn(), "m1"), AccountRef: r.f.PayeeAccount})
		if err != nil {
			return err
		}
		if err := want(resp.GetCode(), openupiv1.ResponseCode_RESPONSE_CODE_OK, "ValAdd"); err != nil {
			return err
		}
		if r.f.PayeeName != "" && resp.GetPayeeName() != r.f.PayeeName {
			return fmt.Errorf("payee name %q, want %q", resp.GetPayeeName(), r.f.PayeeName)
		}
		if resp.GetPayeeName() == "" {
			return fmt.Errorf("payee name is empty")
		}
		return nil
	}},
	{"C02", "ValAdd on an unknown account is refused", func(r *runner) error {
		resp, err := r.b.ValAdd(r.ctx, &openupiv1.ValAddRequest{Header: r.hdr(r.newTxn(), "m1"), AccountRef: r.f.UnknownAccount})
		if err != nil {
			return err
		}
		if ok(resp.GetCode()) {
			return fmt.Errorf("an unknown account was accepted")
		}
		return nil
	}},
	{"C03", "Debit places a hold and CheckTxn says so", func(r *runner) error {
		txn := r.newTxn()
		d, err := r.debit(txn, "m1", r.f.RichAccount, r.f.PIN)
		if err != nil {
			return err
		}
		if err := want(d.GetCode(), openupiv1.ResponseCode_RESPONSE_CODE_OK, "Debit"); err != nil {
			return err
		}
		if d.GetHoldRef() == "" {
			return fmt.Errorf("Debit returned no hold_ref")
		}
		s, err := r.status(txn, false)
		if err != nil {
			return err
		}
		if !s.GetHoldPlaced() || s.GetCaptured() || s.GetReversed() || s.GetCreditPosted() {
			return fmt.Errorf("CheckTxn after a debit: hold=%v captured=%v reversed=%v credit=%v", s.GetHoldPlaced(), s.GetCaptured(), s.GetReversed(), s.GetCreditPosted())
		}
		if s.GetHoldRef() != d.GetHoldRef() {
			return fmt.Errorf("CheckTxn hold_ref %q differs from the debit's %q, so a lost reply could not be resolved", s.GetHoldRef(), d.GetHoldRef())
		}
		return nil
	}},
	{"C04", "Debit is idempotent per transaction and message: a repeat holds once", func(r *runner) error {
		txn := r.newTxn()
		a, err := r.debit(txn, "m1", r.f.RichAccount, r.f.PIN)
		if err != nil {
			return err
		}
		b, err := r.debit(txn, "m1", r.f.RichAccount, r.f.PIN)
		if err != nil {
			return err
		}
		if !ok(a.GetCode()) || !ok(b.GetCode()) || a.GetHoldRef() != b.GetHoldRef() {
			return fmt.Errorf("a repeated debit answered %s/%s with hold refs %q/%q; it must repeat the first answer", a.GetCode(), b.GetCode(), a.GetHoldRef(), b.GetHoldRef())
		}
		e, err := r.reportFor(txn)
		if err != nil {
			return err
		}
		if e == nil {
			return fmt.Errorf("Report does not list the transaction")
		}
		if e.GetHoldMinor() != r.f.Amount {
			return fmt.Errorf("the repeat held %d minor units in total, want %d: the debit was applied twice", e.GetHoldMinor(), r.f.Amount)
		}
		return nil
	}},
	{"C05", "Debit with insufficient funds is declined and holds nothing", func(r *runner) error {
		txn := r.newTxn()
		d, err := r.debit(txn, "m1", r.f.PoorAccount, r.f.PIN)
		if err != nil {
			return err
		}
		if err := want(d.GetCode(), openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS, "Debit"); err != nil {
			return err
		}
		s, err := r.status(txn, false)
		if err != nil {
			return err
		}
		if s.GetHoldPlaced() {
			return fmt.Errorf("a declined debit left a hold")
		}
		return nil
	}},
	{"C06", "Debit with a wrong PIN is refused and holds nothing", func(r *runner) error {
		txn := r.newTxn()
		d, err := r.debit(txn, "m1", r.f.PINAccount, r.f.WrongPIN)
		if err != nil {
			return err
		}
		if err := want(d.GetCode(), openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN, "Debit"); err != nil {
			return err
		}
		s, err := r.status(txn, false)
		if err != nil {
			return err
		}
		if s.GetHoldPlaced() {
			return fmt.Errorf("a wrong PIN left a hold")
		}
		return nil
	}},
	{"C07", "Capture turns the hold into a debit, once", func(r *runner) error {
		txn := r.newTxn()
		d, err := r.debit(txn, "m1", r.f.RichAccount, r.f.PIN)
		if err != nil || !ok(d.GetCode()) {
			return fmt.Errorf("setup debit: %v %v", d.GetCode(), err)
		}
		for i, msg := range []string{"m2", "m2", "m3"} { // the same message again, then a new message
			c, err := r.b.Capture(r.ctx, &openupiv1.CaptureRequest{Header: r.hdr(txn, msg), HoldRef: d.GetHoldRef()})
			if err != nil {
				return err
			}
			if !ok(c.GetCode()) && c.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_DUPLICATE {
				return fmt.Errorf("capture %d answered %s", i+1, c.GetCode())
			}
		}
		s, err := r.status(txn, false)
		if err != nil {
			return err
		}
		if !s.GetCaptured() || s.GetReversed() {
			return fmt.Errorf("CheckTxn after capture: captured=%v reversed=%v", s.GetCaptured(), s.GetReversed())
		}
		e, err := r.reportFor(txn)
		if err != nil || e == nil || e.GetHoldMinor() != r.f.Amount || !e.GetCaptured() {
			return fmt.Errorf("Report after capture: %v (err %v); the debit must be %d exactly once", e, err, r.f.Amount)
		}
		return nil
	}},
	{"C08", "Reversal releases a hold, and a reversed hold cannot be captured", func(r *runner) error {
		txn := r.newTxn()
		d, err := r.debit(txn, "m1", r.f.RichAccount, r.f.PIN)
		if err != nil || !ok(d.GetCode()) {
			return fmt.Errorf("setup debit: %v %v", d.GetCode(), err)
		}
		rv, err := r.b.Reversal(r.ctx, &openupiv1.ReversalRequest{Header: r.hdr(txn, "m2"), HoldRef: d.GetHoldRef()})
		if err != nil {
			return err
		}
		if err := want(rv.GetCode(), openupiv1.ResponseCode_RESPONSE_CODE_OK, "Reversal"); err != nil {
			return err
		}
		s, err := r.status(txn, false)
		if err != nil {
			return err
		}
		if !s.GetReversed() || s.GetCaptured() {
			return fmt.Errorf("CheckTxn after reversal: reversed=%v captured=%v", s.GetReversed(), s.GetCaptured())
		}
		c, err := r.b.Capture(r.ctx, &openupiv1.CaptureRequest{Header: r.hdr(txn, "m3"), HoldRef: d.GetHoldRef()})
		if err != nil {
			return err
		}
		if ok(c.GetCode()) {
			return fmt.Errorf("a reversed hold was captured")
		}
		return nil
	}},
	{"C09", "Credit posts once, however many times it is repeated", func(r *runner) error {
		txn := r.newTxn()
		a, err := r.credit(txn, "m1")
		if err != nil {
			return err
		}
		b, err := r.credit(txn, "m1")
		if err != nil {
			return err
		}
		if !ok(a.GetCode()) || !ok(b.GetCode()) || a.GetCreditRef() == "" || a.GetCreditRef() != b.GetCreditRef() {
			return fmt.Errorf("repeated credit answered %s/%s with refs %q/%q; it must repeat the first answer", a.GetCode(), b.GetCode(), a.GetCreditRef(), b.GetCreditRef())
		}
		s, err := r.status(txn, false)
		if err != nil {
			return err
		}
		if !s.GetCreditPosted() {
			return fmt.Errorf("CheckTxn does not show the credit")
		}
		e, err := r.reportFor(txn)
		if err != nil || e == nil || e.GetCreditMinor() != r.f.Amount {
			return fmt.Errorf("Report shows %v (err %v); the credit must be %d exactly once", e, err, r.f.Amount)
		}
		return nil
	}},
	{"C10", "CheckTxn on a transaction the bank never saw says it did nothing", func(r *runner) error {
		s, err := r.status(r.newTxn(), false)
		if err != nil {
			return err
		}
		if err := want(s.GetCode(), openupiv1.ResponseCode_RESPONSE_CODE_OK, "CheckTxn"); err != nil {
			return err
		}
		if s.GetHoldPlaced() || s.GetCreditPosted() || s.GetCaptured() || s.GetReversed() {
			return fmt.Errorf("CheckTxn invented activity for an unknown transaction")
		}
		return nil
	}},
	{"C11", "The fence: after CheckTxn with fence, a late debit or credit for that transaction is refused", func(r *runner) error {
		txn := r.newTxn()
		if s, err := r.status(txn, true); err != nil || !ok(s.GetCode()) || s.GetHoldPlaced() {
			return fmt.Errorf("fencing an unseen transaction: %v %v", s, err)
		}
		d, err := r.debit(txn, "late-1", r.f.RichAccount, r.f.PIN)
		if err != nil {
			return err
		}
		if err := want(d.GetCode(), openupiv1.ResponseCode_RESPONSE_CODE_TXN_CANCELLED, "a debit after the fence"); err != nil {
			return err
		}
		c, err := r.credit(txn, "late-2")
		if err != nil {
			return err
		}
		if err := want(c.GetCode(), openupiv1.ResponseCode_RESPONSE_CODE_TXN_CANCELLED, "a credit after the fence"); err != nil {
			return err
		}
		s, err := r.status(txn, false)
		if err != nil {
			return err
		}
		if s.GetHoldPlaced() || s.GetCreditPosted() {
			return fmt.Errorf("something got through the fence")
		}
		return nil
	}},
	{"C12", "Report lists the transactions in a window with their amounts", func(r *runner) error {
		txn := r.newTxn()
		if d, err := r.debit(txn, "m1", r.f.RichAccount, r.f.PIN); err != nil || !ok(d.GetCode()) {
			return fmt.Errorf("setup debit: %v %v", d.GetCode(), err)
		}
		e, err := r.reportFor(txn)
		if err != nil {
			return err
		}
		if e == nil {
			return fmt.Errorf("the transaction is missing from the report")
		}
		if !e.GetHoldPlaced() || e.GetHoldMinor() != r.f.Amount || e.GetFirstSeen() == nil {
			return fmt.Errorf("report entry: hold=%v hold_minor=%d first_seen=%v", e.GetHoldPlaced(), e.GetHoldMinor(), e.GetFirstSeen())
		}
		return nil
	}},
}

// Checks lists the check ids and titles.
func Checks() []Result {
	var out []Result
	for _, c := range checks {
		out = append(out, Result{ID: c.id, Title: c.title})
	}
	return out
}

// Run executes every check. Checks are independent: a failing one never stops
// the others, a panic or a timeout is a failure of that check, and each uses
// fresh transaction ids.
func Run(ctx context.Context, b Bank, f Fixtures) Report {
	if f.Timeout <= 0 {
		f.Timeout = 10 * time.Second
	}
	if f.PINAccount == "" {
		f.PINAccount = f.RichAccount
	}
	rep := Report{Ran: time.Now()}
	for _, c := range checks {
		res := Result{ID: c.id, Title: c.title, Status: Pass}
		func() {
			cctx, cancel := context.WithTimeout(ctx, f.Timeout)
			defer cancel()
			defer func() {
				if p := recover(); p != nil {
					res.Status, res.Detail = Fail, fmt.Sprintf("the adapter panicked: %v", p)
				}
			}()
			if err := c.run(&runner{ctx: cctx, b: b, f: f}); err != nil {
				res.Status, res.Detail = Fail, err.Error()
			}
		}()
		rep.Results = append(rep.Results, res)
	}
	rep.Passed = true
	for _, x := range rep.Results {
		if x.Status != Pass {
			rep.Passed = false
		}
	}
	return rep
}

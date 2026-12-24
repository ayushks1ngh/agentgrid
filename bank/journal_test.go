package bank

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank/ledger"
	"google.golang.org/protobuf/proto"
)

const ok = openupiv1.ResponseCode_RESPONSE_CODE_OK

func head(txn, msg string) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: "v1", TxnId: txn, MsgId: msg}
}

func start(t *testing.T, path string, p Profile) *Service {
	t.Helper()
	s := New("bank-a", ledger.New("A"), StaticPIN("9876"), p)
	if _, err := s.OpenJournal(path); err != nil {
		t.Fatal(err)
	}
	for ref, bal := range map[string]int64{"alice": 100_000, "bob": 0} {
		if err := s.OpenAccount(ref, ref, bal); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func debit(txn string, amt int64, pin string) *openupiv1.DebitRequest {
	return &openupiv1.DebitRequest{Header: head(txn, "debit"), AccountRef: "alice", Amount: inr(amt), EncryptedPinBlock: []byte(pin)}
}

func TestARestartedBankRemembersEverything(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "j")
	s := start(t, path, Profile{})
	d := must[*openupiv1.DebitResponse](t)(s.Debit(ctx, debit("t1", 30_000, "9876")))
	must[*openupiv1.CaptureResponse](t)(s.Capture(ctx, &openupiv1.CaptureRequest{Header: head("t1", "capture"), HoldRef: d.HoldRef}))
	open := must[*openupiv1.DebitResponse](t)(s.Debit(ctx, debit("t2", 5_000, "9876"))) // still held
	must[*openupiv1.CreditResponse](t)(s.Credit(ctx, &openupiv1.CreditRequest{Header: head("t3", "credit"), AccountRef: "bob", Amount: inr(700)}))
	must[*openupiv1.CheckTxnResponse](t)(s.CheckTxn(ctx, &openupiv1.CheckTxnRequest{Header: head("t4", "check"), Fence: true}))
	res := must[*openupiv1.ReserveCreateResponse](t)(s.ReserveCreate(ctx, &openupiv1.ReserveCreateRequest{Header: head("t5", "res"), AccountRef: "alice", ReserveId: "r1", AgentId: "ag",
		Amount: inr(10_000), PerPayment: inr(1_000), ExpiresAtUnix: time.Now().Add(time.Hour).Unix(), EncryptedPinBlock: []byte("9876")}))
	must[*openupiv1.LiteTopUpResponse](t)(s.LiteTopUp(ctx, &openupiv1.LiteTopUpRequest{Header: head("t6", "lite"), AccountRef: "alice", Amount: inr(2_000), EncryptedPinBlock: []byte("9876")}))
	must[*openupiv1.RegisterMandateResponse](t)(s.RegisterMandate(ctx, &openupiv1.RegisterMandateRequest{Header: head("t7", "man"), AccountRef: "alice", MandateId: "m1", PayeeVpa: "bob@b", MaxAmount: inr(500), EncryptedPinBlock: []byte("9876")}))
	if res.Code != ok || open.Code != ok {
		t.Fatalf("setup: %v %v", res, open)
	}
	bad := must[*openupiv1.DebitResponse](t)(s.Debit(ctx, debit("t8", 1, "0000")))
	bal, held, _ := s.ledger.Balance("alice")
	entries := s.ledger.Entries()

	for range 2 { // and again: starting twice must not count anything twice
		s = start(t, path, Profile{})
		if b, h, _ := s.ledger.Balance("alice"); b != bal || h != held {
			t.Fatalf("alice has %d (%d held), had %d (%d held)", b, h, bal, held)
		}
		if got := s.ledger.Entries(); len(got) != len(entries) {
			t.Fatalf("%d journal entries, had %d", len(got), len(entries))
		}
	}
	// A retry after the restart gets the first answer and moves nothing.
	if again := must[*openupiv1.DebitResponse](t)(s.Debit(ctx, debit("t1", 30_000, "9876"))); !proto.Equal(again, d) {
		t.Fatalf("retry answered %v, first answer %v", again, d)
	}
	if again := must[*openupiv1.DebitResponse](t)(s.Debit(ctx, debit("t8", 1, "0000"))); !proto.Equal(again, bad) {
		t.Fatalf("retry answered %v, first answer %v", again, bad)
	}
	// The fence still refuses a late debit; the hold can still be captured.
	if late := must[*openupiv1.DebitResponse](t)(s.Debit(ctx, debit("t4", 1, "9876"))); late.Code != openupiv1.ResponseCode_RESPONSE_CODE_TXN_CANCELLED {
		t.Fatalf("a fenced transaction was debited: %v", late)
	}
	if c := must[*openupiv1.CaptureResponse](t)(s.Capture(ctx, &openupiv1.CaptureRequest{Header: head("t2", "capture"), HoldRef: open.HoldRef})); c.Code != ok {
		t.Fatalf("the hold was forgotten: %v", c)
	}
	st := must[*openupiv1.ReserveStatusResponse](t)(s.ReserveStatus(ctx, &openupiv1.ReserveStatusRequest{Header: head("q", "q"), AccountRef: "alice", ReserveId: "r1"}))
	if st.Code != ok || st.Remaining.GetMinorUnits() != 10_000 {
		t.Fatalf("the agent's reserve was forgotten: %v", st)
	}
	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, []byte("9876")) || bytes.Contains(raw, []byte("OTg3Ng")) || strings.Contains(string(raw), "EncryptedPin") {
		t.Fatal("the journal holds a PIN")
	}
	// The PIN is absent from the decoded requests too, whatever base64 did to it.
	if c := withoutPIN(debit("x", 1, "9876")).(*openupiv1.DebitRequest); len(c.EncryptedPinBlock) != 0 {
		t.Fatal("withoutPIN kept the PIN")
	}
}

func TestAHalfWrittenLastLineIsDropped(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "j")
	s := start(t, path, Profile{})
	must[*openupiv1.DebitResponse](t)(s.Debit(ctx, debit("t1", 100, "9876")))
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"at":"2026-`)
	f.Close()
	s = start(t, path, Profile{})
	must[*openupiv1.DebitResponse](t)(s.Debit(ctx, debit("t2", 200, "9876")))
	s = start(t, path, Profile{}) // the line written after the torn one must be readable
	if _, held, _ := s.ledger.Balance("alice"); held != 300 {
		t.Fatalf("held %d, want 300", held)
	}
}

func TestAChangedJournalStopsTheBank(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "j")
	s := start(t, path, Profile{})
	must[*openupiv1.DebitResponse](t)(s.Debit(ctx, debit("t1", 60_000, "9876")))
	raw, _ := os.ReadFile(path)
	os.WriteFile(path, bytes.Replace(raw, []byte(`"Balance":100000`), []byte(`"Balance":10`), 1), 0o600)
	if _, err := New("bank-a", ledger.New("A"), StaticPIN("9876"), Profile{}).OpenJournal(path); err == nil {
		t.Fatal("the bank started on a journal that no longer adds up")
	}
}

func TestABankThatCannotWriteAnswersNothing(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "j")
	s := start(t, path, Profile{})
	s.journal.f.Close()
	if r, err := s.Debit(ctx, debit("t1", 100, "9876")); !errors.Is(err, ErrJournal) {
		t.Fatalf("answered %v, %v for an operation that is not on disk", r, err)
	}
	if _, err := s.CheckTxn(ctx, &openupiv1.CheckTxnRequest{Header: head("t1", "c")}); !errors.Is(err, ErrJournal) {
		t.Fatal("reported on a ledger that is ahead of its disk")
	}
	s = start(t, path, Profile{})
	if _, held, _ := s.ledger.Balance("alice"); held != 0 {
		t.Fatalf("held %d after a restart, want 0", held)
	}
}

func TestRefusedCreditsAreReplayedAsRefused(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "j")
	s := start(t, path, Profile{RejectCredit: openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED})
	req := &openupiv1.CreditRequest{Header: head("t1", "credit"), AccountRef: "bob", Amount: inr(100)}
	first := must[*openupiv1.CreditResponse](t)(s.Credit(ctx, req))
	s = start(t, path, Profile{}) // healthy now, but the answer given stands
	if got := must[*openupiv1.CreditResponse](t)(s.Credit(ctx, req)); !proto.Equal(got, first) {
		t.Fatalf("got %v, first answer %v", got, first)
	}
}

func TestParallelOperationsReplayTheSame(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "j")
	s := start(t, path, Profile{})
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Debit(ctx, debit(string(rune('A'+i%20)), 100, "9876")) // each three times
		}()
	}
	wg.Wait()
	for range 2 {
		if _, held, _ := s.ledger.Balance("alice"); held != 2000 {
			t.Fatalf("held %d, want 2000", held)
		}
		s = start(t, path, Profile{})
	}
}

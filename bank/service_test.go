package bank

import (
	"context"
	"errors"
	"testing"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank/ledger"
)

func newTest() *Service {
	l := ledger.New("T")
	l.Open("a", "A", 100_000)
	l.Open("b", "B", 0)
	return New("bank-t", l, StaticPIN("1234"), Profile{})
}

func h(txn, msg string) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: "1", TxnId: txn, MsgId: msg}
}

// The pair (txn_id, msg_id) is the idempotency key, so a request without one
// cannot be handled safely and must be refused rather than keyed on "/".
func TestARequestWithoutIdsIsRefused(t *testing.T) {
	s := newTest()
	ctx := context.Background()
	for _, hdr := range []*openupiv1.Header{nil, h("", "m1"), h("t1", ""), h("", "")} {
		if _, err := s.ValAdd(ctx, &openupiv1.ValAddRequest{Header: hdr, AccountRef: "a"}); !errors.Is(err, ErrBadHeader) {
			t.Errorf("%v: %v", hdr, err)
		}
		if _, err := s.Debit(ctx, &openupiv1.DebitRequest{Header: hdr, AccountRef: "a", Amount: &openupiv1.Amount{MinorUnits: 5}, EncryptedPinBlock: []byte("1234")}); !errors.Is(err, ErrBadHeader) {
			t.Errorf("%v: %v", hdr, err)
		}
	}
	if _, held, _ := s.ledger.Balance("a"); held != 0 {
		t.Fatalf("a refused request held %d", held)
	}
}

// A message id reused for a different operation must not be answered with the
// stored reply of the first (it used to panic converting the wrong reply type).
func TestTheSameIdsForADifferentOperationAreADifferentMessage(t *testing.T) {
	s := newTest()
	ctx := context.Background()
	v, err := s.ValAdd(ctx, &openupiv1.ValAddRequest{Header: h("t1", "m1"), AccountRef: "a"})
	if err != nil || v.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		t.Fatal(v, err)
	}
	d, err := s.Debit(ctx, &openupiv1.DebitRequest{Header: h("t1", "m1"), AccountRef: "a", Amount: &openupiv1.Amount{MinorUnits: 500}, EncryptedPinBlock: []byte("1234")})
	if err != nil || d.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK || d.HoldRef == "" {
		t.Fatalf("%v %v", d, err)
	}
	// The same operation with the same ids still repeats the first reply.
	d2, _ := s.Debit(ctx, &openupiv1.DebitRequest{Header: h("t1", "m1"), AccountRef: "a", Amount: &openupiv1.Amount{MinorUnits: 500}, EncryptedPinBlock: []byte("1234")})
	if d2.HoldRef != d.HoldRef {
		t.Fatal("a repeat was not answered from the stored reply")
	}
	if _, held, _ := s.ledger.Balance("a"); held != 500 {
		t.Fatalf("held %d", held)
	}
}

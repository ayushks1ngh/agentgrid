package settlement

import (
	"context"
	"testing"
	"time"
)

func TestLookupFindsAPaymentInAnyCycleAndOnlyThat(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	at := time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)
	m.Record(ctx, Entry{TxnID: "t1", CycleID: "c1", Remitter: "bank-a", Beneficiary: "bank-b", Amount: 500, At: at})
	m.Record(ctx, Entry{TxnID: "t2", CycleID: "c2", Remitter: "bank-a", Beneficiary: "bank-b", Amount: 700, At: at})
	if e, ok, err := m.Lookup(ctx, "t2"); err != nil || !ok || e.CycleID != "c2" || e.Amount != 700 {
		t.Fatalf("%+v %v %v", e, ok, err)
	}
	if _, ok, _ := m.Lookup(ctx, "t3"); ok {
		t.Fatal("an unrecorded payment was found")
	}
}

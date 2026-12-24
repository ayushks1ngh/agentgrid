package proposal

import (
	"context"
	"testing"
)

// The store contract that the service relies on, checked on the in-memory store
// (the Postgres store has the same test against a real database).
func TestSwapRefusesAWriteFromAnOldRead(t *testing.T) {
	ctx := context.Background()
	st := NewMemory()
	p := Proposal{ID: "P1", Kind: SubjectException, SubjectID: "E1", Status: StatusPending, ProposedBy: "agent:a"}
	st.Create(ctx, p)

	first := p
	first.Approvals = []string{"asha"}
	if ok, err := st.Swap(ctx, first, StatusPending); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	second := p // read before the first write: same version, same status
	second.Approvals = []string{"ravi"}
	if ok, _ := st.Swap(ctx, second, StatusPending); ok {
		t.Fatal("a write from an old read overwrote a newer one")
	}
	got, _ := st.Get(ctx, "P1")
	if got.Version != 1 || len(got.Approvals) != 1 || got.Approvals[0] != "asha" {
		t.Fatalf("%+v", got)
	}
	// With the current version it goes through, and the status must also match.
	next := got
	next.Status = StatusApproved
	if ok, _ := st.Swap(ctx, next, StatusApplying); ok {
		t.Fatal("wrong from-status accepted")
	}
	if ok, _ := st.Swap(ctx, next, StatusPending); !ok {
		t.Fatal("current version refused")
	}
}

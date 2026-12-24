package main

import (
	"context"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/core/metrics"
)

func TestTheBackOfficeReportsWhatIsWaiting(t *testing.T) {
	r, exc := metrics.New(), reconciliation.NewMemoryStore()
	if err := exc.Upsert(context.Background(), reconciliation.Exception{ID: "e1", Status: reconciliation.StatusOpen}); err != nil {
		t.Fatal(err)
	}
	instrument(r, reconciliation.NewProjection(), notify.New(notify.Config{}, nil, nil, nil), exc, dispute.NewMemory(), incident.NewMemory(), proposal.NewMemory(), settlement.NewMemory())
	var b strings.Builder
	if err := r.Write(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"backoffice_exceptions_open 1\n", "backoffice_incidents_open 0\n", "backoffice_notifications_waiting 0\n", "backoffice_settlement_cycles_open 0\n"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
}

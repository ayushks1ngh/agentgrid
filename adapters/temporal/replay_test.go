package temporal

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	corewf "github.com/ayushks1ngh/npci/core/workflow"
	"github.com/ayushks1ngh/npci/core/workflow/enginetest"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
)

// Running workflows replay their recorded history against the code in this
// package. If a change alters the sequence of steps a workflow takes, any
// execution in flight when it is deployed fails with a non-determinism error.
// These tests replay histories recorded from a real server (testdata/*.json)
// against the current code, so such a change fails here instead.
//
// Re-record them, only when a change has been made safe with workflow.GetVersion:
//
//	OPENUPI_TEST_TEMPORAL=localhost:7233 OPENUPI_RECORD_HISTORY=1 go test -run Record ./...

func TestWorkflowsReplayRecordedHistories(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no recorded histories in testdata: %v", err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			r := worker.NewWorkflowReplayer()
			r.RegisterWorkflowWithOptions(DisputeSLA, workflow.RegisterOptions{Name: DisputeSLAName})
			r.RegisterWorkflowWithOptions(TxnRecovery, workflow.RegisterOptions{Name: TxnRecoveryName})
			r.RegisterWorkflowWithOptions(RunJob, workflow.RegisterOptions{Name: RunJobName})
			if err := r.ReplayWorkflowHistoryFromJSONFile(nil, f); err != nil {
				t.Fatalf("the current workflow code cannot replay this recorded history: %v", err)
			}
		})
	}
}

func TestRecordGoldenHistories(t *testing.T) {
	if os.Getenv("OPENUPI_RECORD_HISTORY") == "" {
		t.Skip("set OPENUPI_RECORD_HISTORY=1 to re-record the golden histories")
	}
	address := addr(t)
	p := enginetest.Slow
	p.GiveUpAfter = 2 * time.Second
	e := newEngine(t, p)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var resumes int
	go e.Run(ctx, corewf.Handlers{
		EscalateDispute: func(context.Context, string) error { return nil },
		ResumeTxn: func(context.Context, string) (bool, error) {
			resumes++
			if resumes < 6 { // long enough to cross the give-up time, then resolves
				return false, fmt.Errorf("bank not answering")
			}
			return true, nil
		},
		GiveUpTxn: func(context.Context, string, string) error { return nil },
		Job:       func(context.Context, string) error { return nil },
	})
	_ = address

	// A dispute: armed, moved, escalated, then closed.
	d := fmt.Sprintf("rec-%d", time.Now().UnixNano())
	must(t, e.WatchDispute(ctx, d, time.Now().Add(5*time.Second)))
	must(t, e.WatchDispute(ctx, d, time.Now().Add(1500*time.Millisecond)))
	time.Sleep(3500 * time.Millisecond)
	must(t, e.UnwatchDispute(ctx, d))
	// A payment recovery that gives up once and then resolves.
	tx := fmt.Sprintf("rec-t-%d", time.Now().UnixNano())
	must(t, e.RecoverTxn(ctx, tx))
	// A periodic job run, started by hand through the same workflow.
	jid := fmt.Sprintf("rec-j-%d", time.Now().UnixNano())
	run, err := e.c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: jid, TaskQueue: e.cfg.TaskQueue}, RunJobName, "close-cycles")
	must(t, err)
	must(t, run.Get(ctx, nil))

	for name, id := range map[string]string{"dispute_sla": disputeWorkflowID(d), "txn_recovery": recoverWorkflowID(tx), "run_job": jid} {
		wfRun := e.c.GetWorkflow(ctx, id, "")
		must(t, wfRun.Get(ctx, nil)) // wait for it to finish so the history is complete
		it := e.c.GetWorkflowHistory(ctx, id, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		var h historypb.History
		for it.HasNext() {
			ev, err := it.Next()
			must(t, err)
			h.Events = append(h.Events, ev)
		}
		b, err := protojson.MarshalOptions{Indent: "  "}.Marshal(&h)
		must(t, err)
		must(t, os.WriteFile(filepath.Join("testdata", name+".json"), b, 0o644))
		t.Logf("recorded %s: %d events", name, len(h.Events))
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

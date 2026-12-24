package temporal

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	corewf "github.com/ayushks1ngh/npci/core/workflow"
	"github.com/ayushks1ngh/npci/core/workflow/enginetest"
)

// Needs a Temporal server: OPENUPI_TEST_TEMPORAL=localhost:7233 go test ./...
// `make test-temporal` starts one in Docker.
func addr(t *testing.T) string {
	t.Helper()
	a := os.Getenv("OPENUPI_TEST_TEMPORAL")
	if a == "" {
		t.Skip("OPENUPI_TEST_TEMPORAL is not set")
	}
	return a
}

var queueSeq atomic.Int64

// each engine gets its own task queue, so a workflow left behind by one test
// is never picked up by another test's worker and handlers
func newEngine(t *testing.T, p corewf.RecoveryPolicy) *Engine {
	t.Helper()
	e, err := New(context.Background(), Config{
		Address: addr(t), TaskQueue: fmt.Sprintf("test-%d-%d", time.Now().UnixNano(), queueSeq.Add(1)),
		Policy: p, ConnectTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}

func TestTemporalMeetsTheEngineContractOnARealServer(t *testing.T) {
	addr(t)
	enginetest.Run(t, func(t *testing.T, p corewf.RecoveryPolicy) corewf.Engine { return newEngine(t, p) }, enginetest.Slow)
}

func TestCannotReachTheServerGivesUpAfterTheTimeout(t *testing.T) {
	start := time.Now()
	_, err := New(context.Background(), Config{Address: "127.0.0.1:1", TaskQueue: "x", ConnectTimeout: 1500 * time.Millisecond})
	if err == nil {
		t.Fatal("connected to nothing")
	}
	if took := time.Since(start); took < time.Second || took > 15*time.Second {
		t.Fatalf("took %s; want a retry period near the 1.5s timeout", took)
	}
}

// The point of Temporal: a timer lives in the server, not in the process that
// set it. One worker arms it and goes away; a different worker, started later,
// is the one that acts on it. (The in-process engine cannot do this.)
func TestADisputeTimerSurvivesTheWorkerThatArmedIt(t *testing.T) {
	addr(t)
	queue := fmt.Sprintf("durable-%d", time.Now().UnixNano())
	mk := func() *Engine {
		e, err := New(context.Background(), Config{Address: addr(t), TaskQueue: queue, Policy: enginetest.Slow, ConnectTimeout: 30 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(e.Close)
		return e
	}
	id := fmt.Sprintf("d-%d", time.Now().UnixNano())

	// The first process arms a timer for 4 seconds from now and serves briefly.
	first := mk()
	ctx1, stop1 := context.WithCancel(context.Background())
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		first.Run(ctx1, corewf.Handlers{EscalateDispute: func(context.Context, string) error {
			t.Error("the first worker escalated: it should be gone by then")
			return nil
		}})
	}()
	if err := first.WatchDispute(context.Background(), id, time.Now().Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	stop1() // the process that armed the timer is gone
	<-done1

	// A second process comes up later and finds the timer waiting.
	var fired atomic.Int32
	second := mk()
	ctx2, stop2 := context.WithCancel(context.Background())
	defer stop2()
	go second.Run(ctx2, corewf.Handlers{EscalateDispute: func(_ context.Context, got string) error {
		if got == id {
			fired.Add(1)
		}
		return nil
	}})
	deadline := time.Now().Add(15 * time.Second)
	for fired.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if fired.Load() != 1 {
		t.Fatalf("the replacement worker escalated %d times, want 1", fired.Load())
	}
	time.Sleep(1500 * time.Millisecond)
	if fired.Load() != 1 {
		t.Fatalf("escalated %d times", fired.Load())
	}
}

func TestARecoveryLoopCarriesOnAcrossAWorkerRestart(t *testing.T) {
	addr(t)
	queue := fmt.Sprintf("durable-r-%d", time.Now().UnixNano())
	mk := func() *Engine {
		e, err := New(context.Background(), Config{Address: addr(t), TaskQueue: queue, Policy: enginetest.Slow, ConnectTimeout: 30 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(e.Close)
		return e
	}
	id := fmt.Sprintf("t-%d", time.Now().UnixNano())
	var attempts atomic.Int32
	var resolved atomic.Bool
	handlers := func(allowResolve bool) corewf.Handlers {
		return corewf.Handlers{
			ResumeTxn: func(context.Context, string) (bool, error) {
				attempts.Add(1)
				if allowResolve {
					resolved.Store(true)
					return true, nil
				}
				return false, fmt.Errorf("bank not answering")
			},
			GiveUpTxn: func(context.Context, string, string) error { return nil },
		}
	}
	first := mk()
	ctx1, stop1 := context.WithCancel(context.Background())
	done1 := make(chan struct{})
	go func() { defer close(done1); first.Run(ctx1, handlers(false)) }()
	if err := first.RecoverTxn(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if attempts.Load() == 0 {
		t.Fatal("the first worker never tried")
	}
	stop1() // the switch process restarts
	<-done1

	second := mk()
	ctx2, stop2 := context.WithCancel(context.Background())
	defer stop2()
	go second.Run(ctx2, handlers(true))
	deadline := time.Now().Add(20 * time.Second)
	for !resolved.Load() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !resolved.Load() {
		t.Fatal("the recovery loop did not continue on the new worker: it was lost with the old process")
	}
}

func TestFromEnvChoosesAndValidatesTheEngine(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	ctx := context.Background()
	e, closeFn, err := FromEnv(ctx, env(nil), "q", corewf.RecoveryPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	closeFn()
	if _, ok := e.(*corewf.Local); !ok {
		t.Fatalf("default engine is %T, want the in-process one", e)
	}
	for name, m := range map[string]map[string]string{
		"unknown engine":       {"WORKFLOW_ENGINE": "cron"},
		"temporal, no address": {"WORKFLOW_ENGINE": "temporal"},
		"bad concurrency":      {"WORKFLOW_CONCURRENCY": "lots"},
		"zero concurrency":     {"WORKFLOW_CONCURRENCY": "0"},
		"bad timeout":          {"WORKFLOW_ENGINE": "temporal", "TEMPORAL_ADDRESS": "x:1", "TEMPORAL_CONNECT_TIMEOUT": "soon"},
	} {
		if _, _, err := FromEnv(ctx, env(m), "q", corewf.RecoveryPolicy{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Unreachable server: waits its timeout, then says so.
	start := time.Now()
	_, _, err = FromEnv(ctx, env(map[string]string{"WORKFLOW_ENGINE": "temporal", "TEMPORAL_ADDRESS": "127.0.0.1:1", "TEMPORAL_CONNECT_TIMEOUT": "1s"}), "q", corewf.RecoveryPolicy{})
	if err == nil || time.Since(start) < 800*time.Millisecond {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
}

func TestFromEnvQueueDefaultsAndOverrides(t *testing.T) {
	addr(t)
	env := func(extra map[string]string) func(string) string {
		m := map[string]string{"WORKFLOW_ENGINE": "temporal", "TEMPORAL_ADDRESS": addr(t)}
		for k, v := range extra {
			m[k] = v
		}
		return func(k string) string { return m[k] }
	}
	a, closeA, err := FromEnv(context.Background(), env(nil), "openupi-switch-1", corewf.RecoveryPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeA()
	if q := a.(*Engine).cfg.TaskQueue; q != "openupi-switch-1" {
		t.Fatalf("default queue %q", q)
	}
	b, closeB, err := FromEnv(context.Background(), env(map[string]string{"TEMPORAL_TASK_QUEUE": "custom", "TEMPORAL_NAMESPACE": "default"}), "x", corewf.RecoveryPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeB()
	if q := b.(*Engine).cfg.TaskQueue; q != "custom" {
		t.Fatalf("overridden queue %q", q)
	}
}

// Package temporal is the Temporal implementation of the Workflow port
// (core/workflow, ADR-020). It owns every Temporal type: nothing outside this
// package imports the SDK.
package temporal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	corewf "github.com/ayushks1ngh/npci/core/workflow"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	sdktemporal "go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
)

// Config says where Temporal is and how this process uses it.
type Config struct {
	// Address is the frontend, host:port.
	Address string
	// Namespace is the Temporal namespace (default "default").
	Namespace string
	// TaskQueue is the queue this process serves. Starting a workflow puts it on
	// this queue, so a process only starts work it will also serve.
	TaskQueue string
	// Policy shapes payment recovery.
	Policy corewf.RecoveryPolicy
	// Concurrency bounds how many activities this process runs at once (default 64).
	Concurrency int
	// ConnectTimeout is how long New keeps trying to reach the server (default 2m).
	// On a cold start a service often comes up before Temporal does.
	ConnectTimeout time.Duration
}

// Engine implements workflow.Engine on Temporal.
type Engine struct {
	cfg Config
	c   client.Client
}

var _ corewf.Engine = (*Engine)(nil)

// New connects to Temporal, retrying until ConnectTimeout.
func New(ctx context.Context, cfg Config) (*Engine, error) {
	if cfg.Namespace == "" {
		cfg.Namespace = "default"
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 64
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 2 * time.Minute
	}
	cfg.Policy = cfg.Policy.Normalised()
	host, _ := os.Hostname()
	deadline := time.Now().Add(cfg.ConnectTimeout)
	var lastErr error
	for delay := 250 * time.Millisecond; ; delay = min(delay*2, 3*time.Second) {
		c, err := client.Dial(client.Options{HostPort: cfg.Address, Namespace: cfg.Namespace, Identity: "openupi@" + host + ":" + cfg.TaskQueue})
		if err == nil {
			return &Engine{cfg: cfg, c: c}, nil
		}
		lastErr = err
		remaining := time.Until(deadline)
		if ctx.Err() != nil || remaining <= 0 {
			return nil, fmt.Errorf("temporal: cannot reach %s: %w", cfg.Address, lastErr)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(delay, remaining)):
		}
	}
}

// Client exposes the SDK client to this module's tests and tools.
func (e *Engine) Client() client.Client { return e.c }

// Close releases the connection.
func (e *Engine) Close() { e.c.Close() }

func disputeWorkflowID(id string) string { return "dispute-" + id }
func recoverWorkflowID(id string) string { return "recover-" + id }
func jobScheduleID(job string) string    { return "job-" + job }

// WatchDispute starts the dispute's timer, or moves it if one is running. It is
// one atomic call to the server, so concurrent callers cannot start two.
func (e *Engine) WatchDispute(ctx context.Context, id string, due time.Time) error {
	_, err := e.c.SignalWithStartWorkflow(ctx, disputeWorkflowID(id), signalRearm, due.UTC(), client.StartWorkflowOptions{
		ID: disputeWorkflowID(id), TaskQueue: e.cfg.TaskQueue,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
	}, DisputeSLAName, DisputeSLAInput{ID: id, Due: due.UTC()})
	return err
}

// UnwatchDispute cancels the dispute's timer. A dispute that is not watched, or
// whose timer already ended, is not an error.
func (e *Engine) UnwatchDispute(ctx context.Context, id string) error {
	err := e.c.SignalWorkflow(ctx, disputeWorkflowID(id), "", signalClose, nil)
	var nf *serviceerror.NotFound
	if errors.As(err, &nf) {
		return nil
	}
	return err
}

// RecoverTxn starts resolution of a stuck payment. If one is already running
// for it, that one is used.
func (e *Engine) RecoverTxn(ctx context.Context, id string) error {
	_, err := e.c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: recoverWorkflowID(id), TaskQueue: e.cfg.TaskQueue,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
	}, TxnRecoveryName, RecoveryInput{ID: id, Policy: e.cfg.Policy})
	return err
}

// Every creates, or re-times, a schedule that runs the job at the interval. A
// run that is still going when the next is due makes the next one skip.
func (e *Engine) Every(ctx context.Context, job string, every time.Duration) error {
	sc := e.c.ScheduleClient()
	spec := client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: every}}}
	_, err := sc.Create(ctx, client.ScheduleOptions{
		ID: jobScheduleID(job), Spec: spec,
		Action:  &client.ScheduleWorkflowAction{ID: "job-run-" + job, Workflow: RunJobName, Args: []any{job}, TaskQueue: e.cfg.TaskQueue},
		Overlap: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP,
	})
	if errors.Is(err, sdktemporal.ErrScheduleAlreadyRunning) {
		return sc.GetHandle(ctx, jobScheduleID(job)).Update(ctx, client.ScheduleUpdateOptions{
			DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
				in.Description.Schedule.Spec = &spec
				return &client.ScheduleUpdate{Schedule: &in.Description.Schedule}, nil
			},
		})
	}
	return err
}

// Run serves the workflows and activities on this process's task queue until
// ctx ends.
func (e *Engine) Run(ctx context.Context, h corewf.Handlers) error {
	w := worker.New(e.c, e.cfg.TaskQueue, worker.Options{
		MaxConcurrentActivityExecutionSize: e.cfg.Concurrency,
	})
	registerWorkflows(w)
	registerActivities(w, h)
	if err := w.Start(); err != nil {
		return err
	}
	<-ctx.Done()
	w.Stop()
	return nil
}

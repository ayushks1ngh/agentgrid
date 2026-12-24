package temporal

import (
	"context"
	"errors"

	corewf "github.com/ayushks1ngh/npci/core/workflow"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/worker"
	wf "go.temporal.io/sdk/workflow"
)

func registerWorkflows(w worker.Registry) {
	w.RegisterWorkflowWithOptions(DisputeSLA, wf.RegisterOptions{Name: DisputeSLAName})
	w.RegisterWorkflowWithOptions(TxnRecovery, wf.RegisterOptions{Name: TxnRecoveryName})
	w.RegisterWorkflowWithOptions(RunJob, wf.RegisterOptions{Name: RunJobName})
}

// activities adapts the services' handlers to Temporal activities.
type activities struct{ h corewf.Handlers }

var errNoHandler = errors.New("temporal: this process has no handler for that activity")

func (a activities) escalate(ctx context.Context, id string) error {
	if a.h.EscalateDispute == nil {
		return errNoHandler
	}
	return a.h.EscalateDispute(ctx, id)
}

func (a activities) resume(ctx context.Context, id string) (ResumeResult, error) {
	if a.h.ResumeTxn == nil {
		return ResumeResult{}, errNoHandler
	}
	done, err := a.h.ResumeTxn(ctx, id)
	if err != nil {
		return ResumeResult{Done: done, Err: err.Error()}, nil // a result: the workflow decides when to retry
	}
	return ResumeResult{Done: done}, nil
}

func (a activities) giveUp(ctx context.Context, id, reason string) error {
	if a.h.GiveUpTxn == nil {
		return errNoHandler
	}
	return a.h.GiveUpTxn(ctx, id, reason)
}

func (a activities) job(ctx context.Context, name string) error {
	if a.h.Job == nil {
		return errNoHandler
	}
	return a.h.Job(ctx, name)
}

func registerActivities(w worker.Registry, h corewf.Handlers) {
	a := activities{h}
	w.RegisterActivityWithOptions(a.escalate, activity.RegisterOptions{Name: actEscalate})
	w.RegisterActivityWithOptions(a.resume, activity.RegisterOptions{Name: actResume})
	w.RegisterActivityWithOptions(a.giveUp, activity.RegisterOptions{Name: actGiveUp})
	w.RegisterActivityWithOptions(a.job, activity.RegisterOptions{Name: actJob})
}

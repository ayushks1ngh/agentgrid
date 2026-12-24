package temporal

import (
	"context"
	"fmt"
	"strconv"
	"time"

	corewf "github.com/ayushks1ngh/npci/core/workflow"
)

// FromEnv builds the workflow engine a service asked for, so the servers share
// one reading of the same settings:
//
//	WORKFLOW_ENGINE          local (default) or temporal
//	TEMPORAL_ADDRESS         host:port of the Temporal frontend (temporal only)
//	TEMPORAL_NAMESPACE       default "default"
//	TEMPORAL_TASK_QUEUE      the queue this service serves (defaultQueue if unset)
//	WORKFLOW_CONCURRENCY     recovery attempts or activities run at once (default 16)
//	TEMPORAL_CONNECT_TIMEOUT how long to wait for the server on a cold start (default 2m)
//
// It returns the engine and a function that releases it. getenv has the same
// shape as os.Getenv.
func FromEnv(ctx context.Context, getenv func(string) string, defaultQueue string, policy corewf.RecoveryPolicy) (corewf.Engine, func(), error) {
	or := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}
	concurrency := 16
	if v := getenv("WORKFLOW_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, nil, fmt.Errorf("WORKFLOW_CONCURRENCY must be a positive number, got %q", v)
		}
		concurrency = n
	}
	switch kind := or("WORKFLOW_ENGINE", "local"); kind {
	case "local":
		return corewf.NewLocal(policy, concurrency), func() {}, nil
	case "temporal":
		addr := getenv("TEMPORAL_ADDRESS")
		if addr == "" {
			return nil, nil, fmt.Errorf("WORKFLOW_ENGINE=temporal needs TEMPORAL_ADDRESS")
		}
		wait := 2 * time.Minute
		if v := getenv("TEMPORAL_CONNECT_TIMEOUT"); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				return nil, nil, fmt.Errorf("TEMPORAL_CONNECT_TIMEOUT: %w", err)
			}
			wait = d
		}
		e, err := New(ctx, Config{
			Address: addr, Namespace: or("TEMPORAL_NAMESPACE", "default"), TaskQueue: or("TEMPORAL_TASK_QUEUE", defaultQueue),
			Policy: policy, Concurrency: concurrency, ConnectTimeout: wait,
		})
		if err != nil {
			return nil, nil, err
		}
		return e, e.Close, nil
	default:
		return nil, nil, fmt.Errorf("WORKFLOW_ENGINE must be local or temporal, got %q", kind)
	}
}

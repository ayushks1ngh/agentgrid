package ops

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Commander runs a command and returns its combined output.
type Commander func(ctx context.Context, name string, args ...string) ([]byte, error)

func execCommander(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// Kubectl restarts a Deployment with `kubectl rollout restart` and waits for
// the rollout. It only ever runs those two subcommands, on a plain name in one
// namespace.
type Kubectl struct {
	Namespace string
	Context   string        // optional kube context
	Wait      time.Duration // how long to wait for the rollout (default 2m)
	Run       Commander     // default: exec
}

func (k Kubectl) args(more ...string) []string {
	var a []string
	if k.Context != "" {
		a = append(a, "--context", k.Context)
	}
	return append(append(a, "-n", k.Namespace), more...)
}

func (k Kubectl) Restart(ctx context.Context, workload string) (string, error) {
	if k.Namespace == "" {
		return "", errors.New("kubectl: no namespace configured")
	}
	if !workloadRe.MatchString(workload) {
		return "", errors.New("kubectl: not a plain workload name")
	}
	run := k.Run
	if run == nil {
		run = execCommander
	}
	wait := k.Wait
	if wait <= 0 {
		wait = 2 * time.Minute
	}
	target := "deployment/" + workload
	if out, err := run(ctx, "kubectl", k.args("rollout", "restart", target)...); err != nil {
		return "", fmt.Errorf("kubectl rollout restart %s: %v: %s", target, err, firstLine(out))
	}
	if out, err := run(ctx, "kubectl", k.args("rollout", "status", target, fmt.Sprintf("--timeout=%ds", int(wait.Seconds())))...); err != nil {
		return "", fmt.Errorf("the restart of %s did not finish: %v: %s", target, err, firstLine(out))
	}
	return workload + " restarted and rolled out", nil
}

func firstLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

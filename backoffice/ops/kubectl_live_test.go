package ops

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Needs a cluster: OPENUPI_TEST_KUBE_CONTEXT=k3d-something go test ./ops
// (use a throwaway cluster; it creates and deletes the namespace openupi-ops-test).
func TestKubectlRestartsARealDeployment(t *testing.T) {
	kctx := os.Getenv("OPENUPI_TEST_KUBE_CONTEXT")
	if kctx == "" {
		t.Skip("OPENUPI_TEST_KUBE_CONTEXT is not set")
	}
	const ns = "openupi-ops-test"
	kc := func(args ...string) (string, error) {
		out, err := exec.Command("kubectl", append([]string{"--context", kctx}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	kc("delete", "namespace", ns, "--ignore-not-found", "--wait=true")
	if out, err := kc("create", "namespace", ns); err != nil {
		t.Fatal(out, err)
	}
	t.Cleanup(func() { kc("delete", "namespace", ns, "--wait=false") })
	if out, err := kc("-n", ns, "create", "deployment", "web", "--image=busybox:1.36", "--", "sleep", "3600"); err != nil {
		t.Fatal(out, err)
	}
	if out, err := kc("-n", ns, "rollout", "status", "deployment/web", "--timeout=120s"); err != nil {
		t.Fatal(out, err)
	}
	before, _ := kc("-n", ns, "get", "pods", "-l", "app=web", "-o", "jsonpath={.items[0].metadata.name}")

	k := Kubectl{Namespace: ns, Context: kctx, Wait: 120 * time.Second}
	msg, err := k.Restart(context.Background(), "web")
	if err != nil || !strings.Contains(msg, "rolled out") {
		t.Fatalf("%q %v", msg, err)
	}
	// The old pod may still be terminating; what matters is that a new one exists.
	after, _ := kc("-n", ns, "get", "pods", "-l", "app=web", "-o", "jsonpath={.items[*].metadata.name}")
	fresh := false
	for _, n := range strings.Fields(after) {
		if n != before {
			fresh = true
		}
	}
	if before == "" || !fresh {
		t.Fatalf("no new pod: before %q, after %q", before, after)
	}
	// A deployment that does not exist is an error, not a silent success.
	if _, err := k.Restart(context.Background(), "does-not-exist"); err == nil {
		t.Fatal("restarting a missing deployment succeeded")
	}
}

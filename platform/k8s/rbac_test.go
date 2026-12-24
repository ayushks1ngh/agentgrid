package k8s

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func catalogueRestartable(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "config", "runbooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c struct{ Restartable []string }
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	sort.Strings(c.Restartable)
	return c.Restartable
}

func podSpec(o obj) obj {
	if o.s("kind") == "CronJob" {
		return mp(o.at("spec", "jobTemplate", "spec", "template", "spec"))
	}
	return mp(o.at("spec", "template", "spec"))
}

// Only the back office holds a Kubernetes API token, because only it restarts
// anything; every other pod says explicitly that it has none.
func TestOnlyTheBackOfficeHasAKubernetesAPIToken(t *testing.T) {
	objs := dev(t)
	n := 0
	for _, kindName := range []string{"Deployment", "StatefulSet", "CronJob"} {
		for _, o := range kind(objs, kindName) {
			n++
			name := o.s("metadata", "name")
			spec := podSpec(o)
			got, set := spec["automountServiceAccountToken"].(bool)
			if !set {
				t.Errorf("%s %s does not say whether it gets a service account token", kindName, name)
				continue
			}
			if name == "backoffice" {
				if !got || spec.s("serviceAccountName") != "backoffice" {
					t.Errorf("the back office needs its own service account and its token: %v %q", got, spec.s("serviceAccountName"))
				}
				continue
			}
			if got || spec.s("serviceAccountName") != "" {
				t.Errorf("%s %s gets a Kubernetes API token (%v, %q)", kindName, name, got, spec.s("serviceAccountName"))
			}
		}
	}
	if n < 12 {
		t.Fatalf("only %d pod templates found", n)
	}
	for _, sa := range kind(objs, "ServiceAccount") {
		if v, ok := sa["automountServiceAccountToken"].(bool); !ok || v {
			t.Errorf("service account %s should not mount a token by default", sa.s("metadata", "name"))
		}
	}
}

// What the back office may do to the cluster is get and patch the Deployments the
// runbook catalogue lists as restartable, in its own namespace, and nothing more.
func TestTheBackOfficeMayRestartExactlyTheWorkloadsTheCatalogueNames(t *testing.T) {
	objs := dev(t)
	for _, k := range []string{"ClusterRole", "ClusterRoleBinding"} {
		if len(kind(objs, k)) != 0 {
			t.Errorf("a %s is defined; cluster-wide permissions are not needed", k)
		}
	}
	roles := kind(objs, "Role")
	if len(roles) != 1 {
		t.Fatalf("%d roles", len(roles))
	}
	rules := list(roles[0].at("rules"))
	if len(rules) != 1 {
		t.Fatalf("the role has %d rules, want 1", len(rules))
	}
	r := mp(rules[0])
	strs := func(v any) []string {
		var out []string
		for _, x := range list(v) {
			out = append(out, x.(string))
		}
		sort.Strings(out)
		return out
	}
	if g, w := strings.Join(strs(r["apiGroups"]), ","), "apps"; g != w {
		t.Errorf("api groups %q", g)
	}
	if g := strings.Join(strs(r["resources"]), ","); g != "deployments" {
		t.Errorf("resources %q", g)
	}
	if g := strings.Join(strs(r["verbs"]), ","); g != "get,patch" {
		t.Errorf("verbs %q: restarting needs only get and patch", g)
	}
	names := strs(r["resourceNames"])
	if got, want := strings.Join(names, ","), strings.Join(catalogueRestartable(t), ","); got != want {
		t.Errorf("the role names %q but the catalogue lists %q as restartable", got, want)
	}
	apps := map[string]bool{}
	for _, w := range kind(objs, "Deployment") {
		if isApp(w) {
			apps[w.s("metadata", "name")] = true
		}
	}
	for _, n := range names {
		if !apps[n] {
			t.Errorf("%s is not an application Deployment, so it must not be restartable", n)
		}
	}
	bindings := kind(objs, "RoleBinding")
	if len(bindings) != 1 || bindings[0].s("roleRef", "name") != roles[0].s("metadata", "name") || bindings[0].s("roleRef", "kind") != "Role" {
		t.Fatalf("%+v", bindings)
	}
	subjects := list(bindings[0].at("subjects"))
	if len(subjects) != 1 || mp(subjects[0]).s("kind") != "ServiceAccount" || mp(subjects[0]).s("name") != "backoffice" {
		t.Fatalf("the binding names %v", subjects)
	}
}

func TestTheMonitorWatchesEveryWorkloadItMayBeAskedToRestartAndRestartsGoThroughTheAPI(t *testing.T) {
	objs := dev(t)
	var bo obj
	for _, w := range kind(objs, "Deployment") {
		if w.s("metadata", "name") == "backoffice" {
			bo = w
		}
	}
	c := containers(bo)[0]
	health := envFromContainer(c, "HEALTH_URLS")
	for _, name := range catalogueRestartable(t) {
		if !strings.Contains(health, name+"=https://"+name+":") {
			t.Errorf("no health check for %s, so no incident could ever name it", name)
		}
	}
	if envFromContainer(c, "RESTART_KUBE_API") != "in-cluster" || envFromContainer(c, "RUNBOOKS_PATH") != "/runbooks/runbooks.json" || envFromContainer(c, "MONITOR_INTERVAL") == "" {
		t.Error("the back office is not set up to monitor, load the runbooks and restart in-cluster")
	}
	if envFromContainer(c, "RESTART_KUBECTL_NAMESPACE") != "" {
		t.Error("the kubectl restarter needs a binary this image does not have")
	}
}

// RBAC cannot limit a patch to annotations, so an admission policy does: an update by the back office's
// service account that changes anything but the pod template's annotations is refused. A test pins that the
// policy exists, denies, applies to exactly the account the Role is bound to, and covers the pod spec.
func TestTheBackOfficeMayOnlyChangeAnnotationsOnTheDeploymentsItRestarts(t *testing.T) {
	objs := dev(t)
	var pol, bind obj
	for _, o := range objs {
		switch o.s("kind") {
		case "ValidatingAdmissionPolicy":
			pol = o
		case "ValidatingAdmissionPolicyBinding":
			bind = o
		}
	}
	if pol == nil || bind == nil {
		t.Fatal("the restart policy or its binding is not rendered")
	}
	if bind.s("spec", "policyName") != pol.s("metadata", "name") {
		t.Fatalf("the binding names %q, the policy is %q", bind.s("spec", "policyName"), pol.s("metadata", "name"))
	}
	if acts := fmt.Sprint(bind.at("spec", "validationActions")); acts != "[Deny]" {
		t.Fatalf("the binding must deny, not warn or audit: %s", acts)
	}
	if pol.s("spec", "failurePolicy") != "Fail" {
		t.Fatal("if the policy cannot be evaluated the update must fail, not pass")
	}
	// It binds the account the Role is bound to, in the namespace the Role is in.
	var sa string
	for _, rb := range kind(objs, "RoleBinding") {
		if rb.s("roleRef", "name") == "restart-workloads" {
			for _, sub := range list(rb.at("subjects")) {
				sa = "system:serviceaccount:openupi:" + mp(sub).s("name")
			}
		}
	}
	cond := fmt.Sprint(pol.at("spec", "matchConditions"))
	if sa == "" || !strings.Contains(cond, "'"+sa+"'") {
		t.Fatalf("the policy must apply to %q, the account the restart Role is bound to; conditions: %s", sa, cond)
	}
	rules := fmt.Sprint(pol.at("spec", "matchConstraints"))
	if !strings.Contains(rules, "deployments") || !strings.Contains(rules, "UPDATE") {
		t.Fatalf("the policy must cover updates to deployments: %s", rules)
	}
	expr := fmt.Sprint(pol.at("spec", "validations"))
	for _, must := range []string{"object.spec.template.spec == oldObject.spec.template.spec", "object.spec.replicas == oldObject.spec.replicas", "object.spec.selector == oldObject.spec.selector", "object.spec.strategy == oldObject.spec.strategy"} {
		if !strings.Contains(expr, must) {
			t.Errorf("the policy does not require %q", must)
		}
	}
	if strings.Contains(expr, "template.metadata.annotations") {
		t.Error("annotations must be left free: a rolling restart changes one")
	}
}

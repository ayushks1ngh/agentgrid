// Package k8s checks the rendered Kubernetes manifests against the rules this
// project depends on: what each cell owns, how workloads are locked down, which
// secrets may exist where, and which network paths are open. It renders with
// `kubectl kustomize` and skips when kubectl is not installed.
package k8s

import (
	"bytes"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type obj map[string]any

// asMap accepts both map types yaml.v3 can produce: it decodes nested mappings
// into the same named type as their parent, so a plain map[string]any assertion
// would quietly fail on every nested key.
func asMap(v any) (map[string]any, bool) {
	switch m := v.(type) {
	case obj:
		return map[string]any(m), true
	case map[string]any:
		return m, true
	}
	return nil, false
}

func (o obj) at(keys ...string) any {
	var cur any = map[string]any(o)
	for _, k := range keys {
		m, ok := asMap(cur)
		if !ok {
			return nil
		}
		cur = m[k]
	}
	return cur
}

func (o obj) s(keys ...string) string {
	s, _ := o.at(keys...).(string)
	return s
}

func list(v any) []any { l, _ := v.([]any); return l }
func mp(v any) obj {
	m, _ := asMap(v)
	return obj(m)
}

// render builds a kustomization and splits it into objects.
func render(t *testing.T, dir string) []obj {
	t.Helper()
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is not installed")
	}
	cmd := exec.Command("kubectl", "kustomize", "--load-restrictor=LoadRestrictionsNone", dir)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("kubectl kustomize %s: %v\n%s", dir, err, errb.String())
	}
	var objs []obj
	dec := yaml.NewDecoder(&out)
	for {
		var o obj
		if err := dec.Decode(&o); err != nil {
			break
		}
		if o != nil {
			objs = append(objs, o)
		}
	}
	if len(objs) == 0 {
		t.Fatalf("%s rendered nothing", dir)
	}
	return objs
}

func kind(objs []obj, k string) []obj {
	var out []obj
	for _, o := range objs {
		if o.s("kind") == k {
			out = append(out, o)
		}
	}
	return out
}

func workloads(objs []obj) []obj {
	return append(kind(objs, "Deployment"), kind(objs, "StatefulSet")...)
}

func containers(w obj) []obj {
	var out []obj
	for _, c := range list(w.at("spec", "template", "spec", "containers")) {
		out = append(out, mp(c))
	}
	return out
}

func isApp(w obj) bool {
	return w.s("metadata", "labels", "app.kubernetes.io/part-of") == "openupi-app"
}

func dev(t *testing.T) []obj { return render(t, "overlays/dev") }

func TestEveryContainerHasPinnedImagesResourcesAndProbes(t *testing.T) {
	for _, w := range workloads(dev(t)) {
		name := w.s("metadata", "name")
		for _, c := range containers(w) {
			img := c.s("image")
			if !strings.Contains(img, ":") || strings.HasSuffix(img, ":latest") {
				t.Errorf("%s: image %q must carry an explicit tag other than latest", name, img)
			}
			for _, r := range []string{"requests", "limits"} {
				for _, k := range []string{"cpu", "memory"} {
					if c.s("resources", r, k) == "" {
						t.Errorf("%s: resources.%s.%s is not set", name, r, k)
					}
				}
			}
			if c.at("readinessProbe") == nil || c.at("livenessProbe") == nil {
				t.Errorf("%s: needs a readiness and a liveness probe", name)
			}
		}
	}
}

func TestApplicationWorkloadsAreLockedDown(t *testing.T) {
	found := 0
	for _, w := range workloads(dev(t)) {
		if !isApp(w) {
			continue
		}
		found++
		name := w.s("metadata", "name")
		pod := obj(mp(w.at("spec", "template", "spec", "securityContext")))
		if pod["runAsNonRoot"] != true {
			t.Errorf("%s: pod must set runAsNonRoot", name)
		}
		if pod.s("seccompProfile", "type") != "RuntimeDefault" {
			t.Errorf("%s: pod must use the RuntimeDefault seccomp profile", name)
		}
		for _, c := range containers(w) {
			sc := obj(mp(c.at("securityContext")))
			if sc["allowPrivilegeEscalation"] != false {
				t.Errorf("%s: allowPrivilegeEscalation must be false", name)
			}
			if sc["readOnlyRootFilesystem"] != true {
				t.Errorf("%s: root filesystem must be read-only (writable state belongs on a mounted volume)", name)
			}
			drop := list(sc.at("capabilities", "drop"))
			if len(drop) != 1 || drop[0] != "ALL" {
				t.Errorf("%s: must drop ALL capabilities", name)
			}
		}
	}
	if found < 6 {
		t.Fatalf("only %d application workloads found; the label rule may have broken", found)
	}
}

var sensitiveName = regexp.MustCompile(`(?i)(token|password|secret|pin|postgres_url)`)

func TestNoSecretValueIsWrittenInAWorkload(t *testing.T) {
	for _, w := range workloads(dev(t)) {
		for _, c := range containers(w) {
			for _, e := range list(c.at("env")) {
				env := mp(e)
				name := env.s("name")
				if !sensitiveName.MatchString(name) {
					continue
				}
				if env.at("valueFrom", "secretKeyRef") == nil {
					t.Errorf("%s: %s must come from a secret, not a literal value", w.s("metadata", "name"), name)
				}
			}
		}
	}
}

func TestSecretsExistOnlyInTheOverlayNeverInTheBaseOrACell(t *testing.T) {
	for _, dir := range []string{"base", "cells/cell-1", "cells/cell-2", "cell"} {
		if s := kind(render(t, dir), "Secret"); len(s) != 0 {
			t.Errorf("%s defines %d Secret objects; secrets belong to the overlay that supplies them", dir, len(s))
		}
	}
	if s := kind(dev(t), "Secret"); len(s) == 0 {
		t.Error("the dev overlay supplies no secrets, so nothing could start")
	}
}

// Every secret a workload refers to must exist in the rendered set.
func TestEveryReferencedSecretAndConfigMapExists(t *testing.T) {
	objs := dev(t)
	have := map[string]bool{}
	for _, k := range []string{"Secret", "ConfigMap", "PersistentVolumeClaim"} {
		for _, o := range kind(objs, k) {
			have[k+"/"+o.s("metadata", "name")] = true
		}
	}
	for _, w := range workloads(objs) {
		name := w.s("metadata", "name")
		for _, c := range containers(w) {
			for _, e := range list(c.at("env")) {
				// A reference marked optional may name something an operator adds later.
				if ref := mp(mp(mp(e).at("valueFrom")).at("secretKeyRef")); ref != nil && ref.at("optional") != true && !have["Secret/"+ref.s("name")] {
					t.Errorf("%s refers to secret %q which is not rendered", name, ref.s("name"))
				}
			}
		}
		for _, v := range list(w.at("spec", "template", "spec", "volumes")) {
			vol := mp(v)
			if n := vol.s("configMap", "name"); n != "" && vol.at("configMap", "optional") != true && !have["ConfigMap/"+n] {
				t.Errorf("%s mounts ConfigMap %q which is not rendered", name, n)
			}
			if n := vol.s("persistentVolumeClaim", "claimName"); n != "" && !have["PersistentVolumeClaim/"+n] {
				t.Errorf("%s mounts claim %q which is not rendered", name, n)
			}
		}
	}
}

func envOf(w obj, name string) (val, secret string) {
	for _, c := range containers(w) {
		for _, e := range list(c.at("env")) {
			env := mp(e)
			if env.s("name") == name {
				return env.s("value"), env.s("valueFrom", "secretKeyRef", "name")
			}
		}
	}
	return "", ""
}

// A cell owns its database (ADR-004): no two cells may share one, and each must
// know its own cell number. The audit chain lives in that database, so the cell
// owns its audit chain too.
func TestEachCellOwnsItsDatabaseAndNumber(t *testing.T) {
	var switches []obj
	for _, w := range kind(dev(t), "Deployment") {
		if w.s("metadata", "labels", "openupi/role") == "switch" {
			switches = append(switches, w)
		}
	}
	if len(switches) < 2 {
		t.Fatalf("expected at least two cells, found %d", len(switches))
	}
	seen := map[string]string{}
	for _, w := range switches {
		name := w.s("metadata", "name")
		cell, _ := envOf(w, "SWITCH_CELL")
		_, dbSecret := envOf(w, "POSTGRES_URL")
		if cell == "" || cell == "0" {
			t.Errorf("%s has no cell number", name)
		}
		for what, v := range map[string]string{"cell number": cell, "database secret": dbSecret} {
			key := what + "=" + v
			if other, dup := seen[key]; dup {
				t.Errorf("%s and %s share the same %s (%s)", name, other, what, v)
			}
			seen[key] = name
		}
	}
}

// The router must reach exactly the cells that exist, and the PSP must spread
// over exactly those cells, or payments for a cell would have nowhere to go.
func TestRouterAndPSPNameExactlyTheCellsThatExist(t *testing.T) {
	objs := dev(t)
	var cells []string
	svc := map[string]bool{}
	for _, s := range kind(objs, "Service") {
		svc[s.s("metadata", "name")] = true
	}
	for _, w := range kind(objs, "Deployment") {
		if w.s("metadata", "labels", "openupi/role") == "switch" {
			c, _ := envOf(w, "SWITCH_CELL")
			cells = append(cells, c)
			if !svc["switch-"+c] {
				t.Errorf("cell %s has no Service switch-%s for the router to reach", c, c)
			}
		}
	}
	sort.Strings(cells)
	for _, w := range kind(objs, "Deployment") {
		switch w.s("metadata", "name") {
		case "cellrouter":
			v, _ := envOf(w, "CELLS")
			var got []string
			for _, kv := range strings.Split(v, ",") {
				n, url, _ := strings.Cut(kv, "=")
				got = append(got, n)
				if url != "https://switch-"+n+":8080" {
					t.Errorf("router sends cell %s to %q", n, url)
				}
			}
			sort.Strings(got)
			if strings.Join(got, ",") != strings.Join(cells, ",") {
				t.Errorf("router serves cells %v but the cells are %v", got, cells)
			}
		case "psp-alpha":
			v, _ := envOf(w, "SWITCH_CELLS")
			got := strings.Split(v, ",")
			sort.Strings(got)
			if strings.Join(got, ",") != strings.Join(cells, ",") {
				t.Errorf("the PSP spreads over cells %v but the cells are %v", got, cells)
			}
			if u, _ := envOf(w, "SWITCH_URL"); u != "https://cellrouter:8080" {
				t.Errorf("the PSP must talk to the router, not a cell: %q", u)
			}
		}
	}
}

// Workloads that keep state in memory must stay at one replica; raising it must
// be a decision, so it fails here. A switch is the exception: it may, and does,
// run several replicas, but only because its audit chain, risk counters and
// outbox are in the cell's database (see TestSwitchReplicasShareAllTheirState).
// The PSP is the other: a lease lets one of its pods act at a time (ADR-109).
func TestOnlyStatelessWorkloadsRunMoreThanOneReplica(t *testing.T) {
	for _, w := range workloads(dev(t)) {
		n, _ := w.at("spec", "replicas").(int)
		if w.s("metadata", "labels", "openupi/role") == "switch" {
			if n < 2 {
				t.Errorf("%s runs %d replicas; a cell's switch should run at least two so one can be lost", w.s("metadata", "name"), n)
			}
			continue
		}
		if w.s("metadata", "labels", "openupi/role") == "psp" { // one leads, one waits; see TestThePSPHasItsOwnDatabaseAndOneLeader
			if n != 2 {
				t.Errorf("%s runs %d replicas, want 2", w.s("metadata", "name"), n)
			}
			continue
		}
		if n != 1 {
			t.Errorf("%s runs %d replicas, but it keeps state in memory; see platform/k8s/base/kustomization.yaml before changing that", w.s("metadata", "name"), n)
		}
	}
}

// A switch may run several replicas only if nothing it needs to share lives in
// the pod: the audit chain and the risk counters are in the database, and it
// mounts no persistent volume that two replicas would fight over.
func TestSwitchReplicasShareAllTheirState(t *testing.T) {
	objs := dev(t)
	pdb := map[string]bool{}
	for _, p := range kind(objs, "PodDisruptionBudget") {
		pdb[p.s("metadata", "name")] = true
	}
	n := 0
	for _, w := range kind(objs, "Deployment") {
		if w.s("metadata", "labels", "openupi/role") != "switch" {
			continue
		}
		n++
		name := w.s("metadata", "name")
		if v, _ := envOf(w, "AUDIT_STORE"); v != "postgres" {
			t.Errorf("%s: AUDIT_STORE is %q; replicas would each write their own audit chain", name, v)
		}
		if v, _ := envOf(w, "AUDIT_PATH"); v != "" {
			t.Errorf("%s: AUDIT_PATH is set; a file chain on a pod volume is single-writer", name)
		}
		if v, _ := envOf(w, "RISK_COUNTER"); v != "postgres" {
			t.Errorf("%s: RISK_COUNTER is %q; replicas would each count only their share of a payer's attempts", name, v)
		}
		for _, v := range list(w.at("spec", "template", "spec", "volumes")) {
			if c := mp(v).s("persistentVolumeClaim", "claimName"); c != "" {
				t.Errorf("%s mounts the persistent volume %q; replicas must hold no local state", name, c)
			}
		}
		if w.s("spec", "strategy", "type") != "RollingUpdate" {
			t.Errorf("%s: should roll updates so the cell stays up (strategy %q)", name, w.s("spec", "strategy", "type"))
		}
		if !pdb[name] {
			t.Errorf("%s has no PodDisruptionBudget", name)
		}
	}
	if n < 2 {
		t.Fatalf("found %d switches", n)
	}
}

func TestEverySelectorMatchesAWorkloadAndDefaultDenyExists(t *testing.T) {
	objs := dev(t)
	labels := []map[string]any{}
	for _, w := range workloads(objs) {
		labels = append(labels, mp(w.at("spec", "template", "metadata", "labels")))
	}
	matches := func(sel obj) bool {
		for _, l := range labels {
			ok := true
			for k, v := range sel {
				if l[k] != v {
					ok = false
				}
			}
			if ok {
				return true
			}
		}
		return false
	}
	for _, s := range kind(objs, "Service") {
		if sel := mp(s.at("spec", "selector")); !matches(sel) {
			t.Errorf("Service %s selects pods that do not exist: %v", s.s("metadata", "name"), sel)
		}
	}
	deny := false
	for _, p := range kind(objs, "NetworkPolicy") {
		if ps := mp(p.at("spec", "podSelector")); len(ps) == 0 && p.at("spec", "ingress") == nil {
			deny = true
		}
	}
	if !deny {
		t.Error("no default-deny ingress policy")
	}
}

func hasPolicyType(p obj, t string) bool {
	for _, x := range list(p.at("spec", "policyTypes")) {
		if x == t {
			return true
		}
	}
	return false
}

// Nothing is open to every pod: the PSP and the console are reachable from the
// ingress controller (and the PSP from the switches and back office that call
// it), and every other workload only from named peers.
func TestNothingIsOpenToEveryone(t *testing.T) {
	for _, p := range kind(dev(t), "NetworkPolicy") {
		for _, r := range list(p.at("spec", "ingress")) {
			from := list(mp(r).at("from"))
			if len(from) == 0 {
				t.Errorf("%s: an ingress rule with no source opens the pod to everyone", p.s("metadata", "name"))
			}
			for _, f := range from {
				if mp(f).at("ipBlock") != nil {
					t.Errorf("%s: ingress from an ip block", p.s("metadata", "name"))
				}
			}
		}
	}
}

func TestEntryPointsAreReachableOnlyThroughTheIngressController(t *testing.T) {
	objs := dev(t)
	want := map[string][]string{ // role -> pod roles besides the ingress controller that may call it
		"psp":        {"backoffice", "psp", "switch"},
		"backoffice": {"agent"}, // the agent tool server reads the console and submits proposals
	}
	got := map[string][]string{}
	viaIngress := map[string]bool{}
	for _, p := range kind(objs, "NetworkPolicy") {
		role := p.s("spec", "podSelector", "matchLabels", "openupi/role")
		if _, ok := want[role]; !ok || !hasPolicyType(p, "Ingress") {
			continue
		}
		for _, r := range list(p.at("spec", "ingress")) {
			for _, f := range list(mp(r).at("from")) {
				if ns := mp(f).at("namespaceSelector"); ns != nil {
					viaIngress[role] = true
					if mp(ns).at("matchExpressions") == nil && mp(ns).at("matchLabels") == nil {
						t.Errorf("%s: an empty namespace selector admits every namespace", role)
					}
					continue
				}
				got[role] = append(got[role], mp(f).s("podSelector", "matchLabels", "openupi/role"))
			}
		}
	}
	for role, peers := range want {
		sort.Strings(got[role])
		if !viaIngress[role] || strings.Join(got[role], ",") != strings.Join(peers, ",") {
			t.Errorf("%s: via ingress controller %v, other callers %v; want true and %v", role, viaIngress[role], got[role], peers)
		}
	}
}

func TestEverythingIsInTheOpenupiNamespace(t *testing.T) {
	for _, o := range dev(t) {
		if o.s("kind") == "Namespace" {
			continue
		}
		if ns := o.s("metadata", "namespace"); ns != "openupi" {
			t.Errorf("%s/%s is in namespace %q", o.s("kind"), o.s("metadata", "name"), ns)
		}
	}
}

// Every service that asks for the Temporal engine must name a Service that
// exists, and every switch gets its own task queue (the default is derived from
// its cell, because recovery needs that cell's database), so no two cells share
// a queue by accident.
func TestServicesThatUseTemporalPointAtARealServerAndNoCellsShareAQueue(t *testing.T) {
	objs := dev(t)
	svc := map[string]bool{}
	for _, s := range kind(objs, "Service") {
		svc[s.s("metadata", "name")] = true
	}
	users, queues := 0, map[string]string{}
	for _, w := range kind(objs, "Deployment") {
		name := w.s("metadata", "name")
		if v, _ := envOf(w, "WORKFLOW_ENGINE"); v != "temporal" {
			continue
		}
		users++
		addr, _ := envOf(w, "TEMPORAL_ADDRESS")
		host, _, _ := strings.Cut(addr, ":")
		if !svc[host] {
			t.Errorf("%s: TEMPORAL_ADDRESS %q names no Service", name, addr)
		}
		q, _ := envOf(w, "TEMPORAL_TASK_QUEUE")
		if q == "" && w.s("metadata", "labels", "openupi/role") == "switch" {
			c, _ := envOf(w, "SWITCH_CELL")
			q = "openupi-switch-" + c // the default the server derives
		}
		if q != "" {
			if other, dup := queues[q]; dup && other != w.s("metadata", "labels", "openupi/cell") {
				t.Errorf("%s shares the task queue %q with cell %s", name, q, other)
			}
			queues[q] = w.s("metadata", "labels", "openupi/cell")
		}
	}
	if users < 3 {
		t.Fatalf("only %d services use Temporal; the switches and the back office should", users)
	}
}

func TestOnlyTheSwitchesAndTheBackOfficeCanReachTemporal(t *testing.T) {
	objs := dev(t)
	found := false
	for _, p := range kind(objs, "NetworkPolicy") {
		if p.s("spec", "podSelector", "matchLabels", "openupi/role") != "workflow" || !hasPolicyType(p, "Ingress") {
			continue
		}
		found = true
		roles := map[string]bool{}
		for _, r := range list(p.at("spec", "ingress")) {
			from := list(mp(r).at("from"))
			if len(from) == 0 {
				t.Error("an ingress rule with no source opens Temporal to everyone")
			}
			for _, f := range from {
				if role := mp(f).s("podSelector", "matchLabels", "openupi/role"); role != "workflow" { // the server reaching itself
					roles[role] = true
				}
			}
		}
		if len(roles) != 2 || !roles["switch"] || !roles["backoffice"] {
			t.Errorf("Temporal admits %v; want exactly the switches and the back office", roles)
		}
	}
	if !found {
		t.Error("no NetworkPolicy selects the Temporal server")
	}
}

func TestTheTemporalServerIsPinnedAndKeepsItsDataOnAVolume(t *testing.T) {
	for _, w := range kind(dev(t), "StatefulSet") {
		if w.s("metadata", "name") != "temporal" {
			continue
		}
		c := containers(w)[0]
		if !strings.HasPrefix(c.s("image"), "temporalio/temporal:1.") {
			t.Errorf("image %q is not a pinned release", c.s("image"))
		}
		if len(list(w.at("spec", "volumeClaimTemplates"))) != 1 {
			t.Error("the dev server's file database must live on a volume or a restart loses every timer")
		}
		return
	}
	t.Fatal("no Temporal StatefulSet")
}

// A service waits up to two minutes for its database or Temporal before it
// listens. If the startup probe is shorter than that wait, Kubernetes kills it
// for being unhealthy while it is only waiting, which showed up as pods dying
// at exactly 60 seconds on a first deploy.
func TestApplicationStartupProbesOutlastTheServicesOwnWaitForItsDependencies(t *testing.T) {
	const wait = 120 // seconds: DB_CONNECT_TIMEOUT and TEMPORAL_CONNECT_TIMEOUT default to 2 minutes
	checked := 0
	for _, w := range workloads(dev(t)) {
		if !isApp(w) {
			continue
		}
		// The agent tool server does not wait for a database or Temporal; it starts at once.
		if w.s("metadata", "labels", "openupi/role") == "agent" {
			continue
		}
		for _, c := range containers(w) {
			sp := mp(c.at("startupProbe"))
			if len(sp) == 0 {
				t.Errorf("%s has no startup probe", w.s("metadata", "name"))
				continue
			}
			period, _ := sp.at("periodSeconds").(int)
			fails, _ := sp.at("failureThreshold").(int)
			if period*fails < wait+30 {
				t.Errorf("%s: startup probe allows %ds, less than the %ds the service itself waits for its dependencies", w.s("metadata", "name"), period*fails, wait)
			}
			checked++
		}
	}
	if checked < 6 {
		t.Fatalf("only %d application containers checked", checked)
	}
}

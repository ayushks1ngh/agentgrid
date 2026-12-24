package k8s

import (
	"strings"
	"testing"
)

// The agent tool server may read the console and submit proposals, and nothing
// else (ADR-007, ADR-026): it must have no path to the payment path or to any
// data store, and nothing in the cluster calls it.
func TestTheAgentServerReachesOnlyTheConsoleAndNothingReachesIt(t *testing.T) {
	objs := dev(t)
	policies := kind(objs, "NetworkPolicy")
	by := map[string]podKind{}
	for _, k := range podKinds(objs) {
		by[k.name] = k
	}
	if _, ok := by["agentd"]; !ok {
		t.Fatal("agentd is not rendered")
	}
	can := func(from, to string, port int) bool {
		return egressAllows(policies, by[from], by[to], port) && ingressAllows(policies, by[from], by[to], port)
	}
	for _, c := range []struct {
		from, to string
		port     int
		want     bool
	}{
		{"agentd", "backoffice", 8090, true},
		{"agentd", "switch-1", 8080, false},
		{"agentd", "cellrouter", 8080, false},
		{"agentd", "bank-a", 8081, false},
		{"agentd", "psp-alpha", 9000, false},
		{"agentd", "postgres-1", 5432, false},
		{"agentd", "postgres-backoffice", 5432, false},
		{"agentd", "redpanda", 9092, false},
		{"backoffice", "agentd", 8095, false},
		{"switch-1", "agentd", 8095, false},
		{"psp-alpha", "agentd", 8095, false},
		{"bank-a", "agentd", 8095, false},
	} {
		if got := can(c.from, c.to, c.port); got != c.want {
			t.Errorf("%s -> %s:%d allowed=%v, want %v", c.from, c.to, c.port, got, c.want)
		}
	}
}

// The two ends of each console credential must name the same secret and key, or
// the agent server starts but is refused by the console.
func TestTheAgentAndTheConsoleShareTheirCredentialsAndThePolicyAndKillSwitchAreWired(t *testing.T) {
	objs := dev(t)
	var agent, office obj
	for _, w := range workloads(objs) {
		switch w.s("metadata", "name") {
		case "agentd":
			agent = w
		case "backoffice":
			office = w
		}
	}
	if agent == nil || office == nil {
		t.Fatal("agentd or backoffice missing")
	}
	ref := func(w obj, env string) string {
		for _, c := range containers(w) {
			for _, e := range list(c.at("env")) {
				if x := mp(e); x.s("name") == env {
					r := mp(x.at("valueFrom", "secretKeyRef"))
					return r.s("name") + "/" + r.s("key")
				}
			}
		}
		return ""
	}
	for _, env := range []string{"ADMIN_READ_TOKEN", "ADMIN_PROPOSE_TOKEN"} {
		a, b := ref(agent, env), ref(office, env)
		if a == "" || a != b || strings.HasPrefix(a, "/") {
			t.Errorf("%s: agentd uses %q, backoffice uses %q", env, a, b)
		}
	}
	if v, _ := envOf(agent, "CONSOLE_URL"); v != "http://backoffice:8090" {
		t.Errorf("CONSOLE_URL = %q", v)
	}
	// The policy file and the kill file are in volumes mounted where the env says.
	mounts := map[string]string{}
	for _, c := range containers(agent) {
		for _, m := range list(c.at("volumeMounts")) {
			mounts[mp(m).s("mountPath")] = mp(m).s("name")
		}
	}
	for env, want := range map[string]string{"AGENT_POLICY_PATH": "agent-policy", "AGENT_KILL_FILE": "agent-kill"} {
		path, _ := envOf(agent, env)
		dir := path[:strings.LastIndex(path, "/")]
		vol := mounts[dir]
		found := false
		for _, v := range list(agent.at("spec", "template", "spec", "volumes")) {
			if mp(v).s("name") == vol && mp(v).s("configMap", "name") == want {
				found = true
			}
		}
		if vol == "" || !found {
			t.Errorf("%s=%s is not inside a mounted ConfigMap %q", env, path, want)
		}
	}
}

// With no model key the tool server must still run, and the agents' triage must be off
// until someone turns it on; shipping a key, or a switched-on triage, in a manifest is wrong.
func TestTheAgentServerShipsWithoutAModelKeyOrTriageOn(t *testing.T) {
	for _, w := range workloads(dev(t)) {
		if w.s("metadata", "name") != "agentd" {
			continue
		}
		if v, _ := envOf(w, "AGENT_TRIAGE_INTERVAL"); v != "" {
			t.Errorf("AGENT_TRIAGE_INTERVAL is %q; it must ship off", v)
		}
		for _, c := range containers(w) {
			for _, e := range list(c.at("env")) {
				x := mp(e)
				if x.s("name") == "ANTHROPIC_API_KEY" {
					r := mp(x.at("valueFrom", "secretKeyRef"))
					if x.s("value") != "" || r.at("optional") != true {
						t.Errorf("ANTHROPIC_API_KEY must come from an optional secret, got %+v", x)
					}
				}
			}
		}
		return
	}
	t.Fatal("agentd is not rendered")
}

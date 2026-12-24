package k8s

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// podKind is one kind of pod as the cluster will label it, with the ports it serves.
type podKind struct {
	name   string
	labels map[string]string
	ports  []int
}

func (k podKind) matches(sel obj) bool {
	if len(sel) == 0 {
		return true
	}
	for key, v := range sel {
		if k.labels[key] != fmt.Sprint(v) {
			return false
		}
	}
	return true
}

func strLabels(v any) map[string]string {
	out := map[string]string{}
	for k, x := range mp(v) {
		out[k] = fmt.Sprint(x)
	}
	return out
}

// podKinds lists every pod the overlay creates: workloads and CronJob pods.
func podKinds(objs []obj) []podKind {
	var out []podKind
	add := func(o obj, labels, spec any) {
		k := podKind{name: o.s("metadata", "name"), labels: strLabels(labels)}
		for _, c := range list(mp(spec).at("containers")) {
			for _, p := range list(mp(c).at("ports")) {
				if n, ok := mp(p)["containerPort"].(int); ok {
					k.ports = append(k.ports, n)
				}
			}
		}
		out = append(out, k)
	}
	for _, w := range workloads(objs) {
		add(w, w.at("spec", "template", "metadata", "labels"), w.at("spec", "template", "spec"))
	}
	for _, c := range kind(objs, "CronJob") {
		add(c, c.at("spec", "jobTemplate", "spec", "template", "metadata", "labels"), c.at("spec", "jobTemplate", "spec", "template", "spec"))
	}
	return out
}

func ruleAllowsPort(rule obj, port int) bool {
	for _, p := range list(rule.at("ports")) {
		if n, ok := mp(p)["port"].(int); ok && n == port {
			return true
		}
	}
	return false
}

// egressAllows and ingressAllows evaluate the rendered policies for one
// (source, destination, port), looking only at pod selectors: namespace
// selectors describe callers outside the namespace and DNS.
func egressAllows(policies []obj, src, dst podKind, port int) bool {
	for _, p := range policies {
		if !hasPolicyType(p, "Egress") || !src.matches(mp(p.at("spec", "podSelector", "matchLabels"))) || p.at("spec", "podSelector", "matchLabels") == nil {
			continue
		}
		for _, r := range list(p.at("spec", "egress")) {
			for _, to := range list(mp(r).at("to")) {
				sel := mp(to).at("podSelector", "matchLabels")
				if mp(to).at("namespaceSelector") == nil && sel != nil && dst.matches(mp(sel)) && ruleAllowsPort(mp(r), port) {
					return true
				}
			}
		}
	}
	return false
}

func ingressAllows(policies []obj, src, dst podKind, port int) bool {
	for _, p := range policies {
		if !hasPolicyType(p, "Ingress") || p.at("spec", "podSelector", "matchLabels") == nil || !dst.matches(mp(p.at("spec", "podSelector", "matchLabels"))) {
			continue
		}
		for _, r := range list(p.at("spec", "ingress")) {
			for _, from := range list(mp(r).at("from")) {
				sel := mp(from).at("podSelector", "matchLabels")
				if mp(from).at("namespaceSelector") == nil && sel != nil && src.matches(mp(sel)) && ruleAllowsPort(mp(r), port) {
					return true
				}
			}
		}
	}
	return false
}

func TestEgressIsDeniedByDefaultAndNeverLeavesTheNamespaceExceptForDNS(t *testing.T) {
	policies := kind(dev(t), "NetworkPolicy")
	deny := false
	for _, p := range policies {
		if !hasPolicyType(p, "Egress") {
			continue
		}
		if len(mp(p.at("spec", "podSelector"))) == 0 && p.at("spec", "egress") == nil {
			deny = true
		}
		for _, r := range list(p.at("spec", "egress")) {
			to := list(mp(r).at("to"))
			if len(to) == 0 {
				t.Errorf("%s: an egress rule with no destination opens the internet", p.s("metadata", "name"))
			}
			for _, d := range to {
				if mp(d).at("ipBlock") != nil {
					t.Errorf("%s: egress to an ip block", p.s("metadata", "name"))
				}
				if mp(d).at("namespaceSelector") != nil && mp(d).s("namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") != "kube-system" {
					t.Errorf("%s: egress to a namespace other than kube-system (DNS)", p.s("metadata", "name"))
				}
			}
		}
	}
	if !deny {
		t.Error("no default-deny egress policy")
	}
}

// Every path must be open at both ends or closed: an egress rule with no
// matching ingress rule is dead, and an ingress rule with no egress rule would
// be blocked from the other side. Checked over every pair of pods and every
// port the destination serves.
func TestEgressAndIngressPoliciesAgree(t *testing.T) {
	objs := dev(t)
	policies := kind(objs, "NetworkPolicy")
	kinds := podKinds(objs)
	paths := 0
	for _, src := range kinds {
		for _, dst := range kinds {
			for _, port := range dst.ports {
				e, i := egressAllows(policies, src, dst, port), ingressAllows(policies, src, dst, port)
				if e {
					paths++
				}
				if e != i {
					t.Errorf("%s -> %s:%d: egress allows %v, ingress allows %v", src.name, dst.name, port, e, i)
				}
			}
		}
	}
	if paths < 15 {
		t.Errorf("only %d allowed paths found; the policies or this test are not reading what they should", paths)
	}
}

func TestOnlyWhatMustTalkCanTalk(t *testing.T) {
	objs := dev(t)
	policies := kind(objs, "NetworkPolicy")
	by := map[string]podKind{}
	for _, k := range podKinds(objs) {
		by[k.name] = k
	}
	can := func(from, to string, port int) bool {
		return egressAllows(policies, by[from], by[to], port) && ingressAllows(policies, by[from], by[to], port)
	}
	for _, c := range []struct {
		from, to string
		port     int
		want     bool
	}{
		{"psp-alpha", "cellrouter", 8080, true},
		{"psp-alpha", "switch-1", 8080, false}, // only through the router
		{"psp-alpha", "postgres-1", 5432, false},
		{"psp-alpha", "postgres-psp", 5432, true},
		{"psp-alpha", "postgres-backoffice", 5432, false}, // the people-facing service never reaches the back office's data
		{"backoffice", "postgres-psp", 5432, false},
		{"switch-1", "postgres-psp", 5432, false},
		{"backup-psp", "postgres-psp", 5432, true},
		{"backup-psp", "postgres-backoffice", 5432, false},
		{"backup-backoffice", "postgres-psp", 5432, false},
		{"cellrouter", "switch-2", 8080, true},
		{"switch-1", "bank-a", 8081, true},
		{"switch-1", "postgres-1", 5432, true},
		{"switch-1", "postgres-2", 5432, false}, // a cell reaches only its own database
		{"switch-2", "postgres-1", 5432, false},
		{"switch-1", "postgres-backoffice", 5432, false},
		{"backoffice", "postgres-backoffice", 5432, true},
		{"backoffice", "postgres-1", 5432, false},
		{"bank-a", "bank-b", 8081, false},
		{"bank-a", "switch-1", 8080, false}, // a bank never calls the switch
		{"bank-a", "redpanda", 9092, false},
		{"backup-1", "postgres-1", 5432, true},
		{"backup-1", "postgres-2", 5432, false},
		{"backup-1", "postgres-backoffice", 5432, false},
		{"backup-backoffice", "postgres-backoffice", 5432, true},
		{"backup-backoffice", "postgres-1", 5432, false},
		{"backup-2", "switch-2", 8080, false},
	} {
		if got := can(c.from, c.to, c.port); got != c.want {
			t.Errorf("%s -> %s:%d allowed=%v, want %v", c.from, c.to, c.port, got, c.want)
		}
	}
}

func TestTheIngressTerminatesTLSForBothEntryPointsAndNoCertificateIsInTheRepository(t *testing.T) {
	objs := dev(t)
	ings := kind(objs, "Ingress")
	if len(ings) != 1 {
		t.Fatalf("want one Ingress, got %d", len(ings))
	}
	ing := ings[0]
	if ing.s("spec", "ingressClassName") == "" {
		t.Error("the dev overlay must name an ingress class")
	}
	secret := ""
	tlsHosts := map[string]bool{}
	for _, e := range list(ing.at("spec", "tls")) {
		secret = mp(e).s("secretName")
		for _, h := range list(mp(e).at("hosts")) {
			tlsHosts[fmt.Sprint(h)] = true
		}
	}
	if secret != "entry-tls" {
		t.Errorf("TLS secret %q, want entry-tls", secret)
	}
	services := map[string]map[int]bool{}
	for _, s := range kind(objs, "Service") {
		name := s.s("metadata", "name")
		services[name] = map[int]bool{}
		for _, p := range list(s.at("spec", "ports")) {
			if n, ok := mp(p)["port"].(int); ok {
				services[name][n] = true
			}
		}
	}
	backends := map[string]bool{}
	for _, r := range list(ing.at("spec", "rules")) {
		host := mp(r).s("host")
		if !tlsHosts[host] {
			t.Errorf("host %q is routed but not covered by the TLS block", host)
		}
		for _, p := range list(mp(r).at("http", "paths")) {
			svc := mp(p).s("backend", "service", "name")
			port, _ := mp(p).at("backend", "service", "port", "number").(int)
			if !services[svc][port] {
				t.Errorf("host %s routes to %s:%d, which is not a Service port", host, svc, port)
			}
			backends[svc] = true
		}
	}
	if !backends["psp-alpha"] || !backends["backoffice"] || len(backends) != 2 {
		t.Errorf("the ingress should expose exactly the PSP and the console, got %v", backends)
	}
	for _, s := range kind(objs, "Secret") {
		name := s.s("metadata", "name")
		data := mp(s.at("data"))
		if name == "entry-tls" || data["tls.key"] != nil || mp(s.at("stringData"))["tls.key"] != nil || s.s("type") == "kubernetes.io/tls" {
			t.Errorf("a TLS secret (%s) is rendered from the repository; the certificate must come from outside", name)
		}
	}
}

func TestEveryDatabaseHasABackupThatReadsItsOwnSecretAndIsLockedDown(t *testing.T) {
	objs := dev(t)
	// database StatefulSet -> the secret its clients use
	dbSecret := map[string]string{"postgres-1": "db-url-1", "postgres-2": "db-url-2", "postgres-backoffice": "db-url-backoffice", "postgres-psp": "db-url-psp"}
	backupFor := map[string]string{"postgres-1": "backup-1", "postgres-2": "backup-2", "postgres-backoffice": "backup-backoffice", "postgres-psp": "backup-psp"}
	claims := map[string]bool{}
	for _, c := range kind(objs, "PersistentVolumeClaim") {
		claims[c.s("metadata", "name")] = true
	}
	cron := map[string]obj{}
	for _, c := range kind(objs, "CronJob") {
		cron[c.s("metadata", "name")] = c
	}
	usedClaims := map[string]string{}
	for db, secret := range dbSecret {
		c, ok := cron[backupFor[db]]
		if !ok {
			t.Errorf("%s has no backup CronJob %s", db, backupFor[db])
			continue
		}
		if c.s("spec", "schedule") == "" || c.s("spec", "concurrencyPolicy") != "Forbid" {
			t.Errorf("%s: needs a schedule and concurrencyPolicy Forbid", c.s("metadata", "name"))
		}
		pod := mp(c.at("spec", "jobTemplate", "spec", "template", "spec"))
		if pod.s("securityContext", "runAsNonRoot") != "true" && pod.at("securityContext", "runAsNonRoot") != true {
			t.Errorf("%s runs as root", c.s("metadata", "name"))
		}
		for _, ct := range list(pod.at("containers")) {
			ctr := mp(ct)
			if img := ctr.s("image"); !strings.Contains(img, ":") || strings.HasSuffix(img, ":latest") {
				t.Errorf("%s: image %q is not pinned", c.s("metadata", "name"), img)
			}
			if ctr.at("resources", "limits") == nil || ctr.at("resources", "requests") == nil {
				t.Errorf("%s: no resource requests and limits", c.s("metadata", "name"))
			}
			if ctr.at("securityContext", "allowPrivilegeEscalation") != false || ctr.at("securityContext", "readOnlyRootFilesystem") != true {
				t.Errorf("%s: not locked down", c.s("metadata", "name"))
			}
			sawURL := false
			for _, e := range list(ctr.at("env")) {
				if mp(e).s("name") == "DATABASE_URL" {
					sawURL = true
					if got := mp(e).s("valueFrom", "secretKeyRef", "name"); got != secret || mp(e).s("value") != "" {
						t.Errorf("%s reads DATABASE_URL from %q (literal %q), want secret %s", c.s("metadata", "name"), got, mp(e).s("value"), secret)
					}
				}
			}
			if !sawURL {
				t.Errorf("%s has no DATABASE_URL", c.s("metadata", "name"))
			}
		}
		for _, v := range list(pod.at("volumes")) {
			if claim := mp(v).s("persistentVolumeClaim", "claimName"); claim != "" {
				if !claims[claim] {
					t.Errorf("%s uses a claim that does not exist: %s", c.s("metadata", "name"), claim)
				}
				if other, dup := usedClaims[claim]; dup {
					t.Errorf("%s and %s share the backup volume %s", other, c.s("metadata", "name"), claim)
				}
				usedClaims[claim] = c.s("metadata", "name")
			}
		}
	}
	if len(usedClaims) != 4 {
		t.Errorf("backup volumes: %v", usedClaims)
	}
	// A backup must not live on the volume of the database it protects.
	var names []string
	for _, s := range kind(objs, "StatefulSet") {
		for _, v := range list(s.at("spec", "volumeClaimTemplates")) {
			names = append(names, mp(v).s("metadata", "name"))
		}
	}
	sort.Strings(names)
	for _, n := range names {
		if strings.HasPrefix(n, "backups") {
			t.Errorf("a database stores its data on a backup volume: %s", n)
		}
	}
}

// kube-system holds everything a cluster runs for itself, so no policy may admit
// it as a whole: the ingress policies may name it only together with a pod
// selector (k3s runs traefik there). A namespace selector alone would let any
// pod in kube-system reach the console and the payer API.
func TestNoPolicyAdmitsAWholeKubeSystem(t *testing.T) {
	seen := 0
	for _, o := range dev(t) {
		if o.s("kind") != "NetworkPolicy" {
			continue
		}
		for _, rule := range list(o.at("spec", "ingress")) {
			for _, from := range list(mp(rule).at("from")) {
				f := mp(from)
				ns := f.at("namespaceSelector")
				if ns == nil {
					continue
				}
				names := fmt.Sprint(ns)
				if strings.Contains(names, "kube-system") {
					seen++
					if f.at("podSelector") == nil {
						t.Errorf("%s admits the whole kube-system namespace: %v", o.s("metadata", "name"), names)
					}
				}
			}
		}
	}
	if seen == 0 {
		t.Fatal("no policy names kube-system any more; if the ingress controller moved, this test should say where")
	}
}

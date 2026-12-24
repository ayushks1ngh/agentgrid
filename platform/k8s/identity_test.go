package k8s

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// Which workload is which participant. The router has a certificate but no
// signing key: it forwards bytes untouched, so a cell verifies the PSP's own signature.
type party struct {
	deployment string
	id         string // the participant id and the suffix of its identity secret
	signs      bool
}

func parties() []party {
	return []party{
		{"psp-alpha", "psp-alpha", true}, {"bank-a", "bank-a", true}, {"bank-b", "bank-b", true},
		{"backoffice", "backoffice", true}, {"cellrouter", "cellrouter", false},
		{"switch-1", "switch-1", true}, {"switch-2", "switch-2", true},
	}
}

func deployment(t *testing.T, objs []obj, name string) obj {
	t.Helper()
	for _, w := range kind(objs, "Deployment") {
		if w.s("metadata", "name") == name {
			return w
		}
	}
	t.Fatalf("no deployment %s", name)
	return nil
}

func volumeSecrets(w obj) map[string]string { // volume name -> secret name
	out := map[string]string{}
	for _, v := range list(w.at("spec", "template", "spec", "volumes")) {
		if n := mp(v).s("secret", "secretName"); n != "" {
			out[mp(v).s("name")] = n
		}
	}
	return out
}

func TestEveryParticipantHasItsOwnCertificateAndKeyAndNobodyElses(t *testing.T) {
	objs := dev(t)
	seen := map[string]string{}
	for _, p := range parties() {
		w := deployment(t, objs, p.deployment)
		c := containers(w)[0]
		for _, k := range []string{"TLS_CERT_FILE", "TLS_KEY_FILE", "TLS_CA_FILE"} {
			if v := envFromContainer(c, k); !strings.HasPrefix(v, "/identity/") {
				t.Errorf("%s: %s is %q, want a file under /identity", p.deployment, k, v)
			}
		}
		secrets := volumeSecrets(w)
		if got := secrets["identity"]; got != "identity-"+p.id {
			t.Errorf("%s mounts identity from %q, want identity-%s", p.deployment, got, p.id)
		}
		if other, dup := seen[secrets["identity"]]; dup {
			t.Errorf("%s and %s share the identity %s", p.deployment, other, secrets["identity"])
		}
		seen[secrets["identity"]] = p.deployment
		mountedAt := map[string]string{}
		for _, m := range list(c.at("volumeMounts")) {
			mountedAt[mp(m).s("name")] = mp(m).s("mountPath")
		}
		if mountedAt["identity"] != "/identity" {
			t.Errorf("%s does not mount its identity at /identity", p.deployment)
		}
		if p.signs && mountedAt["sign"] != "/sign" {
			t.Errorf("%s does not mount the key ring at /sign", p.deployment)
		}
		// A workload mounts one identity, and only its own.
		for vol, name := range secrets {
			if strings.HasPrefix(name, "identity-") && vol != "identity" {
				t.Errorf("%s mounts a second identity %s", p.deployment, name)
			}
		}
		if p.signs {
			if got := envFromContainer(c, "SIGN_PARTICIPANT"); got != p.id {
				t.Errorf("%s signs as %q, want %q", p.deployment, got, p.id)
			}
			if got := envFromContainer(c, "SIGN_KEY_ID"); got != p.id+"-1" {
				t.Errorf("%s uses key %q, want %s-1", p.deployment, got, p.id)
			}
			if got := envFromContainer(c, "SIGN_KEY_FILE"); got != "/identity/sign.key" {
				t.Errorf("%s: SIGN_KEY_FILE %q", p.deployment, got)
			}
			if secrets["sign"] != "sign-keyring" || envFromContainer(c, "SIGN_KEYRING") != "/sign/keyring.json" {
				t.Errorf("%s does not mount the key ring", p.deployment)
			}
		} else {
			for _, k := range []string{"SIGN_PARTICIPANT", "SIGN_KEY_ID", "SIGN_KEY_FILE", "SIGN_KEYRING"} {
				if envFromContainer(c, k) != "" {
					t.Errorf("%s sets %s but must not sign", p.deployment, k)
				}
			}
			if _, ok := secrets["sign"]; ok {
				t.Errorf("%s mounts the key ring", p.deployment)
			}
		}
	}
	// No other application workload touches an identity or the ring.
	known := map[string]bool{}
	for _, p := range parties() {
		known[p.deployment] = true
	}
	for _, w := range workloads(objs) {
		if known[w.s("metadata", "name")] {
			continue
		}
		for _, name := range volumeSecrets(w) {
			if strings.HasPrefix(name, "identity-") || name == "sign-keyring" {
				t.Errorf("%s mounts %s", w.s("metadata", "name"), name)
			}
		}
	}
}

func envFromContainer(c obj, name string) string {
	for _, e := range list(c.at("env")) {
		if mp(e).s("name") == name {
			return mp(e).s("value")
		}
	}
	return ""
}

func TestEveryCallBetweenParticipantsIsHTTPS(t *testing.T) {
	objs := dev(t)
	urlVars := map[string]bool{"SWITCH_BANKS": true, "SWITCH_PSP_URLS": true, "BANK_URLS": true, "PSP_URLS": true, "SWITCH_URL": true, "CELLS": true}
	checked := 0
	for _, w := range workloads(objs) {
		for _, c := range containers(w) {
			for _, e := range list(c.at("env")) {
				name, value := mp(e).s("name"), mp(e).s("value")
				if !urlVars[name] {
					continue
				}
				checked++
				for _, part := range strings.Split(value, ",") {
					_, u, _ := strings.Cut(part, "=")
					if u == "" {
						u = part
					}
					if !strings.HasPrefix(u, "https://") {
						t.Errorf("%s: %s calls %q in clear text", w.s("metadata", "name"), name, u)
					}
				}
			}
		}
	}
	if checked < 6 {
		t.Fatalf("only %d participant URL settings found", checked)
	}
}

// A probe that speaks HTTP to a TLS port fails every time; one on the plain
// payer-page port must stay plain. Probes carry no client certificate, which the
// TLS server allows for paths outside the protocol.
func TestProbesSpeakTheProtocolOfThePortTheyProbe(t *testing.T) {
	for _, p := range parties() {
		w := deployment(t, dev(t), p.deployment)
		c := containers(w)[0]
		tlsPorts := map[string]bool{}
		for _, port := range list(c.at("ports")) {
			n := mp(port).s("name")
			tlsPorts[n] = n != "ui" && n != "" // the PSP's page port is the one plain listener
			if p.deployment == "backoffice" {
				tlsPorts[n] = false // the console is plain; only the back office's own calls use TLS
			}
		}
		for _, probe := range []string{"startupProbe", "readinessProbe", "livenessProbe"} {
			pr := mp(c.at(probe))
			if hg := mp(pr.at("httpGet")); len(hg) > 0 {
				port, _ := hg["port"].(string)
				scheme, _ := hg["scheme"].(string)
				if tlsPorts[port] && scheme != "HTTPS" {
					t.Errorf("%s %s probes the TLS port %s over %q", p.deployment, probe, port, scheme)
				}
				if !tlsPorts[port] && scheme == "HTTPS" {
					t.Errorf("%s %s probes the plain port %s over HTTPS", p.deployment, probe, port)
				}
			}
		}
	}
}

func TestThePayerPageIsOnItsOwnPlainPortAndTheProtocolPortIsNotReachableFromTheIngress(t *testing.T) {
	objs := dev(t)
	psp := containers(deployment(t, objs, "psp-alpha"))[0]
	if envFromContainer(psp, "PSP_UI_ADDR") != ":9001" || envFromContainer(psp, "PSP_ADDR") != "" && envFromContainer(psp, "PSP_ADDR") != ":9000" {
		t.Fatalf("PSP_UI_ADDR %q PSP_ADDR %q", envFromContainer(psp, "PSP_UI_ADDR"), envFromContainer(psp, "PSP_ADDR"))
	}
	// The ingress sends the payer page to the plain port.
	for _, ing := range kind(objs, "Ingress") {
		for _, r := range list(ing.at("spec", "rules")) {
			for _, p := range list(mp(r).at("http", "paths")) {
				svc := mp(p).s("backend", "service", "name")
				port, _ := mp(p).at("backend", "service", "port", "number").(int)
				if svc == "psp-alpha" && port != 9001 {
					t.Errorf("the ingress sends the payer page to port %d", port)
				}
			}
		}
	}
	// Who may reach each port. The PSP's own pods pass requests to the one that leads (ADR-109).
	byPort := map[int][]string{}
	for _, p := range kind(objs, "NetworkPolicy") {
		if p.s("spec", "podSelector", "matchLabels", "openupi/role") != "psp" || !hasPolicyType(p, "Ingress") {
			continue
		}
		for _, r := range list(p.at("spec", "ingress")) {
			var sources []string
			controller := false // the ingress controller may be listed as more than one selector
			for _, f := range list(mp(r).at("from")) {
				if mp(f).at("namespaceSelector") != nil {
					if !controller {
						sources = append(sources, "ingress-controller")
					}
					controller = true
				} else {
					sources = append(sources, mp(f).s("podSelector", "matchLabels", "openupi/role"))
				}
			}
			for _, port := range list(mp(r).at("ports")) {
				n, _ := mp(port)["port"].(int)
				byPort[n] = append(byPort[n], sources...)
			}
		}
	}
	got := func(port int) string { return fmt.Sprint(sortedStrings(byPort[port])) }
	if got(9001) != "[ingress-controller psp]" || got(9000) != "[backoffice psp switch]" {
		t.Errorf("port 9001 admits %s, port 9000 admits %s", got(9001), got(9000))
	}
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// Keys and certificates are supplied from outside (make k8s-identity in
// development, a PKI and a KMS in production): none is in the repository.
func TestNoKeyOrCertificateIsInTheRenderedManifests(t *testing.T) {
	objs := dev(t)
	for _, s := range kind(objs, "Secret") {
		n := s.s("metadata", "name")
		if strings.HasPrefix(n, "identity-") || n == "sign-keyring" || n == "entry-tls" {
			t.Errorf("secret %s is rendered from the repository", n)
		}
	}
	pem := regexp.MustCompile(`-----BEGIN [A-Z ]*(KEY|CERTIFICATE)-----`)
	raw := fmt.Sprint(objs)
	if pem.MatchString(raw) {
		t.Error("PEM material appears in the rendered manifests")
	}
}

// The console runs on one credential per person (ADR-031): the users file is
// mounted from a Secret and the shared token is not set at all, so it cannot be
// used to act as two people.
func TestTheConsoleHasPerPersonCredentialsAndNoSharedToken(t *testing.T) {
	objs := dev(t)
	w := deployment(t, objs, "backoffice")
	if v, _ := envOf(w, "ADMIN_USERS_FILE"); v == "" {
		t.Fatal("the back office has no users file")
	}
	if v, s := envOf(w, "ADMIN_TOKEN"); v != "" || s != "" {
		t.Fatal("a shared ADMIN_TOKEN is set; it would be the way around per-person credentials")
	}
	if volumeSecrets(w)["admin-users"] != "admin-users" {
		t.Fatalf("the users file is not mounted from the admin-users Secret: %v", volumeSecrets(w))
	}
}

// Evaluation reports count only if the runner signed them (ADR-033). The key
// reaches the back office as a Secret reference, never as a value in the manifest.
func TestTheBackOfficeChecksEvaluationSignaturesWithAKeyFromASecret(t *testing.T) {
	objs := dev(t)
	w := deployment(t, objs, "backoffice")
	v, secret := envOf(w, "EVAL_SIGNING_KEY")
	if v != "" || secret != "eval-signing" {
		t.Fatalf("EVAL_SIGNING_KEY must come from the eval-signing Secret, got value %q secret %q", v, secret)
	}
	for _, o := range objs {
		if o.s("kind") == "Deployment" && o.s("metadata", "name") != "backoffice" {
			if val, s := envOf(o, "EVAL_SIGNING_KEY"); val != "" || s != "" {
				t.Errorf("%s has the evaluation signing key; only the back office and the runner should", o.s("metadata", "name"))
			}
		}
	}
}

// The merchant gateway keeps its orders in the PSP's own database, with the URL from a
// Secret. Two pods share it only because PSP_HA makes one of them lead (ADR-109): without it
// they would overwrite each other's orders.
func TestThePSPHasItsOwnDatabaseAndOneLeader(t *testing.T) {
	objs := dev(t)
	w := deployment(t, objs, "psp-alpha")
	if v, secret := envOf(w, "GATEWAY_POSTGRES_URL"); v != "" || secret != "db-url-psp" {
		t.Fatalf("GATEWAY_POSTGRES_URL must come from the db-url-psp Secret, got value %q secret %q", v, secret)
	}
	if v, _ := envOf(w, "MERCHANTS_FILE"); v == "" {
		t.Fatal("the gateway has no merchants file")
	}
	if volumeSecrets(w)["merchants"] != "psp-merchants" {
		t.Fatalf("the merchants file is not mounted from the psp-merchants Secret: %v", volumeSecrets(w))
	}
	if v, _ := envOf(w, "PSP_HA"); v != "true" {
		t.Fatal("several PSP pods without PSP_HA would overwrite each other's orders")
	}
	byIP := false
	for _, c := range containers(w) {
		if n, _ := c.at("lifecycle", "preStop", "sleep", "seconds").(int); n < 3 {
			t.Fatal("a stopping pod must go on serving until the ingress has stopped sending to it")
		}
		for _, e := range list(c.at("env")) {
			if env := mp(e); env.s("name") == "PSP_HA_HOST" && env.s("valueFrom", "fieldRef", "fieldPath") == "status.podIP" {
				byIP = true
			}
		}
	}
	if !byIP {
		t.Fatal("a pod must give its own IP as PSP_HA_HOST: the Service's name could lead a request back to the pod that sent it")
	}
	for _, k := range []string{"AUTH_KEY", "AGENT_RECORD_KEY"} { // the pods must share these, and nobody else may see them
		if v, secret := envOf(w, k); v != "" || secret != "psp-keys" {
			t.Fatalf("%s must come from the psp-keys Secret, got value %q secret %q", k, v, secret)
		}
	}
	if n, _ := w.at("spec", "strategy", "rollingUpdate", "maxUnavailable").(int); w.at("spec", "strategy", "type") != "RollingUpdate" || n != 0 {
		t.Fatalf("an update must never leave fewer pods than before, got %v", w.at("spec", "strategy"))
	}
	// No other workload may hold this URL: the database belongs to the PSP.
	for _, o := range objs {
		if o.s("kind") == "Deployment" && o.s("metadata", "name") != "psp-alpha" {
			if _, s := envOf(o, "GATEWAY_POSTGRES_URL"); s != "" {
				t.Errorf("%s reads the PSP's database URL", o.s("metadata", "name"))
			}
		}
	}
}

// The console reads the shops' summary from the PSP with an operator token. It is a Secret reference
// on those two workloads only: no shop, switch, bank or agent holds it.
func TestTheOperatorTokenIsOnThePSPAndTheBackOfficeOnly(t *testing.T) {
	objs := dev(t)
	holders := 0
	for _, o := range objs {
		if o.s("kind") != "Deployment" && o.s("kind") != "StatefulSet" {
			continue
		}
		v, secret := envOf(o, "GATEWAY_OPS_TOKEN")
		name := o.s("metadata", "name")
		switch name {
		case "psp-alpha", "backoffice":
			if v != "" || secret != "gateway-ops" {
				t.Errorf("%s: GATEWAY_OPS_TOKEN must come from the gateway-ops Secret, got value %q secret %q", name, v, secret)
			}
			holders++
		default:
			if v != "" || secret != "" {
				t.Errorf("%s holds the operator token", name)
			}
		}
	}
	if holders != 2 {
		t.Fatalf("expected the PSP and the back office to hold it, found %d", holders)
	}
}

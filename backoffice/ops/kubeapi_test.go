package ops

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI is a Deployment as the API server shows it: patching the pod template
// moves the generation, and the status catches up over a few reads.
type fakeAPI struct {
	mu          sync.Mutex
	gen, seen   int64
	replicas    int32
	ready       int32
	readsAfter  int // reads after a patch before the rollout is complete
	reads       int
	patched     bool
	patchBody   string
	patchType   string
	patchPath   string
	auth        string
	ignorePatch bool // a server that accepts the patch but starts nothing
	status      int  // when non-zero, answer every request with it
	redirect    string
}

func newFake(replicas int32) *fakeAPI {
	return &fakeAPI{gen: 1, seen: 1, replicas: replicas, ready: replicas, readsAfter: 2}
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = r.Header.Get("Authorization")
	if f.redirect != "" {
		http.Redirect(w, r, f.redirect, http.StatusFound)
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		w.Write([]byte(`{"message":"nope, with the token tok-secret in it"}`))
		return
	}
	switch r.Method {
	case http.MethodPatch:
		b, _ := io.ReadAll(r.Body)
		f.patchBody, f.patchType, f.patchPath = string(b), r.Header.Get("Content-Type"), r.URL.EscapedPath()
		if !f.ignorePatch {
			f.gen++
			f.patched, f.reads = true, 0
		}
		w.Write([]byte(`{}`))
	case http.MethodGet:
		if f.patched {
			f.reads++
			if f.reads > f.readsAfter {
				f.seen, f.ready = f.gen, f.replicas
			} else {
				f.seen, f.ready = f.gen, f.replicas-1 // one pod not yet ready
			}
		}
		avail, unavail := f.ready, f.replicas-f.ready
		json.NewEncoder(w).Encode(map[string]any{
			"metadata": map[string]any{"generation": f.gen},
			"spec":     map[string]any{"replicas": f.replicas},
			"status": map[string]any{"observedGeneration": f.seen, "replicas": f.replicas, "updatedReplicas": f.replicas, "readyReplicas": f.ready,
				"availableReplicas": avail, "unavailableReplicas": unavail},
		})
	}
}

func kubeRig(t *testing.T, f *fakeAPI) *KubeAPI {
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	return &KubeAPI{Host: srv.URL, Namespace: "openupi", Token: "tok-secret", CAPEM: ca, Wait: 2 * time.Second, Poll: 5 * time.Millisecond}
}

func TestRestartPatchesThePodTemplateAndWaitsForTheRolloutToFinish(t *testing.T) {
	f := newFake(2)
	k := kubeRig(t, f)
	msg, err := k.Restart(context.Background(), "switch-1")
	if err != nil || !strings.Contains(msg, "switch-1 restarted") {
		t.Fatalf("%q %v", msg, err)
	}
	if f.auth != "Bearer tok-secret" || f.patchPath != "/apis/apps/v1/namespaces/openupi/deployments/switch-1" || f.patchType != "application/strategic-merge-patch+json" {
		t.Fatalf("%q %q %q", f.auth, f.patchPath, f.patchType)
	}
	// The patch touches the pod template's annotations and nothing else.
	var body map[string]map[string]map[string]map[string]map[string]string
	if err := json.Unmarshal([]byte(f.patchBody), &body); err != nil || len(body) != 1 || body["spec"]["template"]["metadata"]["annotations"]["openupi/restartedAt"] == "" {
		t.Fatalf("%s %v", f.patchBody, err)
	}
	if f.reads <= f.readsAfter {
		t.Fatalf("returned after %d reads, before the rollout was complete", f.reads)
	}
}

func TestRestartDoesNotCallItDoneUntilARolloutActuallyStarted(t *testing.T) {
	f := newFake(1)
	f.ignorePatch = true // accepted but nothing starts: the generation never moves
	k := kubeRig(t, f)
	k.Wait = 150 * time.Millisecond
	if _, err := k.Restart(context.Background(), "cellrouter"); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("%v", err)
	}
	// A rollout that never completes times out and says how far it got.
	f2 := newFake(2)
	f2.readsAfter = 1 << 30
	k2 := kubeRig(t, f2)
	k2.Wait = 150 * time.Millisecond
	if _, err := k2.Restart(context.Background(), "switch-2"); err == nil || !strings.Contains(err.Error(), "1 of 2 ready") {
		t.Fatalf("%v", err)
	}
	// A cancelled context stops the wait.
	f3 := newFake(2)
	f3.readsAfter = 1 << 30
	k3 := kubeRig(t, f3)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(60 * time.Millisecond); cancel() }()
	if _, err := k3.Restart(ctx, "switch-2"); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("%v", err)
	}
}

func TestRestartExplainsRefusalsAndKeepsTheTokenOutOfErrors(t *testing.T) {
	for status, want := range map[int]string{403: "not allowed", 404: "no such deployment", 500: "500"} {
		f := newFake(1)
		f.status = status
		k := kubeRig(t, f)
		_, err := k.Restart(context.Background(), "switch-1")
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "tok-secret") {
			t.Errorf("%d: %v", status, err)
		}
	}
	// A redirect is not followed (the token must not travel to another host).
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("the redirect was followed") }))
	defer other.Close()
	f := newFake(1)
	f.redirect = other.URL
	if _, err := kubeRig(t, f).Restart(context.Background(), "switch-1"); err == nil {
		t.Fatal("a redirect was treated as success")
	}
	// An unreachable server: the token is not in the error.
	k := &KubeAPI{Host: "https://127.0.0.1:1", Namespace: "openupi", Token: "tok-secret", CAPEM: kubeRig(t, newFake(1)).CAPEM, Wait: time.Second}
	if _, err := k.Restart(context.Background(), "switch-1"); err == nil || strings.Contains(err.Error(), "tok-secret") {
		t.Fatalf("%v", err)
	}
}

func TestRestartRefusesImplausibleNamesAndAWrongCA(t *testing.T) {
	f := newFake(1)
	k := kubeRig(t, f)
	for _, bad := range []string{"", "../x", "a/b", "Bank", "a b", "x?y=1", strings.Repeat("a", 70)} {
		if _, err := k.Restart(context.Background(), bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if f.patched {
		t.Fatal("a bad name reached the API")
	}
	k.Namespace = "open upi/../kube-system"
	if _, err := k.Restart(context.Background(), "switch-1"); err == nil || f.patched {
		t.Fatalf("a bad namespace: %v", err)
	}
	k.Namespace = "openupi"
	k.CAPEM = []byte("not a certificate")
	if _, err := k.Restart(context.Background(), "switch-1"); err == nil {
		t.Fatal("an invalid CA was accepted")
	}
	// A server the pod does not trust is refused: a CA that did not sign it.
	k2 := kubeRig(t, newFake(1))
	k2.CAPEM = unrelatedCA(t)
	if _, err := k2.Restart(context.Background(), "switch-1"); err == nil {
		t.Fatal("a server signed by another CA was trusted")
	}
}

func unrelatedCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "some other CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestInClusterNeedsAClusterAndItsServiceAccount(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := InCluster("openupi"); err == nil || !strings.Contains(err.Error(), "not running in a cluster") {
		t.Fatalf("%v", err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.43.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")
	if _, err := InCluster("openupi"); err == nil {
		t.Skip("running inside a cluster; the service account files exist")
	}
}

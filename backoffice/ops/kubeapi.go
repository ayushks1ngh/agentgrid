package ops

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// KubeAPI restarts a Deployment through the Kubernetes API, with the pod's own
// service account: it sets the annotation `kubectl rollout restart` sets, so a
// new rollout starts, then watches the Deployment until the rollout is complete.
// It needs no kubectl in the image, and what it may touch is whatever the
// service account's Role allows (get and patch on named deployments, in one
// namespace); the catalogue's list of restartable workloads is a second fence.
type KubeAPI struct {
	Host      string // https://host:port
	Namespace string
	Token     string
	CAPEM     []byte
	Wait      time.Duration // how long to wait for the rollout (default 2m)
	Poll      time.Duration // default 2s
	Client    *http.Client  // optional, for tests
	Now       func() time.Time
}

const (
	saDir          = "/var/run/secrets/kubernetes.io/serviceaccount"
	restartedAtKey = "openupi/restartedAt"
)

// InCluster configures a KubeAPI from the pod's service account and the
// KUBERNETES_SERVICE_* variables. namespace may be empty to use the pod's own.
func InCluster(namespace string) (*KubeAPI, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("kubeapi: not running in a cluster (KUBERNETES_SERVICE_HOST is not set)")
	}
	tok, err := os.ReadFile(saDir + "/token")
	if err != nil {
		return nil, fmt.Errorf("kubeapi: no service account token: %w", err)
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("kubeapi: no cluster CA: %w", err)
	}
	if namespace == "" {
		b, err := os.ReadFile(saDir + "/namespace")
		if err != nil {
			return nil, fmt.Errorf("kubeapi: cannot tell the namespace: %w", err)
		}
		namespace = strings.TrimSpace(string(b))
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]" // an IPv6 address
	}
	return &KubeAPI{Host: "https://" + host + ":" + port, Namespace: namespace, Token: strings.TrimSpace(string(tok)), CAPEM: ca}, nil
}

func (k *KubeAPI) client() (*http.Client, error) {
	if k.Client != nil {
		return k.Client, nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(k.CAPEM) {
		return nil, errors.New("kubeapi: the cluster CA is not a certificate")
	}
	return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

func (k *KubeAPI) do(ctx context.Context, method, path, contentType string, body []byte, out any) error {
	cl, err := k.client()
	if err != nil {
		return err
	}
	u := strings.TrimRight(k.Host, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+k.Token)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := cl.Do(req)
	if err != nil {
		return fmt.Errorf("kubeapi: %v", strings.ReplaceAll(err.Error(), k.Token, "[redacted]"))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch {
	case resp.StatusCode == http.StatusForbidden:
		return errors.New("kubeapi: the service account is not allowed to do that (check the Role)")
	case resp.StatusCode == http.StatusNotFound:
		return errors.New("kubeapi: no such deployment")
	case resp.StatusCode/100 != 2:
		var st struct{ Message string }
		json.Unmarshal(raw, &st)
		return fmt.Errorf("kubeapi: %s: %s", resp.Status, clip(strings.ReplaceAll(st.Message, k.Token, "[redacted]"), 200))
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

type deployment struct {
	Metadata struct {
		Generation int64 `json:"generation"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int32 `json:"replicas"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration  int64 `json:"observedGeneration"`
		Replicas            int32 `json:"replicas"`
		UpdatedReplicas     int32 `json:"updatedReplicas"`
		ReadyReplicas       int32 `json:"readyReplicas"`
		AvailableReplicas   int32 `json:"availableReplicas"`
		UnavailableReplicas int32 `json:"unavailableReplicas"`
	} `json:"status"`
}

// complete is Kubernetes's own definition of a finished rollout.
func (d deployment) complete() bool {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	return d.Status.ObservedGeneration >= d.Metadata.Generation && d.Status.UpdatedReplicas == want &&
		d.Status.Replicas == want && d.Status.AvailableReplicas == want && d.Status.UnavailableReplicas == 0
}

// Restart implements Restarter.
func (k *KubeAPI) Restart(ctx context.Context, workload string) (string, error) {
	if k.Namespace == "" || !workloadRe.MatchString(workload) {
		return "", errors.New("kubeapi: a namespace and a plain workload name are needed")
	}
	if !workloadRe.MatchString(k.Namespace) {
		return "", errors.New("kubeapi: not a plain namespace")
	}
	now := time.Now
	if k.Now != nil {
		now = k.Now
	}
	path := "/apis/apps/v1/namespaces/" + url.PathEscape(k.Namespace) + "/deployments/" + url.PathEscape(workload)
	var before deployment
	if err := k.do(ctx, http.MethodGet, path, "", nil, &before); err != nil {
		return "", err
	}
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{restartedAtKey: now().UTC().Format(time.RFC3339Nano)}}}}})
	if err := k.do(ctx, http.MethodPatch, path, "application/strategic-merge-patch+json", patch, nil); err != nil {
		return "", err
	}
	wait, poll := k.Wait, k.Poll
	if wait <= 0 {
		wait = 2 * time.Minute
	}
	if poll <= 0 {
		poll = 2 * time.Second
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		var d deployment
		if err := k.do(ctx, http.MethodGet, path, "", nil, &d); err != nil {
			return "", err
		}
		// The patch must have started a new rollout (the generation moved) and it must be complete.
		if d.Metadata.Generation > before.Metadata.Generation && d.complete() {
			return workload + " restarted and rolled out", nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-deadline.C:
			return "", fmt.Errorf("the restart of %s did not finish within %s (%d of %d ready)", workload, wait, d.Status.AvailableReplicas, d.Status.Replicas)
		case <-tick.C:
		}
	}
}

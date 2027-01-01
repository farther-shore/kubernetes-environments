package helper

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// serviceAccountDir is where Kubernetes mounts a pod's own credentials.
const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// SecretWriter replaces the content of one Secret. The pod's service account
// is allowed to patch exactly that Secret and nothing else.
type SecretWriter struct {
	// BaseURL of the Kubernetes API; Token to present; Client to use.
	BaseURL string
	Token   string
	Client  *http.Client
}

// InClusterWriter builds a SecretWriter from the pod's own credentials.
func InClusterWriter() (*SecretWriter, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("not running in a pod: KUBERNETES_SERVICE_HOST is not set")
	}
	token, err := os.ReadFile(serviceAccountDir + "/token")
	if err != nil {
		return nil, fmt.Errorf("reading the pod's service account token: %w", err)
	}
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("reading the cluster's certificate authority: %w", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	return &SecretWriter{
		BaseURL: "https://" + net.JoinHostPort(host, port),
		Token:   strings.TrimSpace(string(token)),
		Client: &http.Client{
			Timeout:   30 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
	}, nil
}

// Replace makes data the whole content of the Secret and sets annotations on
// it, keeping the annotations it already has. The Secret must exist.
func (w *SecretWriter) Replace(ctx context.Context, namespace, name string, data map[string][]byte, annotations map[string]string) error {
	url := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets/%s", w.BaseURL, namespace, name)
	var last error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		retry, err := w.replaceOnce(ctx, url, data, annotations)
		if err == nil {
			return nil
		}
		last = fmt.Errorf("saving Secret %s/%s: %w", namespace, name, err)
		if !retry {
			break
		}
	}
	return last
}

// replaceOnce reads which keys the Secret holds and sends one merge patch
// that sets the new ones and removes the rest. A merge patch, unlike a list
// of operations, does not care whether the Secret has data or annotations
// yet.
func (w *SecretWriter) replaceOnce(ctx context.Context, url string, data map[string][]byte, annotations map[string]string) (retry bool, err error) {
	var current struct {
		Data map[string]string `json:"data"`
	}
	if retry, err := w.do(ctx, http.MethodGet, url, "", nil, &current); err != nil {
		return retry, err
	}
	// nil removes a key that is no longer wanted.
	merged := map[string]any{}
	for key := range current.Data {
		merged[key] = nil
	}
	for key, value := range data {
		merged[key] = base64.StdEncoding.EncodeToString(value)
	}
	patch := map[string]any{"data": merged}
	if len(annotations) > 0 {
		patch["metadata"] = map[string]any{"annotations": annotations}
	}
	body, err := json.Marshal(patch)
	if err != nil {
		return false, err
	}
	return w.do(ctx, http.MethodPatch, url, "application/merge-patch+json", body, nil)
}

func (w *SecretWriter) do(ctx context.Context, method, url, contentType string, body []byte, into any) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Authorization", "Bearer "+w.Token)
	resp, err := w.Client.Do(req)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	// A Secret is at most 1 MiB of data; base64 and metadata add to that.
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return true, err
	}
	if resp.StatusCode >= 300 {
		var status struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(answer, &status)
		return resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests,
			fmt.Errorf("the cluster answered %d: %s", resp.StatusCode, status.Message)
	}
	if into != nil {
		if err := json.Unmarshal(answer, into); err != nil {
			return false, fmt.Errorf("the cluster's answer could not be read: %w", err)
		}
	}
	return false, nil
}

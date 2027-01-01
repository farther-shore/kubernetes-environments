package helper

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReplaceSetsNewKeysRemovesOldOnesAndKeepsOtherAnnotations(t *testing.T) {
	var patch map[string]any
	var contentType, authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/shop-pr-1/secrets/outputs" {
			t.Errorf("path %s", r.URL.Path)
		}
		authorization = r.Header.Get("Authorization")
		switch r.Method {
		case http.MethodGet:
			// A Secret that has an old key and no annotations at all.
			_, _ = io.WriteString(w, `{"data":{"OLD":"b2xk","KEPT":"eA=="}}`)
		case http.MethodPatch:
			contentType = r.Header.Get("Content-Type")
			_ = json.NewDecoder(r.Body).Decode(&patch)
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("method %s", r.Method)
		}
	}))
	defer server.Close()

	writer := &SecretWriter{BaseURL: server.URL, Token: "pod-token", Client: server.Client()}
	err := writer.Replace(context.Background(), "shop-pr-1", "outputs",
		map[string][]byte{"KEPT": []byte("new"), "ADDED": []byte("1")},
		map[string]string{"example.com/commit": "abc"})
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "application/merge-patch+json" || authorization != "Bearer pod-token" {
		t.Errorf("content type %q, authorization %q", contentType, authorization)
	}
	data := patch["data"].(map[string]any)
	if value, present := data["OLD"]; !present || value != nil {
		t.Errorf("the old key should be removed with null, got %v (present %v)", value, present)
	}
	if data["KEPT"] != base64.StdEncoding.EncodeToString([]byte("new")) || data["ADDED"] != "MQ==" {
		t.Errorf("data = %v", data)
	}
	annotations := patch["metadata"].(map[string]any)["annotations"].(map[string]any)
	if len(annotations) != 1 || annotations["example.com/commit"] != "abc" {
		t.Errorf("annotations = %v", annotations)
	}
}

func TestReplaceSaysWhatTheClusterAnsweredAndDoesNotRetryARefusal(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"message":"secrets \"outputs\" is forbidden"}`)
	}))
	defer server.Close()
	writer := &SecretWriter{BaseURL: server.URL, Client: server.Client()}
	err := writer.Replace(context.Background(), "ns", "outputs", nil, nil)
	if err == nil || calls != 1 {
		t.Fatalf("err = %v after %d calls", err, calls)
	}
	if want := `saving Secret ns/outputs: the cluster answered 403: secrets "outputs" is forbidden`; err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
}

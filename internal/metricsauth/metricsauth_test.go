package metricsauth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/logr"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// Metrics name every tenant's projects. Only a caller with a token the
// cluster knows, that may GET /metrics, reads them.
func TestOnlyCallersTheClusterAllowsReadMetrics(t *testing.T) {
	clients := fake.NewSimpleClientset()
	asked := 0
	clients.PrependReactor("create", "tokenreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		asked++
		review := action.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		switch review.Spec.Token {
		case "prometheus":
			review.Status = authenticationv1.TokenReviewStatus{Authenticated: true, User: authenticationv1.UserInfo{Username: "system:serviceaccount:monitoring:prometheus"}}
		case "someone":
			review.Status = authenticationv1.TokenReviewStatus{Authenticated: true, User: authenticationv1.UserInfo{Username: "system:serviceaccount:team-a:default"}}
		}
		return true, review, nil
	})
	clients.PrependReactor("create", "subjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		attrs := review.Spec.NonResourceAttributes
		review.Status.Allowed = review.Spec.User == "system:serviceaccount:monitoring:prometheus" && attrs != nil && attrs.Path == "/metrics" && attrs.Verb == "get"
		return true, review, nil
	})
	handler, err := New(clients)(logr.Discard(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("environments_total 3\n"))
	}))
	if err != nil {
		t.Fatal(err)
	}
	get := func(authorization string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	for authorization, want := range map[string]int{
		"":                  http.StatusUnauthorized,
		"Basic abc":         http.StatusUnauthorized,
		"Bearer ":           http.StatusUnauthorized,
		"Bearer unknown":    http.StatusUnauthorized,
		"Bearer someone":    http.StatusForbidden,
		"Bearer prometheus": http.StatusOK,
	} {
		code, body := get(authorization)
		if code != want {
			t.Errorf("Authorization %q: status %d, want %d", authorization, code, want)
		}
		if (code == http.StatusOK) != (body == "environments_total 3\n") {
			t.Errorf("Authorization %q: body %q with status %d", authorization, body, code)
		}
	}
	// The API server is not asked again for every scrape.
	before := asked
	for range 5 {
		get("Bearer prometheus")
	}
	if asked != before {
		t.Errorf("the API server was asked %d more times for a token it had just answered about", asked-before)
	}
}

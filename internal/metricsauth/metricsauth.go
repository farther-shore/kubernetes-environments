// Package metricsauth protects the operator's metrics endpoint. Metrics
// name every project and environment of every tenant, so they are only
// given to a caller the cluster vouches for: one that presents a token the
// API server recognises (a TokenReview) and that is allowed to GET /metrics
// (a SubjectAccessReview). It asks the API server itself rather than
// pulling in the API server's own authentication libraries.
package metricsauth

import (
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	// remembered is how long an answer about a token is reused.
	remembered = time.Minute
	// maxRemembered bounds the number of tokens remembered.
	maxRemembered = 256
)

// Filter is a metricsserver.FilterProvider.
func Filter(config *rest.Config, httpClient *http.Client) (metricsserver.Filter, error) {
	clients, err := kubernetes.NewForConfigAndClient(config, httpClient)
	if err != nil {
		return nil, err
	}
	return New(clients), nil
}

// New returns the filter for a given API client.
func New(clients kubernetes.Interface) metricsserver.Filter {
	guard := &guard{clients: clients, answers: map[[sha256.Size]byte]answer{}, now: time.Now}
	return func(log logr.Logger, next http.Handler) (http.Handler, error) {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			status, err := guard.check(req)
			if err != nil {
				log.Error(err, "checking who asks for metrics")
			}
			if status != http.StatusOK {
				http.Error(w, http.StatusText(status), status)
				return
			}
			next.ServeHTTP(w, req)
		}), nil
	}
}

type answer struct {
	status int
	until  time.Time
}

type guard struct {
	clients kubernetes.Interface
	now     func() time.Time

	mu      sync.Mutex
	answers map[[sha256.Size]byte]answer
}

// check returns the HTTP status the request deserves: 200 to let it through.
func (g *guard) check(req *http.Request) (int, error) {
	scheme, token, _ := strings.Cut(req.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	if !strings.EqualFold(scheme, "Bearer") || token == "" {
		return http.StatusUnauthorized, nil
	}
	key := sha256.Sum256([]byte(req.Method + " " + req.URL.Path + " " + token))
	g.mu.Lock()
	known, ok := g.answers[key]
	g.mu.Unlock()
	if ok && g.now().Before(known.until) {
		return known.status, nil
	}
	status, err := g.ask(req.Context(), token, req.Method, req.URL.Path)
	if err != nil {
		// Not knowing is a no, and is not remembered.
		return http.StatusInternalServerError, err
	}
	g.mu.Lock()
	if len(g.answers) >= maxRemembered {
		g.answers = map[[sha256.Size]byte]answer{}
	}
	g.answers[key] = answer{status: status, until: g.now().Add(remembered)}
	g.mu.Unlock()
	return status, nil
}

func (g *guard) ask(ctx context.Context, token, method, path string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	review, err := g.clients.AuthenticationV1().TokenReviews().Create(ctx,
		&authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: token}}, metav1.CreateOptions{})
	if err != nil {
		return 0, err
	}
	if !review.Status.Authenticated {
		return http.StatusUnauthorized, nil
	}
	user := review.Status.User
	extra := map[string]authorizationv1.ExtraValue{}
	for name, values := range user.Extra {
		extra[name] = authorizationv1.ExtraValue(values)
	}
	access, err := g.clients.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: user.Username, UID: user.UID, Groups: user.Groups, Extra: extra,
			NonResourceAttributes: &authorizationv1.NonResourceAttributes{Path: path, Verb: strings.ToLower(method)},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return 0, err
	}
	if !access.Status.Allowed {
		return http.StatusForbidden, nil
	}
	return http.StatusOK, nil
}

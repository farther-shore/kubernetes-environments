package controller_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/farther-shore/kubernetes-environments/phase/connection"
)

// The operator under test runs with the chart's permissions, not as an
// administrator. A kind that is read through the manager's cache needs list
// and watch as well as get, and nothing says so until it runs with the real
// role: the read then waits for a cache that never fills.

// chartRules reads the rules of the operator's ClusterRole from the chart's
// template. The one optional block (metrics) is left out; any other template
// logic inside the rules makes this fail rather than guess.
func chartRules() ([]rbacv1.PolicyRule, error) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "chart", "templates", "rbac.yaml"))
	if err != nil {
		return nil, err
	}
	first, _, _ := strings.Cut(string(raw), "\n---\n")
	_, rules, found := strings.Cut(first, "\nrules:\n")
	if !found {
		return nil, fmt.Errorf("chart/templates/rbac.yaml no longer starts with a role that has rules")
	}
	rules = regexp.MustCompile(`(?s)\n  \{\{- if and \.Values\.metrics\.enabled.*?\n  \{\{- end \}\}`).ReplaceAllString(rules, "")
	if strings.Contains(rules, "{{") {
		return nil, fmt.Errorf("the rules in chart/templates/rbac.yaml use template logic this test does not know:\n%s", rules)
	}
	var out []rbacv1.PolicyRule
	if err := yaml.UnmarshalStrict([]byte(rules), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// asTheChartsOperator returns the configuration of a client that is the
// chart's service account, and what it is refused from then on.
func asTheChartsOperator(testEnv *envtest.Environment) (*rest.Config, *refusals, error) {
	rules, err := chartRules()
	if err != nil {
		return nil, nil, err
	}
	const name = "kubernetes-environments"
	account := "system:serviceaccount:" + operatorNamespace + ":" + name
	objects := []client.Object{
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
			Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: account}}},
	}
	for _, obj := range objects {
		if err := k8s.Create(context.Background(), obj); err != nil {
			return nil, nil, err
		}
	}
	user, err := testEnv.AddUser(envtest.User{Name: account, Groups: []string{"system:serviceaccounts"}}, nil)
	if err != nil {
		return nil, nil, err
	}
	refused := &refusals{seen: map[string]bool{}}
	cfg := rest.CopyConfig(user.Config())
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripper(func(req *http.Request) (*http.Response, error) {
			resp, err := next.RoundTrip(req)
			if err == nil && resp.StatusCode == http.StatusForbidden {
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				resp.Body = io.NopCloser(bytes.NewReader(body))
				refused.add(string(body))
			}
			return resp, err
		})
	})
	return cfg, refused, nil
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// refusals are the things the API server said the operator may not do.
type refusals struct {
	mu   sync.Mutex
	seen map[string]bool
}

var refusedAction = regexp.MustCompile(`cannot [a-z]+ resource \\?"[^"\\]+\\?" in API group \\?"[^"\\]*\\?"|attempting to grant RBAC permissions not currently held`)

// add notes a refusal by permission. Other refusals (a namespace on its way
// out takes no new objects) are not about the role.
func (r *refusals) add(body string) {
	if what := refusedAction.FindString(body); what != "" {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.seen[strings.ReplaceAll(what, `\`, "")] = true
	}
}

func (r *refusals) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for what := range r.seen {
		out = append(out, what)
	}
	sort.Strings(out)
	return out
}

// The lock of a shared connector is read as it is now, with the permissions
// the chart gives: taken, refused to another process, given back at once.
func TestTheConnectorLockWorksWithTheChartsPermissions(t *testing.T) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	const name = "lock-with-chart-role"
	held, unlock, err := connection.Lock(ctx, asChart, operatorNamespace, name, "one", time.Now())
	if err != nil || !held {
		t.Fatalf("Lock = %v, %v", held, err)
	}
	// Another process: past the lock inside this one, to the Lease.
	lease := &coordinationv1.Lease{}
	if err := asChart.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: name}, lease); err != nil {
		t.Fatalf("reading the lock: %v", err)
	}
	started := time.Now()
	unlock()
	if took := time.Since(started); took > 3*time.Second {
		t.Errorf("giving the lock back took %s", took)
	}
	if err := gone(&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: name}}); err != nil {
		t.Errorf("the lock was not given back: %v", err)
	}
	held, unlock, err = connection.Lock(ctx, asChart, operatorNamespace, name, "two", time.Now())
	if err != nil || !held {
		t.Fatalf("taking the lock again = %v, %v", held, err)
	}
	unlock()
}

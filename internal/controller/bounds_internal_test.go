package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/netguard"
	"github.com/farther-shore/kubernetes-environments/internal/source"
	"github.com/farther-shore/kubernetes-environments/phase"
)

// brokenHost is a Git host that fails every poll at its first question.
type brokenHost struct {
	source.Source
	polls int
	// hang makes it never answer instead.
	hang bool
}

func (h *brokenHost) BranchHead(ctx context.Context, _ string) (string, error) {
	return "", h.fail(ctx)
}

func (h *brokenHost) LatestRelease(ctx context.Context) (source.Release, error) {
	return source.Release{}, h.fail(ctx)
}

func (h *brokenHost) fail(ctx context.Context) error {
	h.polls++
	if h.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return errors.New("the Git host is down")
}

func pollingReconciler(host *brokenHost) (*ProjectReconciler, client.Client, ctrl.Request) {
	project := &v1alpha1.Project{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "shop"},
		Spec: v1alpha1.ProjectSpec{
			Repository: v1alpha1.Repository{Owner: "acme", Name: "shop", APIURL: "https://api.github.com",
				CredentialsSecretRef: v1alpha1.SecretKeyRef{Name: "token", Key: "token"}},
			Production: v1alpha1.ProductionSpec{Branch: "main"},
		},
	}
	token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "token"}, Data: map[string][]byte{"token": []byte("t")}}
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(project, token).WithStatusSubresource(project).
		WithIndex(&v1alpha1.Environment{}, projectRefIndex, func(client.Object) []string { return nil }).Build()
	return &ProjectReconciler{
		Client: c, DefaultPollInterval: time.Minute, Guard: &netguard.Policy{}, PollTimeout: time.Minute, Now: time.Now,
		NewSource: func(*v1alpha1.Project, string) source.Source { return host },
		states:    map[types.NamespacedName]*projectState{},
	}, c, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team", Name: "shop"}}
}

// However often a poll is asked for, one project is polled at most once per
// gap; the request is not lost, it is answered when the gap is over.
func TestPollsOfOneProjectKeepTheirDistance(t *testing.T) {
	ctx := context.Background()
	host := &brokenHost{}
	r, c, req := pollingReconciler(host)
	now := time.Now()
	r.MinPollGap, r.Now = 5*time.Second, func() time.Time { return now }
	ask := func(value string) time.Duration {
		t.Helper()
		var project v1alpha1.Project
		if err := c.Get(ctx, req.NamespacedName, &project); err != nil {
			t.Fatal(err)
		}
		project.Annotations = map[string]string{v1alpha1.AnnotationSyncRequested: value}
		if err := c.Update(ctx, &project); err != nil {
			t.Fatal(err)
		}
		result, err := r.Reconcile(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return result.RequeueAfter
	}
	ask("1")
	if host.polls != 1 {
		t.Fatalf("polls = %d, want the first one at once", host.polls)
	}
	for _, value := range []string{"2", "3", "4"} {
		now = now.Add(time.Second)
		if after := ask(value); host.polls != 1 || after > 5*time.Second {
			t.Fatalf("request %s: %d polls, next look in %s; want no poll yet and one when the gap is over", value, host.polls, after)
		}
	}
	now = now.Add(2 * time.Second)
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if host.polls != 2 {
		t.Errorf("polls after the gap = %d, want 2", host.polls)
	}
}

// A Git host that never answers holds a worker for the poll timeout and no longer.
func TestAPollIsGivenUpOn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	host := &brokenHost{hang: true}
	r, c, req := pollingReconciler(host)
	r.PollTimeout = 50 * time.Millisecond
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("the poll was not given up on")
	}
	var project v1alpha1.Project
	if err := c.Get(ctx, req.NamespacedName, &project); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, condition := range project.Status.Conditions {
		found = found || condition.Type == v1alpha1.ProjectSynced && condition.Reason == "PollFailed"
	}
	if !found {
		t.Errorf("conditions = %+v, want the failed poll said", project.Status.Conditions)
	}
}

// hangingPhase waits for something that never happens.
type hangingPhase struct{}

func (hangingPhase) Name() string               { return "hanging" }
func (hangingPhase) Enabled(phase.Request) bool { return true }
func (hangingPhase) Reconcile(ctx context.Context, _ phase.Request) (phase.Result, error) {
	<-ctx.Done()
	return phase.Result{}, ctx.Err()
}
func (hangingPhase) Finalize(ctx context.Context, _ phase.Request) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

func TestAPhaseIsGivenUpOn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	phases := &phase.Registry{}
	phases.Register(hangingPhase{})
	r := &EnvironmentReconciler{Phases: phases, PhaseTimeout: 50 * time.Millisecond}
	env := &v1alpha1.Environment{Status: v1alpha1.EnvironmentStatus{ActivePhases: []string{"hanging"}}}
	if _, err := r.runPhases(ctx, env, env.DeepCopy(), &v1alpha1.Project{}); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Errorf("Reconcile: %v, want it cut off by the phase timeout", err)
	}
	if _, err := r.teardown(ctx, hangingPhase{}, phase.Request{}); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Errorf("Finalize: %v, want it cut off by the phase timeout", err)
	}
}

// The operator can be stopped between creating a namespace and writing down
// which one it was. It recognises its own afterwards; a namespace that took
// the name later is somebody else's, even with everything copied.
func TestNamespaceIsRecognisedAfterAnInterruption(t *testing.T) {
	ctx := context.Background()
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "shop-production"},
		Spec: v1alpha1.EnvironmentSpec{Kind: v1alpha1.KindProduction, ProjectRef: v1alpha1.ProjectReference{Namespace: "team", Name: "shop"}}}
	created, patches, interrupted := 0, 0, true
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(env).WithStatusSubresource(env).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			created++
			obj.SetUID(types.UID(fmt.Sprintf("uid-%d", created)))
			return c.Create(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if patches++; interrupted && patches == 2 {
				return errors.New("the operator was stopped")
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	r := &EnvironmentReconciler{Client: c, APIReader: c}
	ensure := func() (*v1alpha1.Environment, error) {
		current := &v1alpha1.Environment{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(env), current); err != nil {
			t.Fatal(err)
		}
		return current, r.ensureNamespace(ctx, current, current.DeepCopy(), nil)
	}
	if _, err := ensure(); err == nil {
		t.Fatal("the interruption went unnoticed")
	}
	interrupted = false
	if current, err := ensure(); err != nil || current.Status.NamespaceUID != "uid-1" || created != 1 {
		t.Fatalf("after the interruption: uid %q, %d created, %v; want uid-1 recognised", current.Status.NamespaceUID, created, err)
	}

	// Somebody deletes the namespace and puts a copy in its place.
	ns := &corev1.Namespace{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(env), ns); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, ns); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns.Name, Labels: ns.Labels, Annotations: ns.Annotations}}); err != nil {
		t.Fatal(err)
	}
	var conflict *namespaceConflictError
	current, err := ensure()
	if !errors.As(err, &conflict) {
		t.Errorf("a copy of the namespace was adopted: %v", err)
	}
	if gone, err := r.deleteNamespace(ctx, current); err != nil || !gone {
		t.Errorf("deleteNamespace = %v, %v", gone, err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(env), ns); err != nil {
		t.Errorf("the copy, which is not the operator's, was deleted: %v", err)
	}
}

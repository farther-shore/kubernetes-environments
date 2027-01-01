package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/source"
	"github.com/farther-shore/kubernetes-environments/phase"
)

// commentHost is a Git host that keeps the last comment of a pull request.
type commentHost struct {
	source.Source
	comment string
	sent    int
	limited bool
}

func (h *commentHost) UpsertComment(_ context.Context, _ int, _, body string) error {
	if h.limited {
		return &source.RateLimitError{RetryAfter: time.Minute}
	}
	h.comment, h.sent = body, h.sent+1
	return nil
}

// The last word on a closed pull request is that its preview is gone, with
// the notes of the clean-up and without what it was waiting for.
func TestAClosedPullRequestSaysThatItsPreviewIsGone(t *testing.T) {
	project := &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "shop"}}
	r := &ProjectReconciler{Client: fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(project).Build(), OperatorNamespace: "team"}
	for name, open := range map[string]bool{"closed": false, "open, without a preview": true} {
		t.Run(name, func(t *testing.T) {
			host, st := &commentHost{}, &projectState{sent: map[string]string{}, previews: map[int]*preview{}}
			env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: r.environmentName(project, v1alpha1.KindPreview, 12),
				Labels: map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue}, DeletionTimestamp: &metav1.Time{Time: time.Now()}}}
			env.Spec.Kind, env.Spec.PullRequest = v1alpha1.KindPreview, 12
			env.Status.TeardownNotes = []string{"delete the branch by hand"}
			setCondition(&env.Status.Conditions, 0, v1alpha1.ConditionTerminating, metav1.ConditionTrue, "CleaningUp", "waiting for namespace")
			if open {
				st.previews[12] = &preview{name: env.Name, removed: "it lost its label"}
			}
			report := func(envs map[string]*v1alpha1.Environment) error {
				return r.report(context.Background(), project, host, st, envs)
			}
			if err := report(map[string]*v1alpha1.Environment{env.Name: env}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(host.comment, "waiting for namespace") || !strings.Contains(host.comment, "by hand") {
				t.Fatalf("while it is removed: %s", host.comment)
			}
			// The host does not take the last comment at first.
			host.limited = true
			if err := report(nil); err == nil {
				t.Fatal("the rate limit went unnoticed")
			}
			host.limited = false
			for range 2 {
				if err := report(nil); err != nil {
					t.Fatal(err)
				}
			}
			if strings.Contains(host.comment, "waiting for namespace") || !strings.Contains(host.comment, "by hand") ||
				strings.Contains(host.comment, "The pull request is closed; its preview environment was removed.") == open {
				t.Errorf("once it is gone: %s", host.comment)
			}
			if host.sent != 2 {
				t.Errorf("%d comments were written, want 2", host.sent)
			}
		})
	}
}

// The cluster can refuse what the stack file's checks let through. The
// reason is on the commit; it does not stay "deploying" for ever.
func TestWhatTheClusterRefusesIsReported(t *testing.T) {
	ctx := context.Background()
	project := &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "shop"}}
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "shop-production", Generation: 3, Finalizers: []string{v1alpha1.Finalizer}},
		Spec: v1alpha1.EnvironmentSpec{Kind: v1alpha1.KindProduction, Commit: "0123456789abcdef",
			ProjectRef: v1alpha1.ProjectReference{Namespace: "team", Name: "shop"},
			Stack:      v1alpha1.Stack{Services: []v1alpha1.Service{{Name: "web", Type: v1alpha1.ServiceWeb, Image: "img:1", Port: 80}}}}}
	refuse := "Deployment"
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(project, env).WithStatusSubresource(env).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			obj.SetUID("uid")
			return c.Create(ctx, obj, opts...)
		},
		Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
			if kind := obj.(interface{ UnstructuredContent() map[string]any }).UnstructuredContent()["kind"]; kind == refuse {
				return apierrors.NewInvalid(schema.GroupKind{Kind: refuse}, "it", field.ErrorList{field.Invalid(field.NewPath("spec"), "x", "not like this")})
			}
			return nil
		},
	}).Build()
	phases := &phase.Registry{}
	waiting := &waitingPhase{}
	phases.Register(waiting)
	r := &EnvironmentReconciler{Client: c, APIReader: c, Phases: phases}
	state := func() (string, string) {
		t.Helper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		if (err != nil) != (refuse != "") {
			t.Fatalf("Reconcile: %v", err)
		}
		current := &v1alpha1.Environment{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(env), current); err != nil {
			t.Fatal(err)
		}
		if refuse != "" && current.Status.Phase != v1alpha1.PhaseDegraded {
			t.Errorf("phase = %s, conditions = %+v", current.Status.Phase, current.Status.Conditions)
		}
		return deployState(current)
	}
	for _, refuse = range []string{"Deployment", "NetworkPolicy"} {
		if got, why := state(); got != source.StateFailure || !strings.Contains(why, "not like this") {
			t.Errorf("%s refused: %s, %q; want a failure with the cluster's reason", refuse, got, why)
		}
	}
	// Put right, but a phase is not ready yet: the old refusal is not repeated.
	refuse, waiting.on = "", true
	if got, why := state(); got != source.StatePending || !strings.Contains(why, "a moment") {
		t.Errorf("waiting for a phase: %s, %q", got, why)
	}
}

// waitingPhase is ready unless it is on.
type waitingPhase struct{ on bool }

func (p *waitingPhase) Name() string               { return "waiting" }
func (p *waitingPhase) Enabled(phase.Request) bool { return true }
func (p *waitingPhase) Reconcile(context.Context, phase.Request) (phase.Result, error) {
	return phase.Result{Ready: !p.on, Message: "a moment", URLs: map[string]string{}, Unexposed: map[string]string{"web": "the Gateway refused its route"}}, nil
}
func (p *waitingPhase) Finalize(context.Context, phase.Request) (bool, error) { return true, nil }

// Why a public service has no URL is what the phase says, when it says so.
// The services are deployed all the same.
func TestAnUnexposedServiceSaysWhy(t *testing.T) {
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "shop-production"},
		Spec: v1alpha1.EnvironmentSpec{Kind: v1alpha1.KindProduction, Commit: "0123456789abcdef", ProjectRef: v1alpha1.ProjectReference{Namespace: "team", Name: "shop"},
			Stack: v1alpha1.Stack{Services: []v1alpha1.Service{{Name: "web", Type: v1alpha1.ServiceWeb, Image: "img:1", Port: 80, Public: true}}}}}
	project := &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "shop"}}
	deployed := false
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(project, env).WithStatusSubresource(env).WithInterceptorFuncs(interceptor.Funcs{
		Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
			deployed = deployed || obj.(interface{ UnstructuredContent() map[string]any }).UnstructuredContent()["kind"] == "Deployment"
			return nil
		},
	}).Build()
	phases := &phase.Registry{}
	phases.Register(&waitingPhase{})
	r := &EnvironmentReconciler{Client: c, APIReader: c, Phases: phases}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(env), env); err != nil {
		t.Fatal(err)
	}
	exposed := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionExposed)
	if !deployed || exposed == nil || exposed.Status != metav1.ConditionFalse || !strings.Contains(exposed.Message, "web: the Gateway refused its route") ||
		strings.Contains(exposed.Message, "exposure.mode") {
		t.Errorf("deployed = %v, Exposed = %+v", deployed, exposed)
	}
}

// The operator's logins are for its own pods. A pull request chooses the
// images of its services, and must not reach the operator's registry.
func TestServicesNeverGetTheOperatorsLogins(t *testing.T) {
	ctx := context.Background()
	login := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "operator", Name: "registry"}, Type: corev1.SecretTypeDockerConfigJson}
	copied := login.DeepCopy()
	copied.Namespace, copied.Name = "shop-pr-1", "image-pull--registry"
	copied.Labels = map[string]string{v1alpha1.LabelProjectSecret: "operator-image-pull"}
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(login, copied).Build()
	r := &EnvironmentReconciler{Client: c}
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "shop-pr-1"}, Spec: v1alpha1.EnvironmentSpec{Kind: v1alpha1.KindPreview}}
	names, _, err := r.copyPullSecrets(ctx, env, &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: "team"}})
	if err != nil || len(names) != 0 {
		t.Errorf("services are pulled with %v, %v; want no login", names, err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(copied), copied); err != nil {
		t.Errorf("the login of the operator's own pods was taken away: %v", err)
	}
}

// pollHost is a Git host with one pull request, open or closed, that is in
// no list of pull requests once closed.
type pollHost struct {
	source.Source
	comments []string
	open     bool
}

func (h *pollHost) pr() source.PullRequest {
	return source.PullRequest{Number: 12, HeadSHA: "abc", HeadRef: "x", Open: h.open, Collaborator: true}
}
func (h *pollHost) BranchHead(context.Context, string) (string, error) { return "0123456789", nil }
func (h *pollHost) LatestRelease(context.Context) (source.Release, error) {
	return source.Release{Tag: "v1", Commit: "0123456789"}, nil
}
func (h *pollHost) ReadFile(context.Context, string, string) ([]byte, error) {
	return []byte("services:\n  - {name: web, type: web, image: 'i:1', port: 80}\n"), nil
}
func (h *pollHost) ListPullRequests(context.Context) ([]source.PullRequest, error) {
	if h.open {
		return []source.PullRequest{h.pr()}, nil
	}
	return nil, nil
}
func (h *pollHost) PullRequest(context.Context, int) (source.PullRequest, error) { return h.pr(), nil }
func (h *pollHost) UpsertComment(_ context.Context, _ int, _, body string) error {
	h.comments = append(h.comments, body)
	return nil
}
func (h *pollHost) SetCommitStatus(context.Context, string, string, string, string, string) error {
	return nil
}

// A removal that needs a person keeps saying so, however often the Git host
// is polled meanwhile.
func TestAStuckRemovalStaysOnThePullRequest(t *testing.T) {
	for _, open := range []bool{false, true} {
		ctx := context.Background()
		project := &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "shop", Finalizers: []string{v1alpha1.Finalizer}}}
		project.Spec.Repository = v1alpha1.Repository{APIURL: "https://api.example.com", Owner: "o", Name: "r", CredentialsSecretRef: v1alpha1.SecretKeyRef{Name: "token", Key: "token"}}
		project.Spec.Production.Branch, project.Spec.StackFile = "main", "stack.yaml"
		if open {
			project.Spec.Previews.RequireLabel = "preview"
		}
		host := &pollHost{open: open}
		now := time.Now()
		r := &ProjectReconciler{OperatorNamespace: "team", DefaultPollInterval: 30 * time.Second, PollTimeout: time.Minute,
			Now: func() time.Time { return now }, states: map[client.ObjectKey]*projectState{},
			NewSource: func(*v1alpha1.Project, string) source.Source { return host }}
		env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: r.environmentName(project, v1alpha1.KindPreview, 12), Finalizers: []string{v1alpha1.Finalizer},
			Labels: map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue}},
			Spec: v1alpha1.EnvironmentSpec{ProjectRef: v1alpha1.ProjectReference{Namespace: "team", Name: "shop"}, Kind: v1alpha1.KindPreview, PullRequest: 12, Commit: "abc"}}
		c := fake.NewClientBuilder().WithScheme(Scheme()).WithStatusSubresource(project, env).
			WithObjects(project, env, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "token"}, Data: map[string][]byte{"token": []byte("t")}}).
			WithIndex(&v1alpha1.Environment{}, projectRefIndex, func(o client.Object) []string {
				ref := o.(*v1alpha1.Environment).Spec.ProjectRef
				return []string{ref.Namespace + "/" + ref.Name}
			}).Build()
		r.Client, r.APIReader = c, c
		run := func() {
			t.Helper()
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(project)}); err != nil {
				t.Fatal(err)
			}
		}
		run() // poll: the preview's deletion starts
		cur := &v1alpha1.Environment{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(env), cur); err != nil || cur.DeletionTimestamp.IsZero() {
			t.Fatalf("the preview is not being removed: %v", err)
		}
		setCondition(&cur.Status.Conditions, 0, v1alpha1.ConditionTerminating, metav1.ConditionTrue, v1alpha1.ReasonPhaseFailed, "destroy failed, set the annotation")
		if err := c.Status().Update(ctx, cur); err != nil {
			t.Fatal(err)
		}
		run() // the Environment changed, no poll due
		for range 3 {
			now = now.Add(31 * time.Second)
			run() // polls; the environment is stuck and unchanged
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(env), cur); err != nil {
			t.Fatal("env gone", err)
		}
		if last := host.comments[len(host.comments)-1]; !strings.Contains(last, "destroy failed") {
			t.Errorf("open=%v: the last comment is %q", open, last)
		}
	}
}

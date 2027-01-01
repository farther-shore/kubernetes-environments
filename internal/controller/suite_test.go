package controller_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/controller"
	"github.com/farther-shore/kubernetes-environments/internal/netguard"
	"github.com/farther-shore/kubernetes-environments/phase"
	"github.com/farther-shore/kubernetes-environments/phase/connection"
	dbphase "github.com/farther-shore/kubernetes-environments/phase/database"
	"github.com/farther-shore/kubernetes-environments/phase/example"
	"github.com/farther-shore/kubernetes-environments/phase/gateway"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
	"github.com/farther-shore/kubernetes-environments/test/fakegit"
	"github.com/farther-shore/kubernetes-environments/test/fakeplatform"
)

const (
	connectorImage    = "connector:test"
	operatorNamespace = "environments-system"
	owner             = "acme"
	stackFile         = "deploy/stack.yaml"
)

var (
	k8s      client.Client // talks straight to the API server, as an administrator
	asChart  client.Client // the manager's client: the chart's role, reads cached
	git      *fakegit.Server
	gitURL   string
	recorded = &recorder{}
)

// recorder notes the order phases were finalized in, per environment.
type recorder struct {
	mu     sync.Mutex
	events map[string][]string
}

// add records a call the first time it happens; phases are called again on
// every retry. detail is noted but does not make a call a new one.
func (r *recorder) add(environment, call, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.events == nil {
		r.events = map[string][]string{}
	}
	for _, seen := range r.events[environment] {
		if strings.HasPrefix(seen, call) {
			return
		}
	}
	r.events[environment] = append(r.events[environment], call+detail)
}

func (r *recorder) of(environment string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events[environment]...)
}

// recordingPhase is always ready; it exists to observe ordering.
type recordingPhase struct{ name string }

func (p recordingPhase) Name() string                   { return p.name }
func (p recordingPhase) Enabled(req phase.Request) bool { return len(req.Config.Raw) > 0 }
func (p recordingPhase) Reconcile(_ context.Context, req phase.Request) (phase.Result, error) {
	recorded.add(req.Environment.Name, "reconcile:"+p.name, "")
	return phase.Result{Ready: true, Env: map[string]string{"FROM_" + strings.ToUpper(p.name): "yes"}}, nil
}
func (p recordingPhase) Finalize(ctx context.Context, req phase.Request) (bool, error) {
	var ns corev1.Namespace
	err := req.Client.Get(ctx, client.ObjectKey{Name: req.Namespace}, &ns)
	if err == nil && ns.DeletionTimestamp.IsZero() {
		recorded.add(req.Environment.Name, "finalize:"+p.name, ":namespace-present")
	} else {
		recorded.add(req.Environment.Name, "finalize:"+p.name, ":namespace-gone")
	}
	return true, nil
}

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctrl.SetLogger(zap.New(zap.UseDevMode(true), zap.WriteTo(os.Stderr)))
	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "chart", "crds"), "testdata"},
		ErrorIfCRDPathMissing: true,
	}
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		// Not run through `make test`: fetch the control plane into ./bin.
		bin, _ := filepath.Abs(filepath.Join("..", "..", "bin"))
		testEnv.BinaryAssetsDirectory = bin
		testEnv.DownloadBinaryAssets = true
	}
	cfg, err := testEnv.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "starting the test control plane:", err)
		return 1
	}
	defer func() { _ = testEnv.Stop() }()

	git = fakegit.New()
	server := httptest.NewServer(git)
	defer server.Close()
	gitURL = server.URL

	scheme := controller.Scheme()
	if k8s, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// Tests act as an administrator. The operator acts as what the chart
	// makes it: a service account that may do what the chart's role says.
	operator, refusals, err := asTheChartsOperator(testEnv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	mgr, err := ctrl.NewManager(operator, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		Cache:   controller.CacheOptions(),
		Client:  controller.ClientOptions(),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	asChart = mgr.GetClient()
	platform = fakeplatform.New()
	platformServer := httptest.NewServer(platform)
	defer platformServer.Close()
	platformURL = platformServer.URL
	database = fakedb.New(fakedb.Options{NeonToken: neonToken, SupabaseToken: supabaseToken})
	databaseServer := httptest.NewServer(database)
	defer databaseServer.Close()
	databaseURL = databaseServer.URL

	// The fakes listen on this machine, over plain HTTP: the operator is
	// told that this one address is allowed, as a cluster's operator is
	// told about a Git host inside its network.
	guard := &netguard.Policy{AllowInsecure: true, AllowedHosts: []string{"127.0.0.1"}}
	// The same phases, in the same order, as cmd/manager registers them;
	// the rest only exist to observe.
	phases := &phase.Registry{}
	phases.Register(dbphase.New(dbphase.Options{Guard: guard}))
	phases.Register(connection.New(connection.Options{
		Image: connectorImage, HelperImage: "helper:test", APIURL: platformURL,
		Namespace: connectorNamespace, Logs: sim, RetryAfter: time.Second,
	}))
	phases.Register(gateway.Phase{})
	phases.Register(recordingPhase{name: "first"})
	phases.Register(example.Phase{})
	phases.Register(recordingPhase{name: "last"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = controller.Setup(ctx, mgr, controller.Config{
		Namespace: operatorNamespace,
		// Tests ask for a poll explicitly, so every step is deterministic.
		DefaultPollInterval: time.Hour,
		AllowInternetEgress: true,
		// As on a cluster where only administrators create Projects.
		TrustProjects: true,
		Phases:        phases,
		Guard:         guard,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	go func() {
		if err := mgr.Start(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "manager stopped:", err)
		}
	}()
	go finalizeNamespaces(ctx)
	go sim.run(ctx)
	for _, name := range []string{operatorNamespace, "team-a", "team-b"} {
		if err := k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	code := m.Run()
	if list := refusals.all(); len(list) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: the operator tried what the chart's role (chart/templates/rbac.yaml) does not let it do:\n  %s\n", strings.Join(list, "\n  "))
		return 1
	}
	return code
}

// finalizeNamespaces stands in for the namespace controller, which the test
// control plane does not run: it lets namespaces that are being deleted go.
func finalizeNamespaces(ctx context.Context) {
	for ctx.Err() == nil {
		var list corev1.NamespaceList
		if err := k8s.List(ctx, &list); err == nil {
			for i := range list.Items {
				ns := &list.Items[i]
				if !ns.DeletionTimestamp.IsZero() && len(ns.Spec.Finalizers) > 0 {
					ns.Spec.Finalizers = nil
					_ = k8s.SubResource("finalize").Update(ctx, ns)
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// ---- helpers ----

var ctx = context.Background()

func eventually(t *testing.T, what string, check func() error) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var err error
	for time.Now().Before(deadline) {
		if err = check(); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: %v", what, err)
}

// consistently fails if check ever errors during a short window.
func consistently(t *testing.T, what string, check func() error) {
	t.Helper()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if err := check(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func stackYAML(services ...string) map[string]string {
	return map[string]string{stackFile: "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n" + strings.Join(services, "")}
}

func web(name string, extra ...string) string {
	return fmt.Sprintf("  - name: %s\n    image: \"registry.example.com/%s:{{ .ShortCommit }}\"\n    port: 8080\n%s", name, name, strings.Join(extra, ""))
}

func worker(name string) string {
	return fmt.Sprintf("  - name: %s\n    type: worker\n    image: registry.example.com/%s:1\n", name, name)
}

// project is a Project under test with its own repository on the fake host.
type project struct {
	t    *testing.T
	repo string
	obj  *v1alpha1.Project
}

// newProject commits main, publishes a release of it so that production goes
// out, lets configure adjust the spec and creates the Project. Everything is
// cleaned up with the test.
func newProject(t *testing.T, namespace, name string, main map[string]string, configure func(*v1alpha1.ProjectSpec)) *project {
	t.Helper()
	return makeProject(t, namespace, name, main, true, configure)
}

// unreleasedProject is newProject for a repository nobody has released yet.
func unreleasedProject(t *testing.T, namespace, name string, main map[string]string, configure func(*v1alpha1.ProjectSpec)) *project {
	t.Helper()
	return makeProject(t, namespace, name, main, false, configure)
}

func makeProject(t *testing.T, namespace, name string, main map[string]string, released bool, configure func(*v1alpha1.ProjectSpec)) *project {
	t.Helper()
	repo := strings.ToLower(strings.NewReplacer("/", "-", "_", "-").Replace(t.Name())) + "-" + namespace + "-" + name
	git.Commit(owner, repo, "main", main)
	p := &project{t: t, repo: repo}
	if released {
		p.release()
	}
	p.obj = &v1alpha1.Project{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: v1alpha1.ProjectSpec{Repository: v1alpha1.Repository{
			Owner: owner, Name: repo, APIURL: gitURL,
			CredentialsSecretRef: v1alpha1.SecretKeyRef{Name: name + "-token"},
		}},
	}
	if configure != nil {
		configure(&p.obj.Spec)
	}
	token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name + "-token"}, StringData: map[string]string{"token": "t0ken"}}
	if err := k8s.Create(ctx, token); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Create(ctx, p.obj); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Leave nothing behind, production included.
		_ = k8s.Delete(ctx, p.obj)
		var envs v1alpha1.EnvironmentList
		_ = k8s.List(ctx, &envs)
		for i := range envs.Items {
			if envs.Items[i].Spec.ProjectRef == (v1alpha1.ProjectReference{Namespace: namespace, Name: name}) {
				_ = k8s.Delete(ctx, &envs.Items[i])
			}
		}
		eventually(t, "project "+name+" to be deleted", func() error {
			err := k8s.Get(ctx, client.ObjectKeyFromObject(p.obj), &v1alpha1.Project{})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("still there (%v)", err)
		})
		_ = k8s.Delete(ctx, token)
	})
	return p
}

// sync makes the operator poll the Git host now.
func (p *project) sync() {
	p.t.Helper()
	eventually(p.t, "sync request", func() error {
		current := &v1alpha1.Project{}
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(p.obj), current); err != nil {
			return err
		}
		before := current.DeepCopy()
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		current.Annotations[v1alpha1.AnnotationSyncRequested] = fmt.Sprint(time.Now().UnixNano())
		return k8s.Patch(ctx, current, client.MergeFrom(before))
	})
}

func (p *project) update(change func(*v1alpha1.ProjectSpec)) {
	p.t.Helper()
	eventually(p.t, "project update", func() error {
		current := &v1alpha1.Project{}
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(p.obj), current); err != nil {
			return err
		}
		change(&current.Spec)
		return k8s.Update(ctx, current)
	})
}

// release publishes a release of the newest commit of main and returns its tag.
func (p *project) release() string {
	tag := fmt.Sprintf("v%d", releases.Add(1))
	git.Release(owner, p.repo, fakegit.Release{Tag: tag})
	return tag
}

// releases numbers the releases the tests publish.
var releases atomic.Int64

func (p *project) pr(number int, files map[string]string, labels ...string) string {
	return git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: number, Files: files, Labels: labels})
}

func (p *project) state() fakegit.State { return git.State(owner, p.repo) }

// comment returns the operator's comment on a pull request.
func (p *project) comment(number int) string {
	marker := controller.CommentMarker(p.obj)
	found := ""
	for _, body := range p.state().Comments[number] {
		if strings.Contains(body, marker) {
			if found != "" {
				p.t.Fatalf("pull request %d has more than one operator comment", number)
			}
			found = body
		}
	}
	return found
}

func (p *project) waitForComment(number int, fragments ...string) {
	p.t.Helper()
	eventually(p.t, fmt.Sprintf("comment on pull request %d", number), func() error {
		body := p.comment(number)
		for _, fragment := range fragments {
			if !strings.Contains(body, fragment) {
				return fmt.Errorf("comment does not contain %q:\n%s", fragment, body)
			}
		}
		return nil
	})
}

func (p *project) waitForStatus(sha, statusContext, state string, fragment string) {
	p.t.Helper()
	eventually(p.t, fmt.Sprintf("%s=%s on %.7s", statusContext, state, sha), func() error {
		got, ok := p.state().Latest(sha, statusContext)
		if !ok || got.State != state || !strings.Contains(got.Description, fragment) {
			return fmt.Errorf("latest is %+v", got)
		}
		return nil
	})
}

func getEnvironment(name string) (*v1alpha1.Environment, error) {
	env := &v1alpha1.Environment{}
	return env, k8s.Get(ctx, client.ObjectKey{Name: name}, env)
}

func waitForEnvironment(t *testing.T, name string, check func(*v1alpha1.Environment) error) *v1alpha1.Environment {
	t.Helper()
	var env *v1alpha1.Environment
	eventually(t, "environment "+name, func() error {
		var err error
		if env, err = getEnvironment(name); err != nil {
			return err
		}
		if check != nil {
			return check(env)
		}
		return nil
	})
	return env
}

func waitForNoEnvironment(t *testing.T, name string) {
	t.Helper()
	eventually(t, "environment "+name+" to be gone", func() error {
		if _, err := getEnvironment(name); !apierrors.IsNotFound(err) {
			return fmt.Errorf("still there (%v)", err)
		}
		var ns corev1.Namespace
		if err := k8s.Get(ctx, client.ObjectKey{Name: name}, &ns); !apierrors.IsNotFound(err) {
			return fmt.Errorf("namespace still there (%v)", err)
		}
		return nil
	})
}

func atCommit(sha string) func(*v1alpha1.Environment) error {
	return func(env *v1alpha1.Environment) error {
		if env.Spec.Commit != sha {
			return fmt.Errorf("at commit %.7s, want %.7s", env.Spec.Commit, sha)
		}
		return nil
	}
}

func inPhase(want v1alpha1.EnvironmentPhase) func(*v1alpha1.Environment) error {
	return func(env *v1alpha1.Environment) error {
		if env.Status.Phase != want {
			return fmt.Errorf("phase is %q, want %q; conditions: %s", env.Status.Phase, want, conditions(env))
		}
		return nil
	}
}

func hasCondition(conditionType string, status metav1.ConditionStatus, fragment string) func(*v1alpha1.Environment) error {
	return func(env *v1alpha1.Environment) error {
		c := meta.FindStatusCondition(env.Status.Conditions, conditionType)
		if c == nil || c.Status != status || !strings.Contains(c.Message, fragment) {
			return fmt.Errorf("want %s=%s containing %q; conditions: %s", conditionType, status, fragment, conditions(env))
		}
		return nil
	}
}

func conditions(env *v1alpha1.Environment) string {
	data, _ := json.Marshal(env.Status.Conditions)
	return string(data)
}

func deployments(t *testing.T, namespace string) map[string]*appsv1.Deployment {
	t.Helper()
	var list appsv1.DeploymentList
	if err := k8s.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	out := map[string]*appsv1.Deployment{}
	for i := range list.Items {
		out[list.Items[i].Name] = &list.Items[i]
	}
	return out
}

func waitForDeployments(t *testing.T, namespace string, names ...string) map[string]*appsv1.Deployment {
	t.Helper()
	sort.Strings(names)
	var got map[string]*appsv1.Deployment
	eventually(t, fmt.Sprintf("deployments %v in %s", names, namespace), func() error {
		got = deployments(t, namespace)
		var have []string
		for name := range got {
			have = append(have, name)
		}
		sort.Strings(have)
		if strings.Join(have, ",") != strings.Join(names, ",") {
			return fmt.Errorf("have %v", have)
		}
		return nil
	})
	return got
}

// rollOut plays the part of the Deployment controller and kubelet, which the
// test control plane does not run: it reports every Deployment as available.
func rollOut(t *testing.T, namespace string) {
	t.Helper()
	for _, d := range deployments(t, namespace) {
		if d.Labels[v1alpha1.LabelComponent] != "" {
			continue // a connector: the simulator decides when it is up
		}
		// The operator may change the Deployment at the same moment. Like the
		// real controller, look again then.
		err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(d), d); err != nil {
				return client.IgnoreNotFound(err)
			}
			want := int32(1)
			if d.Spec.Replicas != nil {
				want = *d.Spec.Replicas
			}
			d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: want, UpdatedReplicas: want, ReadyReplicas: want, AvailableReplicas: want}
			return client.IgnoreNotFound(k8s.Status().Update(ctx, d))
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// waitUntilReady rolls out whatever the environment deploys until it is Ready.
func waitUntilReady(t *testing.T, name string) *v1alpha1.Environment {
	t.Helper()
	var env *v1alpha1.Environment
	eventually(t, "environment "+name+" to be Ready", func() error {
		rollOut(t, name)
		var err error
		if env, err = getEnvironment(name); err != nil {
			return err
		}
		if err := inPhase(v1alpha1.PhaseReady)(env); err != nil {
			return err
		}
		if env.Status.ObservedCommit != env.Spec.Commit {
			return fmt.Errorf("status is for commit %.7s, spec is at %.7s", env.Status.ObservedCommit, env.Spec.Commit)
		}
		return nil
	})
	return env
}

func raw(t *testing.T, v any) runtime.RawExtension {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return runtime.RawExtension{Raw: data}
}

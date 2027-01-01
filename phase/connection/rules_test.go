package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/phase"
	"github.com/farther-shore/kubernetes-environments/test/fakeconnector"
	"github.com/farther-shore/kubernetes-environments/test/fakeplatform"
)

// These tests run the rules of one environment against the fake platform,
// whose rule API answers the way the real one does. The connector Jobs the
// phase creates are played by the fake connector, which prints what the
// real one prints.

type memoryLogs map[string]string

func (m memoryLogs) Tail(_ context.Context, namespace, pod, _ string, _ int64) (string, error) {
	return m[namespace+"/"+pod], nil
}

// applyByReplacing stands in for server-side apply, which the fake client
// cannot do for built-in kinds: the object is created, or replaced whole.
func applyByReplacing(ctx context.Context, c client.WithWatch, config runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
	raw, err := json.Marshal(config)
	if err != nil {
		return err
	}
	u := &unstructured.Unstructured{}
	if err := u.UnmarshalJSON(raw); err != nil {
		return err
	}
	current := u.NewEmptyInstance().(*unstructured.Unstructured)
	err = c.Get(ctx, client.ObjectKeyFromObject(u), current)
	if apierrors.IsNotFound(err) {
		return c.Create(ctx, u)
	}
	if err != nil {
		return err
	}
	u.SetResourceVersion(current.GetResourceVersion())
	return c.Update(ctx, u)
}

type rulesWorld struct {
	t        *testing.T
	platform *fakeplatform.Server
	url      string
	c        client.Client
	logs     memoryLogs
	state    *phase.MemoryState
	env      *v1alpha1.Environment
	project  *v1alpha1.Project
	cfg      Config
	now      time.Time
	notes    []string
}

const (
	testKey     = "fsk_shop"
	testNetwork = "net_office"
)

// newRulesWorld is a business "shop" with a network, and one environment
// whose service "api" serves the backend "api" in network mode.
func newRulesWorld(t *testing.T, kind v1alpha1.EnvironmentKind) *rulesWorld {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	platform := fakeplatform.New()
	server := httptest.NewServer(platform)
	t.Cleanup(server.Close)
	platform.AddBusiness("shop", testKey)
	platform.AddNetwork(testNetwork, "office")

	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "shop-production", UID: "env-uid"}, Spec: v1alpha1.EnvironmentSpec{
		Kind: kind, ProjectRef: v1alpha1.ProjectReference{Namespace: "team", Name: "shop"},
		Stack: v1alpha1.Stack{Services: []v1alpha1.Service{{Name: "api", Type: v1alpha1.ServiceWeb, Image: "api:1", Port: 8080}}},
	}}
	if kind == v1alpha1.KindPreview {
		env.Name, env.Spec.PullRequest = "shop-pr-12", 12
	}
	w := &rulesWorld{
		t: t, platform: platform, url: server.URL, logs: memoryLogs{}, state: &phase.MemoryState{}, env: env,
		project: &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "shop"}},
		now:     time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
		cfg: Config{
			Previews: ModeConfig{Mode: ModeNetwork},
			Backends: []Backend{{Backend: "api", Service: "api"}},
			Network:  &Network{Name: "office", ID: testNetwork},
		},
	}
	w.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(env).WithInterceptorFuncs(interceptor.Funcs{Apply: applyByReplacing}).Build()
	w.setKey(testKey)
	return w
}

// setKey puts a secret key in the environment, as the operator does when
// the Secret the Project names changes.
func (w *rulesWorld) setKey(key string) {
	w.t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: w.env.Name, Name: v1alpha1.BusinessSecretName},
		Data: map[string][]byte{v1alpha1.BusinessSecretKey: []byte(key)}}
	if err := w.c.Update(context.Background(), secret); err != nil {
		if err := w.c.Create(context.Background(), secret); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *rulesWorld) request() phase.Request {
	raw, _ := json.Marshal(w.cfg)
	return phase.Request{Client: w.c, Project: w.project, Environment: w.env, Namespace: w.env.Name,
		Config: runtime.RawExtension{Raw: raw}, State: w.state}
}

func (w *rulesWorld) phase() Phase {
	return New(Options{Namespace: "connectors", Image: "registry.example.test/connector:1", APIURL: w.url, Logs: w.logs,
		RetryAfter: time.Hour, Now: func() time.Time { return w.now }})
}

func (w *rulesWorld) work() *work {
	w.t.Helper()
	work, problem := w.phase().load(context.Background(), w.request())
	if problem != nil {
		w.t.Fatalf("configuration: %s", problem.message)
	}
	return work
}

// runJobs plays every Job that has not finished: it runs the fake connector
// with the Job's arguments and the environment's key, and leaves a pod with
// what it printed. It reports whether it ran any.
func (w *rulesWorld) runJobs() bool {
	w.t.Helper()
	ctx := context.Background()
	var jobs batchv1.JobList
	if err := w.c.List(ctx, &jobs, client.InNamespace(w.env.Name)); err != nil {
		w.t.Fatal(err)
	}
	ran := false
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if phase.StateOf(job) != phase.JobRunning {
			continue
		}
		ran = true
		container := job.Spec.Template.Spec.Containers[0]
		key, _ := phase.SecretData(ctx, w.c, w.env.Name, v1alpha1.BusinessSecretName)
		values := map[string]string{"FS_SECRET_KEY": string(key[v1alpha1.BusinessSecretKey])}
		for _, e := range container.Env {
			if e.ValueFrom == nil {
				values[e.Name] = e.Value
			}
		}
		var out bytes.Buffer
		exit := fakeconnector.Run(ctx, fakeconnector.Options{
			Args: container.Args, Getenv: func(name string) string { return values[name] }, Stdout: &out, Stderr: &out,
			ReadFile: func(path string) ([]byte, error) {
				records, err := phase.ConfigMapData(ctx, w.c, w.env.Name, stateName)
				if err != nil {
					return nil, err
				}
				record, ok := records[strings.TrimPrefix(path, ruleMount+"/")]
				if !ok {
					return nil, fmt.Errorf("no such file %s", path)
				}
				return []byte(record), nil
			},
		})
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: w.env.Name, Name: job.Name, Labels: map[string]string{"job-name": job.Name}}}
		_ = w.c.Delete(ctx, pod)
		if err := w.c.Create(ctx, pod); err != nil {
			w.t.Fatal(err)
		}
		w.logs[w.env.Name+"/"+pod.Name] = out.String()
		condition := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}
		if exit != 0 {
			condition.Type = batchv1.JobFailed
		}
		job.Status.Conditions = []batchv1.JobCondition{condition}
		if err := w.c.Status().Update(ctx, job); err != nil {
			w.t.Fatal(err)
		}
	}
	return ran
}

// retry removes the Jobs that failed, as the operator does once RetryAfter
// has passed, so that the next call runs them again.
func (w *rulesWorld) retry() {
	w.t.Helper()
	var jobs batchv1.JobList
	if err := w.c.List(context.Background(), &jobs, client.InNamespace(w.env.Name)); err != nil {
		w.t.Fatal(err)
	}
	for i := range jobs.Items {
		if phase.StateOf(&jobs.Items[i]) == phase.JobFailed {
			_ = w.c.Delete(context.Background(), &jobs.Items[i])
		}
	}
}

// settle calls step, playing the Jobs it creates, until nothing changes any
// more, and returns what the last call said.
func (w *rulesWorld) settle(step func() (*waiting, error)) *waiting {
	w.t.Helper()
	last := "\x00"
	for range 40 {
		problem, err := step()
		if err != nil {
			w.t.Fatal(err)
		}
		ran := w.runJobs()
		message := ""
		if problem != nil {
			message = problem.message
		}
		if !ran && message == last {
			return problem
		}
		last = message
	}
	w.t.Fatal("the rules never settled")
	return nil
}

// reconcile brings the environment's rules up to date.
func (w *rulesWorld) reconcile() *waiting {
	w.t.Helper()
	return w.settle(func() (*waiting, error) {
		work := w.work()
		problem, err := work.ensureRules()
		w.notes = append(w.notes, work.notes...)
		return problem, err
	})
}

// teardown deletes the environment and returns how that ended.
func (w *rulesWorld) teardown() phase.Teardown {
	w.t.Helper()
	var result phase.Teardown
	w.settle(func() (*waiting, error) {
		var err error
		result, err = w.phase().Teardown(context.Background(), w.request())
		w.notes = append(w.notes, result.Notes...)
		if result.Done {
			return nil, err
		}
		return &waiting{message: result.Message, failed: result.Failed}, err
	})
	return result
}

func (w *rulesWorld) rules() []fakeplatform.Rule { return w.platform.State().Rules }

func (w *rulesWorld) mustBeReady(what string) {
	w.t.Helper()
	if problem := w.reconcile(); problem != nil {
		w.t.Fatalf("%s: not ready: %s", what, problem.message)
	}
}

// later moves the clock past the time a registered rule is trusted for.
func (w *rulesWorld) later() { w.now = w.now.Add(11 * time.Minute) }

func TestRulesAreRegisteredOnceAndRemovedOnTeardown(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	w.mustBeReady("first registration")
	rules := w.rules()
	if len(rules) != 1 || rules[0].Target != "http://api.shop-production.svc.cluster.local:8080" || rules[0].Environment != "production" {
		t.Fatalf("rules = %+v", rules)
	}
	// Nothing is asked of the platform while the rule is trusted.
	asked := w.platform.State().Prepared
	w.mustBeReady("second look")
	if got := w.platform.State().Prepared; got != asked {
		t.Errorf("the platform was asked again at once: %d requests, want %d", got, asked)
	}
	if done := w.teardown(); !done.Done || len(done.Notes) != 0 {
		t.Fatalf("teardown = %+v", done)
	}
	if state := w.platform.State(); len(state.Rules) != 0 || len(state.Removed) != 1 || state.Refused != 0 {
		t.Errorf("after teardown: %+v", state)
	}
}

// The platform has no "not found" answer: removing a rule that is already
// gone is refused with IDENTITY_MISMATCH. That must not keep an environment
// from being deleted.
// A rule can be registered before its network carries anything. Until Farther
// Shore says that requests reach it, the environment is not ready.
func TestARegisteredRuleIsNotReadyUntilRequestsReachIt(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	w.platform.SetNetworkServing(testNetwork, false)
	for _, moment := range []string{"registered", "looked at again at once"} {
		problem := w.reconcile()
		if problem == nil || problem.failed || !problem.passing || problem.after <= 0 || !strings.Contains(problem.message, "requests do not reach backend \"api\" yet") {
			t.Fatalf("%s: %+v, want it to wait for the network", moment, problem)
		}
	}
	asked := w.platform.State().Prepared
	if asked != 1 {
		t.Fatalf("asked %d times without any time passing", asked)
	}
	w.now = w.now.Add(servingCheck)
	if problem := w.reconcile(); problem == nil {
		t.Fatal("ready while the network carries nothing")
	}
	w.platform.SetNetworkServing(testNetwork, true)
	w.now = w.now.Add(servingCheck)
	w.mustBeReady("the network is set up")
	if rules := w.rules(); len(rules) != 1 {
		t.Fatalf("rules = %+v", rules)
	}
	// A record from a platform that does not say counts as serving.
	if !ruleServing(`{"ruleId":"rule_1"}`) || ruleServing(`{"data":{"ruleId":"rule_1","serving":false}}`) {
		t.Error("ruleServing reads the record wrongly")
	}
}

func TestARuleThatIsAlreadyGoneLetsTheEnvironmentBeDeleted(t *testing.T) {
	for name, remove := range map[string]func(w *rulesWorld){
		"removed by hand":             func(w *rulesWorld) { w.platform.RemoveRule(w.rules()[0].ID) },
		"its environment was deleted": func(w *rulesWorld) { w.platform.RemoveEnvironment("shop", "pr-12") },
		"its environment was replaced": func(w *rulesWorld) {
			w.platform.RemoveEnvironment("shop", "pr-12")
			w.platform.AddEnvironment("shop", "pr-12")
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newRulesWorld(t, v1alpha1.KindPreview)
			w.platform.AddEnvironment("shop", "pr-12")
			w.mustBeReady("registration")
			remove(w)
			done := w.teardown()
			if !done.Done {
				t.Fatalf("the environment cannot be deleted: %s", done.Message)
			}
			if len(done.Notes) != 0 {
				t.Errorf("notes = %v, want none: the key is the one that registered the rule", done.Notes)
			}
			if rules := w.rules(); len(rules) != 0 {
				t.Errorf("rules left on the platform: %+v", rules)
			}
		})
	}
}

// Rotating the business key removes, on the platform, every rule the old
// key created. The operator registers them again with the new key, and does
// not call the environment ready while the rule is missing.
func TestARotatedKeyRegistersTheRuleAgain(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	w.mustBeReady("registration")
	first := w.rules()[0].ID

	w.platform.RotateKey(testKey, "fsk_shop_2")
	if rules := w.rules(); len(rules) != 0 {
		t.Fatalf("the fake platform kept the rule of a rotated key: %+v", rules)
	}
	// The Secret still holds the old key. The operator finds out the next
	// time it asks, and says what is wrong.
	w.later()
	problem := w.reconcile()
	if problem == nil || !strings.Contains(problem.message, "does not accept the business's secret key") {
		t.Fatalf("with a revoked key and no rule the environment is reported as: %+v", problem)
	}
	// The new key arrives: the rule is registered again, at once.
	w.setKey("fsk_shop_2")
	w.retry()
	w.mustBeReady("after the new key arrived")
	rules := w.rules()
	if len(rules) != 1 || rules[0].ID == first {
		t.Fatalf("rules after rotation = %+v, want one new rule", rules)
	}
	// And it can be removed with the new key.
	if done := w.teardown(); !done.Done {
		t.Fatalf("teardown after rotation: %s", done.Message)
	}
	if rules := w.rules(); len(rules) != 0 {
		t.Errorf("rules left: %+v", rules)
	}
}

// The same, when the Secret is updated before the operator has looked:
// the changed key alone makes it register again, without waiting.
func TestAChangedKeyAloneRegistersTheRuleAgain(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	w.mustBeReady("registration")
	w.platform.RotateKey(testKey, "fsk_shop_2")
	w.setKey("fsk_shop_2")
	w.mustBeReady("after rotation")
	if rules := w.rules(); len(rules) != 1 {
		t.Fatalf("rules after rotation = %+v", rules)
	}
}

// A key rotated just before the environment is deleted: the rule on record
// went with the old key, and the environment must still go.
func TestARotatedKeyDoesNotBlockDeletion(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	w.mustBeReady("registration")
	w.platform.RotateKey(testKey, "fsk_shop_2")
	w.setKey("fsk_shop_2")
	if done := w.teardown(); !done.Done {
		t.Fatalf("teardown: %s", done.Message)
	}
	if rules := w.rules(); len(rules) != 0 {
		t.Errorf("rules left: %+v", rules)
	}
}

// A rule removed on the platform, by a person or with anything it depends
// on, comes back by itself.
func TestARuleThatWentMissingIsRegisteredAgain(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	w.mustBeReady("registration")
	first := w.rules()[0].ID
	w.platform.RemoveRule(first)
	w.later()
	w.mustBeReady("after the rule went missing")
	rules := w.rules()
	if len(rules) != 1 || rules[0].ID == first {
		t.Fatalf("rules = %+v, want the rule registered again", rules)
	}
	// What is on record is the new rule: that is the one teardown removes.
	if done := w.teardown(); !done.Done || len(w.rules()) != 0 {
		t.Fatalf("teardown = %+v, rules %+v", done, w.rules())
	}
}

// Another key of the same business that is still valid did not create the
// rule and cannot remove it. The rule is still there: it is never taken
// for removed, and the person is told how to remove it.
func TestARuleOfAnotherValidKeyIsNotTakenForRemoved(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	w.mustBeReady("registration")
	rule := w.rules()[0]
	w.platform.AddKey("shop", "fsk_shop_other", fakeplatform.DefaultOperations...)
	w.setKey("fsk_shop_other")

	problem := w.reconcile()
	if problem == nil || !strings.Contains(problem.message, "registered with another secret key") {
		t.Fatalf("with another key the environment is reported as: %+v", problem)
	}
	done := w.teardown()
	// Being signed in is not enough to remove it: that key is, or its end.
	if done.Done || !done.Failed || !strings.Contains(done.Message, "did not register") ||
		!strings.Contains(done.Message, "farthershore backends keys revoke") ||
		!strings.Contains(done.Message, "farthershore networks rules remove --network "+testNetwork+" --rule "+rule.ID) {
		t.Fatalf("teardown with another key = %+v", done)
	}
	if rules := w.rules(); len(rules) != 1 || rules[0].ID != rule.ID {
		t.Errorf("the rule was touched: %+v", rules)
	}
	// A person may still say to go on without it.
	w.env.Annotations = map[string]string{AnnotationSkipCleanup: "true"}
	if done := w.teardown(); !done.Done || len(done.Notes) == 0 {
		t.Fatalf("teardown with the annotation = %+v", done)
	}
}

// The rules of a network that was deleted cannot be removed, or shown to be
// gone. The way out the message names must work while the environment lives
// on, or production never deploys again. A removal that works is still made.
func TestLeavingADeletedNetworkBehind(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	w.mustBeReady("registration")
	rule := w.rules()[0]
	w.platform.RemoveNetwork(testNetwork)
	w.platform.AddNetwork("net_new", "office")
	w.cfg.Network.ID = "net_new"
	problem := w.reconcile()
	if problem == nil || !problem.failed || !strings.Contains(problem.message, AnnotationSkipCleanup) {
		t.Fatalf("with the old network gone: %+v", problem)
	}

	w.env.Annotations = map[string]string{AnnotationSkipCleanup: "true"}
	w.mustBeReady("with the annotation")
	rules := w.rules()
	if len(rules) != 1 || rules[0].Network != "net_new" {
		t.Fatalf("rules = %+v, want one on the new network", rules)
	}
	if notes := strings.Join(w.notes, "\n"); !strings.Contains(notes, removeCommand(testNetwork, rule.ID)) {
		t.Errorf("notes = %q, want how to remove the old rule", notes)
	}

	w.env.Spec.Stack.Services[0].Port = 9090
	w.mustBeReady("after the port changed, with the annotation left on")
	if rules := w.rules(); len(rules) != 1 || !strings.HasSuffix(rules[0].Target, ":9090") {
		t.Errorf("rules = %+v, want the earlier one removed", rules)
	}
}

// A key of another business must never make the first business's rule look
// removed, and whatever the look registered for the other business goes.
func TestAKeyOfAnotherBusinessDoesNotHideTheRule(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	w.mustBeReady("registration")
	rule := w.rules()[0]
	w.platform.AddBusiness("blog", "fsk_blog")
	w.setKey("fsk_blog")

	done := w.teardown()
	if done.Done || !done.Failed || !strings.Contains(done.Message, "another business") || !strings.Contains(done.Message, rule.ID) {
		t.Fatalf("teardown with another business's key = %+v", done)
	}
	rules := w.rules()
	if len(rules) != 1 || rules[0].ID != rule.ID || rules[0].Business != "shop" {
		t.Errorf("rules = %+v, want shop's rule alone", rules)
	}
	// The right key again: the rule is removed and the environment goes.
	w.setKey(testKey)
	w.retry()
	if done := w.teardown(); !done.Done || len(w.rules()) != 0 {
		t.Fatalf("teardown with the right key = %+v, rules %+v", done, w.rules())
	}
}

// A rule exists from the moment its Job succeeds. An environment deleted
// before the operator read what that Job printed must not leave it behind.
func TestARuleWhoseJobWasNeverReadIsStillRemoved(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	if problem, err := w.work().ensureRules(); err != nil || problem == nil {
		t.Fatalf("first call = %+v, %v", problem, err)
	}
	w.runJobs() // the rule is on the platform; nobody has read the result
	if rules := w.rules(); len(rules) != 1 {
		t.Fatalf("rules = %+v", rules)
	}
	if done := w.teardown(); !done.Done {
		t.Fatalf("teardown: %s", done.Message)
	}
	if rules := w.rules(); len(rules) != 0 {
		t.Errorf("the rule was left on the platform, pointing at a namespace that is gone: %+v", rules)
	}
}

// The same window, with the service's port changed: the first rule has to
// go before the second is accepted, or the platform refuses it for good.
func TestATargetChangedBeforeTheJobWasReadDoesNotConflict(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	if _, err := w.work().ensureRules(); err != nil {
		t.Fatal(err)
	}
	w.runJobs()
	w.env.Spec.Stack.Services[0].Port = 9090
	w.mustBeReady("after the port changed")
	rules := w.rules()
	if len(rules) != 1 || !strings.HasSuffix(rules[0].Target, ":9090") {
		t.Fatalf("rules = %+v, want one rule for the new port", rules)
	}
}

// The platform's real answers for an environment that does not exist yet,
// one that is not active, and a key that may not change rules.
func TestRefusalsAreExplainedInPlainWords(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindPreview)
	problem := w.reconcile()
	if problem == nil || problem.failed || !strings.Contains(problem.message, `waiting for environment "pr-12" to exist on Farther Shore`) {
		t.Fatalf("before the environment exists: %+v", problem)
	}
	w.platform.AddEnvironment("shop", "pr-12")
	w.platform.SetEnvironmentActive("shop", "pr-12", false)
	w.retry()
	if problem := w.reconcile(); problem == nil || !strings.Contains(problem.message, `waiting for environment "pr-12" to be active`) {
		t.Fatalf("while the environment is not active: %+v", problem)
	}
	w.platform.SetEnvironmentActive("shop", "pr-12", true)
	w.retry()
	w.mustBeReady("once the environment is active")

	// A key created without naming operations lacks `tunnel`.
	other := newRulesWorld(t, v1alpha1.KindProduction)
	other.platform.AddKey("shop", "fsk_plain", "gateway_verification", "metering", "health")
	other.setKey("fsk_plain")
	problem = other.reconcile()
	if problem == nil || !strings.Contains(problem.message, "lacks the `tunnel` operation") || !strings.Contains(problem.message, "--operations "+KeyOperations) {
		t.Fatalf("with a key that lacks tunnel: %+v", problem)
	}
	if strings.HasSuffix(strings.TrimSpace(problem.message), "}") {
		t.Errorf("the message is the end of a JSON document: %q", problem.message)
	}
	// The same key cannot remove a rule either, and the reason is said.
	registered := newRulesWorld(t, v1alpha1.KindProduction)
	registered.mustBeReady("registration")
	registered.platform.AddKey("shop", "fsk_plain", "health")
	registered.setKey("fsk_plain")
	done := registered.teardown()
	if done.Done || !strings.Contains(done.Message, "lacks the `tunnel` operation") || strings.Contains(done.Message, ": }") {
		t.Fatalf("teardown with a key that lacks tunnel = %+v", done)
	}
}

// A connector image that cannot be pulled is said to be that, with what to
// do about it, instead of "talking to Farther Shore" for ever.
func TestAnImageThatCannotBePulledIsReported(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	if _, err := w.work().ensureRules(); err != nil {
		t.Fatal(err)
	}
	var jobs batchv1.JobList
	if err := w.c.List(context.Background(), &jobs, client.InNamespace(w.env.Name)); err != nil || len(jobs.Items) != 1 {
		t.Fatalf("jobs = %d, %v", len(jobs.Items), err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: w.env.Name, Name: "rule-pod", Labels: map[string]string{"job-name": jobs.Items[0].Name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "rule", State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"},
		}}}},
	}
	if err := w.c.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	problem, err := w.work().ensureRules()
	if err != nil || problem == nil || !problem.failed {
		t.Fatalf("with an image that cannot be pulled: %+v, %v", problem, err)
	}
	for _, want := range []string{`"registry.example.test/connector:1" cannot be pulled (ImagePullBackOff)`, "copy the released image", "connection.image"} {
		if !strings.Contains(problem.message, want) {
			t.Errorf("message %q does not say %q", problem.message, want)
		}
	}

	// The operator's own image is not the connector's: it is named as it is.
	pod.Spec.Containers = []corev1.Container{{Name: "rule", Image: "registry.example.test/operator:1"}}
	if err := w.c.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if problem, err = w.work().ensureRules(); err != nil || problem == nil ||
		!strings.Contains(problem.message, `"registry.example.test/operator:1" cannot be pulled`) || strings.Contains(problem.message, "connection.image") {
		t.Errorf("with a helper image that cannot be pulled: %+v, %v", problem, err)
	}
}

// Both images usually come from a private registry: every pod the phase
// makes carries the operator's logins, in both namespaces.
func TestConnectorPodsCarryTheOperatorsLogins(t *testing.T) {
	ctx := context.Background()
	w := newRulesWorld(t, v1alpha1.KindProduction)
	login := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "operator", Name: "registry"}, Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte("{}")}}
	if err := w.c.Create(ctx, login); err != nil {
		t.Fatal(err)
	}
	work := w.work()
	work.Logins = phase.Logins{Namespace: "operator", Names: []string{"registry"}}
	s := sharedFor("team", "office")
	if _, err := work.relay(); err != nil {
		t.Fatal(err)
	}
	if _, err := work.ensureRules(); err != nil {
		t.Fatal(err)
	}
	if _, err := work.runShared(s, s.name+"-state", "credential", nil); err != nil {
		t.Fatal(err)
	}
	pods := map[string]corev1.PodSpec{}
	setup, err := work.saver(s, s.name+"-state", "setup", machineKeyFile, "")
	if err != nil {
		t.Fatal(err)
	}
	pods["setup job"] = setup.Spec.Template.Spec
	var deployments appsv1.DeploymentList
	var jobs batchv1.JobList
	if err := errors.Join(w.c.List(ctx, &deployments), w.c.List(ctx, &jobs)); err != nil {
		t.Fatal(err)
	}
	for _, d := range deployments.Items {
		pods["deployment "+d.Namespace+"/"+d.Name] = d.Spec.Template.Spec
	}
	for _, j := range jobs.Items {
		pods["job "+j.Namespace+"/"+j.Name] = j.Spec.Template.Spec
	}
	if len(pods) != 4 {
		t.Fatalf("%d pods, want a relay, a rule job, a shared connector and its setup", len(pods))
	}
	for name, pod := range pods {
		if len(pod.ImagePullSecrets) != 1 || pod.ImagePullSecrets[0].Name != "image-pull--registry" {
			t.Errorf("%s: imagePullSecrets = %v", name, pod.ImagePullSecrets)
		}
		// A quota on the namespace refuses a pod with a container that has none.
		for _, c := range append(pod.InitContainers, pod.Containers...) {
			if c.Resources.Requests.Cpu().IsZero() || c.Resources.Limits.Memory().IsZero() {
				t.Errorf("%s: container %s has no resources", name, c.Name)
			}
		}
	}
	for _, namespace := range []string{w.env.Name, "connectors"} {
		copied := &corev1.Secret{}
		if err := w.c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "image-pull--registry"}, copied); err != nil ||
			copied.Type != login.Type || string(copied.Data[corev1.DockerConfigJsonKey]) != "{}" {
			t.Errorf("the login in namespace %s: %v, %v", namespace, copied, err)
		}
	}
	// Letting go of a connector leaves the login the others use.
	if _, err := work.releaseShared("", true); err != nil {
		t.Fatal(err)
	}
	if err := w.c.Get(ctx, client.ObjectKey{Namespace: "connectors", Name: "image-pull--registry"}, &corev1.Secret{}); err != nil {
		t.Errorf("the login went with one connector: %v", err)
	}
}

// A cluster that lets nothing out but through its proxy, with its own
// certificate authority, needs both in every pod the operator runs: the
// connectors and the short Jobs beside them. The bundle is put in one place,
// the operator's namespace, and follows the pods.
func TestEveryPodTheOperatorRunsGetsThePodDefaults(t *testing.T) {
	ctx := context.Background()
	w := newRulesWorld(t, v1alpha1.KindProduction)
	bundle := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "operator", Name: "company-ca"}, Data: map[string]string{"ca.crt": "PEM"}}
	if err := w.c.Create(ctx, bundle); err != nil {
		t.Fatal(err)
	}
	work := w.work()
	work.Logins = phase.Logins{Namespace: "operator"}
	work.PodDefaults = phase.PodDefaults{
		Env:          []corev1.EnvVar{{Name: "HTTPS_PROXY", Value: "http://proxy.internal:3128"}},
		Volumes:      []corev1.Volume{{Name: "company-ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "company-ca"}}}}},
		VolumeMounts: []corev1.VolumeMount{{Name: "company-ca", MountPath: "/etc/company-ca", ReadOnly: true}},
		NodeSelector: map[string]string{"pool": "platform"},
	}
	s := sharedFor("team", "office")
	if _, err := work.relay(); err != nil {
		t.Fatal(err)
	}
	if _, err := work.ensureRules(); err != nil {
		t.Fatal(err)
	}
	if _, err := work.runShared(s, s.name+"-state", "credential", nil); err != nil {
		t.Fatal(err)
	}
	pods := map[string]corev1.PodTemplateSpec{}
	setup, err := work.saver(s, s.name+"-state", "setup", machineKeyFile, "")
	if err != nil {
		t.Fatal(err)
	}
	pods["setup job"] = setup.Spec.Template
	var deployments appsv1.DeploymentList
	var jobs batchv1.JobList
	if err := errors.Join(w.c.List(ctx, &deployments), w.c.List(ctx, &jobs)); err != nil {
		t.Fatal(err)
	}
	for _, d := range deployments.Items {
		pods["deployment "+d.Namespace+"/"+d.Name] = d.Spec.Template
	}
	for _, j := range jobs.Items {
		pods["job "+j.Namespace+"/"+j.Name] = j.Spec.Template
	}
	if len(pods) != 4 {
		t.Fatalf("%d pods, want a relay, a rule job, a shared connector and its setup", len(pods))
	}
	for name, template := range pods {
		pod := template.Spec
		for _, c := range append(pod.InitContainers, pod.Containers...) {
			proxied := false
			for _, e := range c.Env {
				proxied = proxied || e.Name == "HTTPS_PROXY" && e.Value == "http://proxy.internal:3128"
			}
			mounted := false
			for _, m := range c.VolumeMounts {
				mounted = mounted || m.Name == "company-ca" && m.MountPath == "/etc/company-ca"
			}
			if !proxied || !mounted {
				t.Errorf("%s: container %s: proxy %v, bundle mounted %v", name, c.Name, proxied, mounted)
			}
		}
		found := false
		for _, v := range pod.Volumes {
			found = found || v.Name == "company-ca" && v.ConfigMap != nil && v.ConfigMap.Name == "connection-defaults-company-ca"
		}
		if !found {
			t.Errorf("%s: the bundle's volume does not name the copy in the pod's namespace: %+v", name, pod.Volumes)
		}
		if pod.NodeSelector["pool"] != "platform" {
			t.Errorf("%s: nodeSelector = %v", name, pod.NodeSelector)
		}
		// A mesh's proxy beside a Job would keep it from ever finishing.
		if template.Annotations["sidecar.istio.io/inject"] != "false" || template.Annotations["linkerd.io/inject"] != "disabled" {
			t.Errorf("%s: a service mesh is not told to stay out: %v", name, template.Annotations)
		}
	}
	for _, namespace := range []string{w.env.Name, "connectors"} {
		copied := &corev1.ConfigMap{}
		if err := w.c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "connection-defaults-company-ca"}, copied); err != nil || copied.Data["ca.crt"] != "PEM" {
			t.Errorf("the bundle in namespace %s: %v, %v", namespace, copied.Data, err)
		}
	}
	// The connector's own annotation, which restarts it with a new
	// credential, is still there.
	var shared appsv1.Deployment
	if err := w.c.Get(ctx, client.ObjectKey{Namespace: "connectors", Name: s.name}, &shared); err != nil {
		t.Fatal(err)
	}
	if shared.Spec.Template.Annotations["environments.farthershore.com/credential-digest"] == "" {
		t.Errorf("annotations = %v", shared.Spec.Template.Annotations)
	}
	// Replicas spread over zones as well as nodes, and only as a wish.
	spread := shared.Spec.Template.Spec.TopologySpreadConstraints
	if len(spread) != 1 || spread[0].TopologyKey != corev1.LabelTopologyZone || spread[0].WhenUnsatisfiable != corev1.ScheduleAnyway ||
		spread[0].LabelSelector == nil || spread[0].LabelSelector.MatchLabels[LabelNetwork] != s.key {
		t.Errorf("zone spread = %+v", spread)
	}
	if affinity := shared.Spec.Template.Spec.Affinity; affinity == nil || affinity.PodAntiAffinity == nil ||
		len(affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 0 {
		t.Errorf("node spread must stay a wish: %+v", affinity)
	}
}

// The ConfigMap a connector's public key is published in is a copy. Losing
// it must never cost a working connector its credential.
func TestLosingThePublishedKeyKeepsTheCredential(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	ctx := context.Background()
	work := w.work()
	s := sharedFor("team", "office")
	const public = "-----BEGIN PUBLIC KEY-----\nabc\n-----END PUBLIC KEY-----"
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "connectors", Name: s.name + "-state", Labels: s.labels(componentNetwork)},
		Data:       map[string][]byte{machineKeyFile: []byte("private"), "credential-net.json": []byte(`{"token":"t"}`)},
	}
	published := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "connectors", Name: s.name + "-key", Labels: s.labels(componentNetwork)},
		Data:       map[string]string{"machine.pub": public + "\n"},
	}
	for _, obj := range []client.Object{secret, published} {
		if err := w.c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	intact := func(when string) *corev1.Secret {
		t.Helper()
		got := &corev1.Secret{}
		if err := w.c.Get(ctx, client.ObjectKeyFromObject(secret), got); err != nil {
			t.Fatal(err)
		}
		if string(got.Data[machineKeyFile]) != "private" || credentialKey(got.Data) == "" {
			t.Fatalf("%s: the connector's key and credential were thrown away: %v", when, got.Data)
		}
		return got
	}
	// The first look keeps the public half beside the private one.
	if got, problem, err := work.publicKey(s, secret.Name); got != public || problem != nil || err != nil {
		t.Fatalf("publicKey = %q, %+v, %v", got, problem, err)
	}
	if got := intact("first look"); got.Annotations[AnnotationMachineKey] != public {
		t.Fatalf("the public key was not kept on the Secret: %v", got.Annotations)
	}
	// The ConfigMap goes: it is written again, and nothing else changes.
	if err := w.c.Delete(ctx, published); err != nil {
		t.Fatal(err)
	}
	if got, problem, err := work.publicKey(s, secret.Name); got != public || problem != nil || err != nil {
		t.Fatalf("publicKey after the ConfigMap was deleted = %q, %+v, %v", got, problem, err)
	}
	intact("after the ConfigMap was deleted")
	again := &corev1.ConfigMap{}
	if err := w.c.Get(ctx, client.ObjectKeyFromObject(published), again); err != nil || strings.TrimSpace(again.Data["machine.pub"]) != public {
		t.Fatalf("the ConfigMap was not written again: %v, %v", again.Data, err)
	}
	// A state written by an earlier version has no public half on record.
	// Without the ConfigMap it cannot be found again; the credential stays.
	got := intact("before")
	got.Annotations = nil
	if err := w.c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := w.c.Delete(ctx, again); err != nil {
		t.Fatal(err)
	}
	if got, problem, err := work.publicKey(s, secret.Name); got != "" || problem != nil || err != nil {
		t.Fatalf("publicKey with nothing on record = %q, %+v, %v", got, problem, err)
	}
	intact("with nothing on record")
}

// A key without a credential and without its public half is no use and
// loses nothing: that one is made again.
func TestAKeyWithoutItsPublicHalfAndWithoutACredentialIsMadeAgain(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	ctx := context.Background()
	s := sharedFor("team", "office")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "connectors", Name: s.name + "-state", Labels: s.labels(componentNetwork)},
		Data:       map[string][]byte{machineKeyFile: []byte("private")},
	}
	if err := w.c.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	got, problem, err := w.work().publicKey(s, secret.Name)
	if got != "" || problem == nil || err != nil {
		t.Fatalf("publicKey = %q, %+v, %v", got, problem, err)
	}
	if err := w.c.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil || len(secret.Data) != 0 {
		t.Fatalf("the state was not emptied: %v, %v", secret.Data, err)
	}
}

// A backend may name another port than its service's own. That port has to
// exist on the Service, or the rule points at nothing.
func TestABackendPortIsReachable(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	ctx := context.Background()
	w.cfg.Backends = []Backend{{Backend: "api", Service: "api"}, {Backend: "admin", Service: "api", Port: 9000}}
	work := w.work()
	if err := work.ensurePorts(); err != nil {
		t.Fatal(err)
	}
	service := &corev1.Service{}
	if err := w.c.Get(ctx, client.ObjectKey{Namespace: w.env.Name, Name: "api"}, service); err != nil {
		t.Fatalf("the Service of the backend's port: %v", err)
	}
	if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != 9000 || service.Spec.Ports[0].TargetPort.IntValue() != 9000 ||
		service.Spec.Ports[0].Name != "connection-9000" || service.Spec.Selector[v1alpha1.LabelService] != "api" {
		t.Fatalf("service = %+v", service.Spec)
	}
	// Both ports of the one service are let in, in one policy.
	if err := work.allowConnector(sharedFor("team", "office")); err != nil {
		t.Fatal(err)
	}
	var policies networkingv1.NetworkPolicyList
	if err := w.c.List(ctx, &policies, client.InNamespace(w.env.Name), client.MatchingLabels{v1alpha1.LabelComponent: componentPolicy}); err != nil {
		t.Fatal(err)
	}
	if len(policies.Items) != 1 || len(policies.Items[0].Spec.Ingress[0].Ports) != 2 {
		t.Fatalf("policies = %+v", policies.Items)
	}
	// The override goes: so does what the phase added.
	w.cfg.Backends = w.cfg.Backends[:1]
	if err := w.work().ensurePorts(); err != nil {
		t.Fatal(err)
	}
	if err := w.c.Get(ctx, client.ObjectKey{Namespace: w.env.Name, Name: "api"}, service); !apierrors.IsNotFound(err) {
		t.Fatalf("the port the phase added was left behind: %v", err)
	}
}

// Services whose long names begin the same each get a policy of their own.
func TestServicesWithLongNamesDoNotShareAPolicy(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	long := "customer-facing-subscription-management-api-"
	w.cfg.Backends = []Backend{{Backend: "a", Service: long + "public", Port: 80}, {Backend: "b", Service: long + "private", Port: 80}}
	if err := w.work().allowConnector(sharedFor("team", "office")); err != nil {
		t.Fatal(err)
	}
	var policies networkingv1.NetworkPolicyList
	if err := w.c.List(context.Background(), &policies, client.InNamespace(w.env.Name), client.MatchingLabels{v1alpha1.LabelComponent: componentPolicy}); err != nil {
		t.Fatal(err)
	}
	if len(policies.Items) != 2 {
		t.Fatalf("%d policies, want one for each service", len(policies.Items))
	}
}

// A backend mapped to something that has no address is refused, instead of
// being registered and reported ready.
func TestABackendWithoutAnAddressIsRefused(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindProduction)
	w.env.Spec.Stack.Services = append(w.env.Spec.Stack.Services, v1alpha1.Service{Name: "jobs", Type: v1alpha1.ServiceWorker, Image: "jobs:1"})
	for service, want := range map[string]string{"jobs": "is a worker service, which has no address", "nothing": `there is no service "nothing"`} {
		w.cfg.Backends = []Backend{{Backend: "api", Service: service, Port: 9000}}
		result, err := w.phase().Reconcile(context.Background(), w.request())
		if err != nil || result.Ready || !result.Failed || !strings.Contains(result.Message, want) {
			t.Errorf("service %q: %+v, %v, want %q", service, result, err, want)
		}
		if rules := w.rules(); len(rules) != 0 {
			t.Errorf("service %q: a rule was registered: %+v", service, rules)
		}
	}
}

// A focused preview that skips a backend's service has nothing to connect it
// to. That is no mistake: the other backends work, and with none left the
// phase is off, which undoes what it did before.
func TestSkippedServicesAreNotConnected(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindPreview)
	w.platform.AddEnvironment("shop", "pr-12")
	w.env.Spec.Stack.Services = append(w.env.Spec.Stack.Services, v1alpha1.Service{Name: "admin", Type: v1alpha1.ServiceWeb, Image: "admin:1", Port: 8081})
	w.cfg.Backends = append(w.cfg.Backends, Backend{Backend: "admin", Service: "admin"})
	w.env.Spec.SkippedServices = []string{"admin"}
	w.mustBeReady("one of two backends")
	if rules := w.rules(); len(rules) != 1 || rules[0].Backend != "api" {
		t.Fatalf("rules = %+v, want the one of api", rules)
	}
	if !w.phase().Enabled(w.request()) {
		t.Error("the phase is off although a backend is left")
	}
	w.env.Spec.SkippedServices = []string{"admin", "api"}
	if w.phase().Enabled(w.request()) {
		t.Error("the phase is on although no backend is left")
	}
	if done := w.teardown(); !done.Done {
		t.Fatalf("teardown: %s", done.Message)
	}
	if rules := w.rules(); len(rules) != 0 {
		t.Errorf("rules = %+v, want none", rules)
	}
}

// An environment the Project lists connects as production does, under the
// name it has there, and no preview can take that name.
func TestAPersistentEnvironmentConnectsUnderItsOwnName(t *testing.T) {
	w := newRulesWorld(t, v1alpha1.KindPersistent)
	w.platform.AddEnvironment("shop", "staging")
	w.env.Spec.Name = "staging"
	w.cfg.Production, w.cfg.Previews = ModeConfig{Mode: ModeNetwork}, ModeConfig{Mode: ModeRelay}
	if mode := w.work().mode(); mode != ModeNetwork {
		t.Errorf("staging connects in mode %q, want production's", mode)
	}
	w.mustBeReady("staging")
	if rules := w.rules(); len(rules) != 1 || rules[0].Environment != "staging" {
		t.Fatalf("rules = %+v, want one for staging", rules)
	}

	preview := newRulesWorld(t, v1alpha1.KindPreview)
	preview.project.Spec.Environments = []v1alpha1.PersistentEnvironment{{Name: "staging", Branch: "staging"}}
	preview.cfg.EnvironmentTemplate = " Staging"
	if _, problem := preview.phase().load(context.Background(), preview.request()); problem == nil || !strings.Contains(problem.message, "one of the project's environments") {
		t.Errorf("a preview may call itself staging: %+v", problem)
	}
}

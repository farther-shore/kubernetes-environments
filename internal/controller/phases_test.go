package controller_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/controller"
	"github.com/farther-shore/kubernetes-environments/internal/naming"
	"github.com/farther-shore/kubernetes-environments/phase"
	"github.com/farther-shore/kubernetes-environments/phase/connection"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
	"github.com/farther-shore/kubernetes-environments/test/fakeplatform"
)

// ---- helpers ----

func (p *project) env(kind v1alpha1.EnvironmentKind, pullRequest int) string {
	return naming.EnvironmentName(operatorNamespace, p.obj.Namespace, p.obj.Name, kind, pullRequest)
}

func (p *project) production() string   { return p.env(v1alpha1.KindProduction, 0) }
func (p *project) preview(n int) string { return p.env(v1alpha1.KindPreview, n) }

// makeSecret creates (or replaces) a Secret and removes it with the test.
func makeSecret(t *testing.T, namespace, name string, data map[string]string) {
	t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, StringData: data}
	err := k8s.Create(ctx, secret)
	if apierrors.IsAlreadyExists(err) {
		err = k8s.Update(ctx, secret)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, secret) })
}

func secretOf(namespace, name string) (map[string]string, error) {
	secret := &corev1.Secret{}
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for key, value := range secret.Data {
		out[key] = string(value)
	}
	return out, nil
}

func annotate(t *testing.T, environment, key, value string) {
	t.Helper()
	eventually(t, "annotating "+environment, func() error {
		env, err := getEnvironment(environment)
		if err != nil {
			return err
		}
		before := env.DeepCopy()
		if env.Annotations == nil {
			env.Annotations = map[string]string{}
		}
		env.Annotations[key] = value
		return k8s.Patch(ctx, env, client.MergeFrom(before))
	})
}

// withBusiness gives a project a business whose key is in its own
// namespace. Its previews are given that same key, which a Project has to
// ask for; TestPreviewsNeverGetProductionSecrets covers one that does not.
func withBusiness(t *testing.T, namespace, slug, key string) func(*v1alpha1.ProjectSpec) {
	makeSecret(t, namespace, slug+"-key", map[string]string{"FS_SECRET_KEY": key})
	platform.AddBusiness(slug, key)
	return func(spec *v1alpha1.ProjectSpec) {
		spec.Business = &v1alpha1.BusinessSpec{Slug: slug, SecretKeyRef: v1alpha1.BusinessKeyRef{Name: slug + "-key"},
			PreviewSecretKeyRef: &v1alpha1.BusinessKeyRef{Name: slug + "-key"}}
	}
}

func phases(t *testing.T, spec *v1alpha1.ProjectSpec, name string, config any) {
	if spec.Phases == nil {
		spec.Phases = map[string]runtime.RawExtension{}
	}
	spec.Phases[name] = raw(t, config)
}

func rulesOf(business string) []fakeplatform.Rule {
	var out []fakeplatform.Rule
	for _, rule := range platform.State().Rules {
		if rule.Business == business {
			out = append(out, rule)
		}
	}
	return out
}

func jobsIn(namespace, component string) []batchv1.Job {
	var list batchv1.JobList
	_ = k8s.List(ctx, &list, client.InNamespace(namespace), client.MatchingLabels{v1alpha1.LabelComponent: component})
	return list.Items
}

func gone(obj client.Object) error {
	err := k8s.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	if apierrors.IsNotFound(err) {
		return nil
	}
	return fmt.Errorf("%T %s still exists (%v)", obj, obj.GetName(), err)
}

// ---- several businesses on one cluster ----

// Each Project names its own business. The key is only ever read from the
// Project's own namespace and only ever reaches that Project's environments.
func TestEveryProjectUsesItsOwnBusinessKey(t *testing.T) {
	stack := stackYAML(web("web", "    secretEnv: [FS_SECRET_KEY]\n"))
	a := newProject(t, "team-a", "store", stack, withBusiness(t, "team-a", "biz-keys-a", "fsk_a"))
	b := newProject(t, "team-b", "store", stack, withBusiness(t, "team-b", "biz-keys-b", "fsk_b"))
	// c names a Secret that exists, but only in another team's namespace.
	c := newProject(t, "team-b", "thief", stack, func(spec *v1alpha1.ProjectSpec) {
		spec.Business = &v1alpha1.BusinessSpec{Slug: "biz-keys-a", SecretKeyRef: v1alpha1.BusinessKeyRef{Name: "biz-keys-a-key"}}
	})
	a.sync()
	b.sync()
	c.sync()

	for p, want := range map[*project]string{a: "fsk_a", b: "fsk_b"} {
		eventually(t, "the business key of "+p.production(), func() error {
			got, err := secretOf(p.production(), v1alpha1.BusinessSecretName)
			if err != nil {
				return err
			}
			if got["FS_SECRET_KEY"] != want || len(got) != 1 {
				return fmt.Errorf("copied key = %v", got)
			}
			return nil
		})
		// The service that asks for FS_SECRET_KEY gets it from that copy.
		dep := waitForDeployments(t, p.production(), "web")["web"]
		found := false
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			if e.Name == "FS_SECRET_KEY" && e.ValueFrom != nil && e.ValueFrom.SecretKeyRef.Name == v1alpha1.BusinessSecretName {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: web does not read FS_SECRET_KEY from the business Secret: %+v", p.production(), dep.Spec.Template.Spec.Containers[0].Env)
		}
	}
	waitForEnvironment(t, c.production(), hasCondition(v1alpha1.ConditionSecretsMissing, metav1.ConditionTrue,
		`Secret "biz-keys-a-key" in namespace "team-b" must hold the Farther Shore secret key`))
	if err := gone(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: c.production(), Name: v1alpha1.BusinessSecretName}}); err != nil {
		t.Errorf("a key from another namespace was copied: %v", err)
	}
}

// Two Projects may follow the same repository (one per cluster region, say).
// They get separate environments, separate comments and separate statuses.
func TestTwoProjectsOnOneRepositoryDoNotOverwriteEachOther(t *testing.T) {
	first := newProject(t, operatorNamespace, "east", stackYAML(web("web")), nil)
	time.Sleep(1100 * time.Millisecond) // creation times have one-second resolution
	second := newProject(t, operatorNamespace, "west", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		spec.Repository.Name = first.repo
	})
	second.repo = first.repo
	head := first.pr(1, stackYAML(web("web")))
	first.sync()
	second.sync()

	waitUntilReady(t, "east-pr-1")
	waitUntilReady(t, "west-pr-1")
	first.waitForStatus(head, controller.StatusDeploy, "success", "")
	second.waitForStatus(head, controller.StatusDeploy+" (environments-system/west)", "success", "")
	first.waitForComment(1, "east-pr-1")
	second.waitForComment(1, "west-pr-1")
	if strings.Contains(first.comment(1), "west-pr-1") {
		t.Error("the two projects share one comment")
	}
}

// ---- connection: relay ----

func TestRelayConnectsEachPreviewBackend(t *testing.T) {
	configure := withBusiness(t, operatorNamespace, "biz-relay", "fsk_relay")
	p := newProject(t, operatorNamespace, "relay", stackYAML(web("api"), web("admin")), func(spec *v1alpha1.ProjectSpec) {
		configure(spec)
		phases(t, spec, connection.Name, connection.Config{
			Production: connection.ModeConfig{Mode: connection.ModeNone},
			Backends:   []connection.Backend{{Backend: "api", Service: "api"}, {Backend: "admin", Service: "admin", Port: 9000}},
		})
	})
	p.pr(7, stackYAML(web("api"), web("admin")))
	p.sync()

	// The environment does not exist on the platform yet: not ready, not failed.
	waitForEnvironment(t, "relay-pr-7", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse,
		`waiting for the connector of backend "admin", "api" to connect to environment "pr-7" on Farther Shore`))
	env, _ := getEnvironment("relay-pr-7")
	if c := findCondition(env, v1alpha1.ConditionPhasesReady); c.Reason != v1alpha1.ReasonPhaseWaiting {
		t.Errorf("reason = %q, want waiting rather than failed", c.Reason)
	}
	relays := waitForDeployments(t, "relay-pr-7", "connector-api", "connector-admin")
	c := relays["connector-admin"].Spec.Template.Spec.Containers[0]
	values := map[string]string{}
	for _, e := range c.Env {
		values[e.Name] = e.Value
		if e.Name == "FS_SECRET_KEY" && (e.ValueFrom == nil || e.ValueFrom.SecretKeyRef.Name != v1alpha1.BusinessSecretName) {
			t.Errorf("the key must come from the environment's own copy: %+v", e)
		}
	}
	if len(c.Args) != 1 || c.Args[0] != "dev" || values["FS_BACKEND"] != "admin" || values["FS_ENVIRONMENT"] != "pr-7" ||
		values["FS_TUNNEL_TARGET"] != "http://admin:9000" || values["FS_TUNNEL_RECONNECT_WHEN_REPLACED"] != "1" {
		t.Errorf("relay container: args %v env %v", c.Args, values)
	}
	if c.Image != connectorImage || c.ReadinessProbe.HTTPGet.Path != "/readyz" || !*c.SecurityContext.ReadOnlyRootFilesystem {
		t.Errorf("relay container = %+v", c)
	}
	if grace := relays["connector-admin"].Spec.Template.Spec.TerminationGracePeriodSeconds; grace == nil || *grace != 40 {
		t.Errorf("grace period = %v, want 40s", grace)
	}

	// Once it exists, the connectors connect and the environment goes on.
	platform.AddEnvironment("biz-relay", "pr-7")
	waitUntilReady(t, "relay-pr-7")
	connected := map[string]string{}
	for _, relay := range platform.State().Relays {
		if relay.Business == "biz-relay" && relay.Environment == "pr-7" {
			connected[relay.Backend] = relay.Target
		}
	}
	if connected["api"] != "http://api:8080" || connected["admin"] != "http://admin:9000" {
		t.Errorf("connections seen by the platform = %v", connected)
	}
	// Production has mode none: no connector there.
	waitUntilReady(t, "relay-production")
	if _, exists := deployments(t, "relay-production")["connector-api"]; exists {
		t.Error("production got a relay")
	}

	// Deleting the preview waits for its connector pods to stop.
	lingering := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "relay-pr-7", Name: "connector-api-0", Labels: map[string]string{v1alpha1.LabelComponent: "connector"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "none"}}},
	}
	if err := k8s.Create(ctx, lingering); err != nil {
		t.Fatal(err)
	}
	git.Close(owner, p.repo, 7)
	p.sync()
	waitForEnvironment(t, "relay-pr-7", hasCondition(v1alpha1.ConditionTerminating, metav1.ConditionTrue, "waiting for the environment's connectors to stop"))
	if _, left := deployments(t, "relay-pr-7")["connector-api"]; left {
		t.Error("the connector Deployment is still there while its pods are waited for")
	}
	if err := k8s.Delete(ctx, lingering, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	waitForNoEnvironment(t, "relay-pr-7")
}

func findCondition(env *v1alpha1.Environment, conditionType string) metav1.Condition {
	for _, c := range env.Status.Conditions {
		if c.Type == conditionType {
			return c
		}
	}
	return metav1.Condition{}
}

func TestConnectionConfigurationMistakesAreExplained(t *testing.T) {
	p := newProject(t, operatorNamespace, "typo", stackYAML(web("api")), func(spec *v1alpha1.ProjectSpec) {
		phases(t, spec, connection.Name, map[string]any{"production": map[string]string{"mode": "network"}, "backend": []string{}})
	})
	p.sync()
	waitForEnvironment(t, "typo-production", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, `invalid configuration: unknown field "backend"`))
	p.update(func(spec *v1alpha1.ProjectSpec) {
		phases(t, spec, connection.Name, connection.Config{Backends: []connection.Backend{{Backend: "api", Service: "api"}},
			Network: &connection.Network{Name: "typo-net"}})
	})
	waitForEnvironment(t, "typo-production", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, "the Project has no spec.business"))
}

// ---- connection: network ----

// Two Projects, each with its own business, in two namespaces, name the
// same network. They share one connector; each registers and removes its
// own rules with its own key; the connector goes with its last user.
func TestNetworkConnectorIsSharedCountedAndRemovedWithItsLastUser(t *testing.T) {
	platform.AddNetwork("net_shared", "shared")
	config := func(enrollment bool) connection.Config {
		cfg := connection.Config{
			Previews: connection.ModeConfig{Mode: connection.ModeNone},
			Backends: []connection.Backend{{Backend: "api", Service: "web"}},
			Network:  &connection.Network{Name: "shared", ID: "net_shared"},
		}
		if enrollment {
			cfg.Network.EnrollmentTokenSecretRef = &connection.SecretKeyRef{Name: "shared-enrollment"}
		}
		return cfg
	}
	businessA := withBusiness(t, "team-a", "biz-net-a", "fsk_net_a")
	a := newProject(t, "team-a", "shop", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		businessA(spec)
		phases(t, spec, connection.Name, config(true))
	})
	a.sync()

	// The connector first makes a key and says how to enroll it.
	var public string
	eventually(t, "the connector's public key", func() error {
		var list corev1.ConfigMapList
		if err := k8s.List(ctx, &list, client.InNamespace(connectorNamespace)); err != nil {
			return err
		}
		for _, cm := range list.Items {
			if cm.Data["network"] == "shared" && cm.Data["machine.pub"] != "" {
				public = cm.Data["machine.pub"]
				return nil
			}
		}
		return fmt.Errorf("no public key yet")
	})
	env := waitForEnvironment(t, a.production(), hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, "the connector on this cluster needs an enrollment"))
	message := findCondition(env, v1alpha1.ConditionPhasesReady).Message
	for _, want := range []string{
		"farthershore networks enrollments create --network net_shared --machine-public-key machine.pub --ttl 900 --out enrollment.json",
		"kubectl -n team-a create secret generic shared-enrollment --from-file=enrollment=enrollment.json",
		strings.TrimSpace(public),
	} {
		if !strings.Contains(message, want) {
			t.Errorf("the message does not contain %q:\n%s", want, message)
		}
	}

	// An enrollment made for another key is refused, plainly.
	platform.AddEnrollment("net_shared", "enroll-wrong", "another key", time.Minute)
	makeSecret(t, "team-a", "shared-enrollment", map[string]string{"enrollment": `{"enrollmentToken":"enroll-wrong"}`})
	resync(t, a.production())
	waitForEnvironment(t, a.production(), hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, "the enrollment was refused"))
	if c := findCondition(mustEnv(t, a.production()), v1alpha1.ConditionPhasesReady); c.Reason != v1alpha1.ReasonPhaseFailed {
		t.Errorf("reason = %q, want Failed", c.Reason)
	}

	// The right one enrolls the connector and starts its replicas.
	platform.AddEnrollment("net_shared", "enroll-1", public, time.Minute)
	makeSecret(t, "team-a", "shared-enrollment", map[string]string{"enrollment": `{"enrollmentToken":"enroll-1"}`})
	resync(t, a.production())
	waitUntilReady(t, a.production())

	var shared appsv1.Deployment
	var list appsv1.DeploymentList
	if err := k8s.List(ctx, &list, client.InNamespace(connectorNamespace), client.MatchingLabels{v1alpha1.LabelComponent: "network-connector"}); err != nil || len(list.Items) != 1 {
		t.Fatalf("shared connectors = %d (%v), want one", len(list.Items), err)
	}
	shared = list.Items[0]
	c := shared.Spec.Template.Spec.Containers[0]
	values := map[string]string{}
	for _, e := range c.Env {
		values[e.Name] = e.Value
	}
	if *shared.Spec.Replicas != 2 || shared.Spec.Strategy.RollingUpdate.MaxUnavailable.IntValue() != 0 ||
		shared.Spec.Template.Spec.Affinity.PodAntiAffinity == nil ||
		len(c.Args) != 1 || c.Args[0] != "connect" || values["FS_TUNNEL_NETWORK"] != "shared" ||
		values["FS_TUNNEL_CREDENTIAL_FILE"] != "/run/secrets/farthershore-connector/credential.json" || values["FS_ENROLLMENT_TOKEN_FILE"] != "" {
		t.Errorf("shared connector = replicas %v strategy %+v args %v env %v", *shared.Spec.Replicas, shared.Spec.Strategy, c.Args, values)
	}
	for _, volume := range shared.Spec.Template.Spec.Volumes {
		if volume.Name == "state" && volume.EmptyDir == nil {
			t.Error("replicas must not share a state directory")
		}
	}
	budget := &policyv1.PodDisruptionBudget{}
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: connectorNamespace, Name: shared.Name}, budget); err != nil || budget.Spec.MinAvailable.IntValue() != 1 {
		t.Errorf("disruption budget = %+v (%v)", budget.Spec, err)
	}
	// The pod that saved the state could write that one Secret and nothing else.
	role := &rbacv1.Role{}
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: connectorNamespace, Name: shared.Name + "-setup"}, role); err != nil ||
		len(role.Rules) != 1 || len(role.Rules[0].ResourceNames) != 1 || role.Rules[0].ResourceNames[0] != shared.Name+"-state" {
		t.Errorf("setup role = %+v (%v)", role.Rules, err)
	}

	// A's rule points at A's Service, by its full name, and only the
	// connector may reach that Service from outside the namespace.
	rulesA := rulesOf("biz-net-a")
	wantTarget := fmt.Sprintf("http://web.%s.svc.cluster.local:8080", a.production())
	if len(rulesA) != 1 || rulesA[0].Target != wantTarget || rulesA[0].Environment != "production" || rulesA[0].Network != "net_shared" {
		t.Errorf("rules of business a = %+v, want one to %s", rulesA, wantTarget)
	}
	allow := &networkingv1.NetworkPolicy{}
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: a.production(), Name: "allow-connector-web"}, allow); err != nil {
		t.Fatal(err)
	}
	from := allow.Spec.Ingress[0].From[0]
	if from.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != connectorNamespace || from.PodSelector.MatchLabels[connection.LabelNetwork] == "" ||
		allow.Spec.Ingress[0].Ports[0].Port.IntValue() != 8080 || allow.Spec.PodSelector.MatchLabels[v1alpha1.LabelService] != "web" {
		t.Errorf("allow policy = %+v", allow.Spec)
	}

	// B, another Project of the same namespace (the same tenant), joins the
	// network without an enrollment of its own: it shares A's connector.
	businessB := withBusiness(t, "team-a", "biz-net-b", "fsk_net_b")
	b := newProject(t, "team-a", "blog", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		businessB(spec)
		phases(t, spec, connection.Name, config(false))
	})
	b.sync()
	waitUntilReady(t, b.production())
	if err := k8s.List(ctx, &list, client.InNamespace(connectorNamespace), client.MatchingLabels{v1alpha1.LabelComponent: "network-connector"}); err != nil || len(list.Items) != 1 {
		t.Fatalf("after a second project of the same namespace: %d connectors, want still one", len(list.Items))
	}
	rulesB := rulesOf("biz-net-b")
	if len(rulesB) != 1 || !strings.Contains(rulesB[0].Target, b.production()) {
		t.Errorf("rules of business b = %+v", rulesB)
	}
	var refs corev1.ConfigMapList
	if err := k8s.List(ctx, &refs, client.InNamespace(connectorNamespace), client.MatchingLabels{v1alpha1.LabelComponent: "network-connector-ref"}); err != nil || len(refs.Items) != 2 {
		t.Errorf("users counted = %d, want 2", len(refs.Items))
	}

	// B leaves: its rule goes, removed with B's key; A's stays, and so does
	// the connector.
	deleteEnvironmentsOf(t, b)
	waitForNoEnvironment(t, b.production())
	if len(rulesOf("biz-net-b")) != 0 || len(rulesOf("biz-net-a")) != 1 {
		t.Errorf("after b left: rules a=%v b=%v", rulesOf("biz-net-a"), rulesOf("biz-net-b"))
	}
	if state := platform.State(); state.Refused != 0 {
		t.Errorf("%d requests were made with another business's key", state.Refused)
	}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(&shared), &appsv1.Deployment{}); err != nil {
		t.Fatalf("the shared connector went while a still uses it: %v", err)
	}

	// A's credential is revoked: said loudly, with the way out. A new
	// enrollment for the same key repairs it.
	sim.mu.Lock()
	sim.noConnectors = true
	sim.mu.Unlock()
	platform.RevokeConnectors()
	eventually(t, "the connector to be down", func() error {
		d := &appsv1.Deployment{}
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(&shared), d); err != nil {
			return err
		}
		d.Status.AvailableReplicas, d.Status.ReadyReplicas = 0, 0
		return k8s.Status().Update(ctx, d)
	})
	crashed := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: connectorNamespace, Name: "crashed", Labels: shared.Spec.Template.Labels},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "connector", Image: "none", SecurityContext: phase.Locked(1000)}}},
	}
	if err := k8s.Create(ctx, crashed); err != nil {
		t.Fatal(err)
	}
	crashed.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "connector", LastTerminationState: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: 1},
	}}}
	if err := k8s.Status().Update(ctx, crashed); err != nil {
		t.Fatal(err)
	}
	resync(t, a.production())
	waitForEnvironment(t, a.production(), hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, "credential is no longer accepted"))
	platform.AddEnrollment("net_shared", "enroll-2", public, time.Minute)
	makeSecret(t, "team-a", "shared-enrollment", map[string]string{"enrollment": "enroll-2"})
	sim.mu.Lock()
	sim.noConnectors = false
	sim.mu.Unlock()
	if err := k8s.Delete(ctx, crashed, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	resync(t, a.production())
	waitUntilReady(t, a.production())

	// A leaves too: rule first, then the connector and its state.
	deleteEnvironmentsOf(t, a)
	waitForNoEnvironment(t, a.production())
	if len(rulesOf("biz-net-a")) != 0 {
		t.Errorf("a's rule is still registered: %v", rulesOf("biz-net-a"))
	}
	eventually(t, "the shared connector to be removed", func() error {
		if err := gone(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: connectorNamespace, Name: shared.Name}}); err != nil {
			return err
		}
		return gone(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: connectorNamespace, Name: shared.Name + "-state"}})
	})
}

func mustEnv(t *testing.T, name string) *v1alpha1.Environment {
	t.Helper()
	env, err := getEnvironment(name)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// deleteEnvironmentsOf deletes a project and with it its environments.
func deleteEnvironmentsOf(t *testing.T, p *project) {
	t.Helper()
	if err := k8s.Delete(ctx, p.obj); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	var envs v1alpha1.EnvironmentList
	_ = k8s.List(ctx, &envs)
	for i := range envs.Items {
		if envs.Items[i].Spec.ProjectRef == (v1alpha1.ProjectReference{Namespace: p.obj.Namespace, Name: p.obj.Name}) {
			_ = k8s.Delete(ctx, &envs.Items[i])
		}
	}
}

// A rule cannot be registered for an environment the platform does not
// know yet: the phase waits, and tries again.
func TestNetworkRuleWaitsForThePlatformEnvironment(t *testing.T) {
	platform.AddNetwork("net_wait", "waitnet")
	configure := withBusiness(t, operatorNamespace, "biz-wait", "fsk_wait")
	p := newProject(t, operatorNamespace, "waiter", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		configure(spec)
		phases(t, spec, connection.Name, connection.Config{
			Production:          connection.ModeConfig{Mode: connection.ModeNone},
			Previews:            connection.ModeConfig{Mode: connection.ModeNetwork},
			Backends:            []connection.Backend{{Backend: "api", Service: "web"}},
			Network:             &connection.Network{Name: "waitnet", ID: "net_wait", EnrollmentTokenSecretRef: &connection.SecretKeyRef{Name: "waitnet-enrollment", Key: "file"}},
			EnvironmentTemplate: "preview-{{.PullRequest}}",
		})
	})
	p.pr(3, stackYAML(web("web")))
	p.sync()
	waitForEnvironment(t, "waiter-pr-3", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, `waiting for environment "preview-3" to exist on Farther Shore`))
	platform.AddEnvironment("biz-wait", "preview-3")
	// The rule is registered on a later try; the connector still needs enrolling.
	eventually(t, "the rule", func() error {
		if rules := rulesOf("biz-wait"); len(rules) != 1 || rules[0].Environment != "preview-3" {
			return fmt.Errorf("rules = %+v", rules)
		}
		return nil
	})
	waitForEnvironment(t, "waiter-pr-3", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, "needs an enrollment"))

	// Closing the pull request removes the rule and, being the last user,
	// what there was of the connector.
	git.Close(owner, p.repo, 3)
	p.sync()
	waitForNoEnvironment(t, "waiter-pr-3")
	if rules := rulesOf("biz-wait"); len(rules) != 0 {
		t.Errorf("rules left = %+v", rules)
	}
}

// Taking away the business's key together with the connection still removes
// the rule: only the key that registered it can. The key goes right after.
func TestWithdrawingTheKeyWithTheConnectionRemovesTheRule(t *testing.T) {
	platform.AddNetwork("net_withdraw", "withdrawnet")
	for slug, withdraw := range map[string]func(*v1alpha1.ProjectSpec){
		"withdraw-phase": func(spec *v1alpha1.ProjectSpec) {
			spec.Business = nil
			delete(spec.Phases, connection.Name)
		},
		"withdraw-mode": func(spec *v1alpha1.ProjectSpec) {
			spec.Business.PreviewSecretKeyRef = nil
			phases(t, spec, connection.Name, connection.Config{
				Production: connection.ModeConfig{Mode: connection.ModeNone},
				Previews:   connection.ModeConfig{Mode: connection.ModeNone},
			})
		},
	} {
		t.Run(slug, func(t *testing.T) {
			configure := withBusiness(t, operatorNamespace, "biz-"+slug, "fsk_"+slug)
			p := newProject(t, operatorNamespace, slug, stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
				configure(spec)
				phases(t, spec, connection.Name, connection.Config{
					Production: connection.ModeConfig{Mode: connection.ModeNone},
					Previews:   connection.ModeConfig{Mode: connection.ModeNetwork},
					Backends:   []connection.Backend{{Backend: "api", Service: "web"}},
					Network:    &connection.Network{Name: "withdrawnet", ID: "net_withdraw", EnrollmentTokenSecretRef: &connection.SecretKeyRef{Name: "withdraw-enrollment", Key: "file"}},
				})
			})
			platform.AddEnvironment("biz-"+slug, "pr-3")
			p.pr(3, stackYAML(web("web")))
			p.sync()
			eventually(t, "the rule", func() error {
				if rules := rulesOf("biz-" + slug); len(rules) != 1 {
					return fmt.Errorf("rules = %+v", rules)
				}
				return nil
			})

			p.update(withdraw)
			eventually(t, "the rule to be removed", func() error {
				if rules := rulesOf("biz-" + slug); len(rules) != 0 {
					return fmt.Errorf("rules = %+v", rules)
				}
				return nil
			})
			eventually(t, "the key to be removed", func() error {
				return gone(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: slug + "-pr-3", Name: v1alpha1.BusinessSecretName}})
			})
			waitUntilReady(t, slug+"-pr-3")
		})
	}
}

// ---- database ----

func binding(namespace, name string, spec v1alpha1.DatabaseBindingSpec) *v1alpha1.DatabaseBinding {
	return &v1alpha1.DatabaseBinding{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: spec}
}

func create(t *testing.T, obj client.Object) {
	t.Helper()
	if err := k8s.Create(ctx, obj); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, obj) })
}

func TestDatabaseBranchesPerEnvironment(t *testing.T) {
	database.AddNeonProject("orders", "main")
	database.AddNeonProject("analytics", "main")
	makeSecret(t, operatorNamespace, "neon", map[string]string{"token": neonToken})
	makeSecret(t, operatorNamespace, "legacy-db", map[string]string{"LEGACY_URL": "postgres://legacy/1"})
	neon := func(project string, create bool) v1alpha1.DatabaseBindingSpec {
		return v1alpha1.DatabaseBindingSpec{
			Provider: v1alpha1.DatabaseNeon, APIURL: databaseURL + fakedb.NeonPath,
			CredentialsSecretRef: &v1alpha1.SecretKeyRef{Name: "neon"},
			Neon:                 &v1alpha1.NeonDatabase{ProjectID: project, Database: "app", Role: "app"},
			Previews:             v1alpha1.DatabasePreviews{Create: create},
		}
	}
	create(t, binding(operatorNamespace, "orders", neon("orders", true)))
	analytics := neon("analytics", false)
	analytics.SecretName = "analytics"
	create(t, binding(operatorNamespace, "analytics", analytics))
	create(t, binding(operatorNamespace, "legacy", v1alpha1.DatabaseBindingSpec{
		Provider: v1alpha1.DatabaseStatic, SecretName: "legacy",
		Production: v1alpha1.DatabaseProduction{SecretRef: &corev1.LocalObjectReference{Name: "legacy-db"}},
		Previews:   v1alpha1.DatabasePreviews{SecretRef: &corev1.LocalObjectReference{Name: "legacy-db"}},
	}))

	type refs = []map[string]string
	p := newProject(t, operatorNamespace, "data", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		phases(t, spec, "database", map[string]any{
			"bindingRef": map[string]string{"name": "orders"},
			"bindings":   refs{{"name": "analytics", "prefix": "ANALYTICS_"}, {"name": "legacy"}},
		})
	})
	p.pr(12, stackYAML(web("web")))
	p.sync()

	// Production uses the main branches at once.
	waitUntilReady(t, "data-production")
	production, err := secretOf("data-production", "database")
	if err != nil || !strings.Contains(production["DATABASE_URL"], "-pooler") || production["DATABASE_URL_UNPOOLED"] == "" {
		t.Fatalf("production database Secret = %v (%v)", keysOf(production), err)
	}

	// The preview: its orders branch is created; the analytics branch is
	// someone else's to create, and until it exists nothing is deployed.
	waitForEnvironment(t, "data-pr-12", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, `waiting for Neon branch "preview/data-pr-12"`))
	consistently(t, "gated workloads", func() error {
		if n := len(deployments(t, "data-pr-12")); n != 0 {
			return fmt.Errorf("%d deployments exist before the database is ready", n)
		}
		return nil
	})
	created, ok := database.State().NeonBranch("orders", "preview/data-pr-12")
	if !ok {
		t.Fatal("the orders branch was not created")
	}
	if _, err := database.AddNeonBranch("analytics", "preview/data-pr-12", ""); err != nil {
		t.Fatal(err)
	}
	resync(t, "data-pr-12")
	waitUntilReady(t, "data-pr-12")

	orders, _ := secretOf("data-pr-12", "database")
	if orders["DATABASE_URL"] == production["DATABASE_URL"] || !strings.Contains(orders["DATABASE_URL"], created.ID) {
		t.Errorf("the preview does not have its own branch's URL (branch %s)", created.ID)
	}
	other, _ := secretOf("data-pr-12", "analytics")
	if other["ANALYTICS_DATABASE_URL"] == "" || other["DATABASE_URL"] != "" {
		t.Errorf("prefixed keys = %v", keysOf(other))
	}
	legacy, _ := secretOf("data-pr-12", "legacy")
	if legacy["LEGACY_URL"] != "postgres://legacy/1" {
		t.Errorf("static copy = %v", keysOf(legacy))
	}
	dep := waitForDeployments(t, "data-pr-12", "web")["web"]
	sources := map[string]bool{}
	for _, from := range dep.Spec.Template.Spec.Containers[0].EnvFrom {
		sources[from.SecretRef.Name] = true
	}
	if !sources["database"] || !sources["analytics"] || !sources["legacy"] {
		t.Errorf("web reads its environment from %v", sources)
	}

	// A rotated credential reaches the Secret and rolls the workload.
	const hashAnnotation = "environments.farthershore.com/secrets-hash"
	before := dep.Spec.Template.Annotations[hashAnnotation]
	makeSecret(t, operatorNamespace, "legacy-db", map[string]string{"LEGACY_URL": "postgres://legacy/2"})
	resync(t, "data-pr-12")
	eventually(t, "the rotation to roll out", func() error {
		legacy, _ := secretOf("data-pr-12", "legacy")
		after := deployments(t, "data-pr-12")["web"].Spec.Template.Annotations[hashAnnotation]
		if legacy["LEGACY_URL"] != "postgres://legacy/2" || after == before {
			return fmt.Errorf("secret %v, hash changed: %v", legacy["LEGACY_URL"], after != before)
		}
		return nil
	})

	// Nothing secret is on the environment or the pull request.
	env := mustEnv(t, "data-pr-12")
	if text := conditions(env) + p.comment(12); strings.Contains(text, "postgres://") || strings.Contains(text, neonToken) {
		t.Errorf("a secret leaked into status or comment: %s", text)
	}

	// Merging deletes the branch the operator created, and only that one.
	if _, err := git.Merge(owner, p.repo, 12); err != nil {
		t.Fatal(err)
	}
	p.sync()
	waitForNoEnvironment(t, "data-pr-12")
	state := database.State()
	if deleted := state.Neon["orders"].Deleted; len(deleted) != 1 || deleted[0] != created.ID {
		t.Errorf("deleted orders branches = %v, want [%s]", deleted, created.ID)
	}
	if _, kept := state.NeonBranch("analytics", "preview/data-pr-12"); !kept || len(state.Neon["analytics"].Deleted) != 0 {
		t.Error("a branch the operator did not create was deleted")
	}
	if _, kept := state.NeonBranch("orders", "main"); !kept {
		t.Error("the production branch was deleted")
	}
}

func keysOf(m map[string]string) []string {
	var keys []string
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

// A Project finds bindings, and their credentials, only in its own namespace.
func TestDatabaseBindingsOfTwoBusinessesStayApart(t *testing.T) {
	sb := database.AddSupabaseProject("teamaref")
	_ = sb
	makeSecret(t, "team-a", "supabase", map[string]string{"token": supabaseToken})
	makeSecret(t, "team-a", "main-db", map[string]string{"DATABASE_URL": "postgres://main-a", "SUPABASE_URL": "https://teamaref.supabase.co"})
	create(t, binding("team-a", "main", v1alpha1.DatabaseBindingSpec{
		Provider: v1alpha1.DatabaseSupabase, APIURL: databaseURL + fakedb.SupabasePath,
		CredentialsSecretRef: &v1alpha1.SecretKeyRef{Name: "supabase"},
		Supabase:             &v1alpha1.SupabaseDatabase{ProjectRef: "teamaref"},
		Production:           v1alpha1.DatabaseProduction{SecretRef: &corev1.LocalObjectReference{Name: "main-db"}},
	}))
	config := map[string]any{"bindingRef": map[string]string{"name": "main"}}
	a := newProject(t, "team-a", "app", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) { phases(t, spec, "database", config) })
	b := newProject(t, "team-b", "app", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) { phases(t, spec, "database", config) })
	head := a.pr(4, stackYAML(web("web")))
	a.sync()
	b.sync()

	waitUntilReady(t, a.production())
	if got, _ := secretOf(a.production(), "database"); got["DATABASE_URL"] != "postgres://main-a" {
		t.Errorf("production copy = %v", keysOf(got))
	}
	// b names the same binding, which exists only in team-a.
	waitForEnvironment(t, b.production(), hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, `waiting for DatabaseBinding "main" in namespace "team-b"`))

	// The preview waits for the branch the provider's Git integration makes.
	waitForEnvironment(t, a.preview(4), hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, "waiting for"))
	a.waitForStatus(head, controller.StatusDeploy, "pending", "waiting for")
	branch := database.AddSupabaseBranch("teamaref", fakedb.SupabaseBranch{Name: "pr-4", PullRequest: 4, Status: "ACTIVE_HEALTHY"})
	resync(t, a.preview(4))
	waitUntilReady(t, a.preview(4))
	got, _ := secretOf(a.preview(4), "database")
	if !strings.Contains(got["SUPABASE_URL"], branch.Ref) || !strings.Contains(got["DATABASE_URL"], branch.Ref) || got["SUPABASE_JWT_SECRET"] == "" {
		t.Errorf("preview Secret keys = %v, want the branch %s", keysOf(got), branch.Ref)
	}
	git.Close(owner, a.repo, 4)
	a.sync()
	waitForNoEnvironment(t, a.preview(4))
	if deleted := database.State().Supabase["teamaref"].Deleted; len(deleted) != 0 {
		t.Errorf("a branch the operator did not create was deleted: %v", deleted)
	}
}

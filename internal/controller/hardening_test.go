package controller_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/controller"
	"github.com/farther-shore/kubernetes-environments/phase/connection"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
	"github.com/farther-shore/kubernetes-environments/test/fakegit"
)

// ---- tenancy: a namespace holding Projects is one tenant ----

// connectorsOf returns the shared connectors of the connector namespace by
// the tenant (the Project namespace) they belong to.
func connectorsOf(t *testing.T) map[string][]appsv1.Deployment {
	t.Helper()
	var list appsv1.DeploymentList
	if err := k8s.List(ctx, &list, client.InNamespace(connectorNamespace), client.MatchingLabels{v1alpha1.LabelComponent: "network-connector"}); err != nil {
		t.Fatal(err)
	}
	out := map[string][]appsv1.Deployment{}
	for _, d := range list.Items {
		out[d.Labels[v1alpha1.LabelTenant]] = append(out[d.Labels[v1alpha1.LabelTenant]], d)
	}
	return out
}

// enroll waits for the connector of a tenant's network to publish its key
// and gives it an enrollment, as a person would.
func enroll(t *testing.T, p *project, network, networkID, secret string) {
	t.Helper()
	tenant := p.obj.Namespace
	var public string
	eventually(t, "the public key of "+tenant+"'s connector", func() error {
		var list corev1.ConfigMapList
		if err := k8s.List(ctx, &list, client.InNamespace(connectorNamespace)); err != nil {
			return err
		}
		for _, cm := range list.Items {
			if cm.Data["network"] == network && cm.Data["tenant"] == tenant && cm.Data["machine.pub"] != "" {
				public = cm.Data["machine.pub"]
				return nil
			}
		}
		return fmt.Errorf("no public key yet")
	})
	token := "enroll-" + tenant + "-" + network
	platform.AddEnrollment(networkID, token, public, time.Minute)
	makeSecret(t, tenant, secret, map[string]string{"enrollment": `{"enrollmentToken":"` + token + `"}`})
	resync(t, p.production())
}

// Two namespaces that name the same private network get a connector each.
// Neither can reach the other's services through it, and one leaving does
// not touch the other's.
func TestNamespacesNeverShareAConnector(t *testing.T) {
	platform.AddNetwork("net_cross", "crossnet")
	configure := func(namespace, slug string) func(*v1alpha1.ProjectSpec) {
		business := withBusiness(t, namespace, slug, "fsk_"+slug)
		return func(spec *v1alpha1.ProjectSpec) {
			business(spec)
			phases(t, spec, connection.Name, connection.Config{
				Previews: connection.ModeConfig{Mode: connection.ModeNone},
				Backends: []connection.Backend{{Backend: "api", Service: "web"}},
				Network:  &connection.Network{Name: "crossnet", ID: "net_cross", EnrollmentTokenSecretRef: &connection.SecretKeyRef{Name: "crossnet-enrollment"}},
			})
		}
	}
	a := newProject(t, "team-a", "north", stackYAML(web("web")), configure("team-a", "biz-cross-a"))
	b := newProject(t, "team-b", "south", stackYAML(web("web")), configure("team-b", "biz-cross-b"))
	a.sync()
	b.sync()
	// Each needs an enrollment of its own: B does not ride on A's.
	enroll(t, a, "crossnet", "net_cross", "crossnet-enrollment")
	waitUntilReady(t, a.production())
	waitForEnvironment(t, b.production(), hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, "the connector on this cluster needs an enrollment"))
	if got := connectorsOf(t); len(got["team-a"]) != 1 || len(got["team-b"]) != 0 {
		t.Fatalf("before team-b enrolled: connectors by tenant = a:%d b:%d, want 1 and 0", len(got["team-a"]), len(got["team-b"]))
	}
	enroll(t, b, "crossnet", "net_cross", "crossnet-enrollment")
	waitUntilReady(t, b.production())

	connectors := connectorsOf(t)
	if len(connectors["team-a"]) != 1 || len(connectors["team-b"]) != 1 {
		t.Fatalf("connectors by tenant = a:%d b:%d, want one each", len(connectors["team-a"]), len(connectors["team-b"]))
	}
	ofA, ofB := connectors["team-a"][0], connectors["team-b"][0]
	keyA, keyB := ofA.Labels[connection.LabelNetwork], ofB.Labels[connection.LabelNetwork]
	if keyA == "" || keyA == keyB || ofA.Name == ofB.Name {
		t.Fatalf("the two tenants' connectors are not apart: %s (%s) and %s (%s)", ofA.Name, keyA, ofB.Name, keyB)
	}
	for p, own := range map[*project]appsv1.Deployment{a: ofA, b: ofB} {
		tenant, key := p.obj.Namespace, own.Labels[connection.LabelNetwork]
		// Only this tenant's connector is let into this tenant's services.
		allow := &networkingv1.NetworkPolicy{}
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: p.production(), Name: "allow-connector-web"}, allow); err != nil {
			t.Fatal(err)
		}
		if from := allow.Spec.Ingress[0].From; len(from) != 1 || from[0].PodSelector.MatchLabels[connection.LabelNetwork] != key {
			t.Errorf("%s admits %+v, want only its own tenant's connector (%s)", p.production(), from, key)
		}
		// And the connector may only connect into its own tenant's namespaces.
		policy := &networkingv1.NetworkPolicy{}
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: connectorNamespace, Name: own.Name}, policy); err != nil {
			t.Fatal(err)
		}
		if policy.Spec.PodSelector.MatchLabels[connection.LabelNetwork] != key {
			t.Errorf("the policy of %s's connector selects %v", tenant, policy.Spec.PodSelector.MatchLabels)
		}
		into := []string{}
		if !slices.ContainsFunc(policy.Spec.Egress, func(rule networkingv1.NetworkPolicyEgressRule) bool {
			return slices.ContainsFunc(rule.Ports, func(port networkingv1.NetworkPolicyPort) bool { return port.Port.IntValue() == 7844 })
		}) {
			t.Errorf("the connector of %s may not reach the tunnel port", tenant)
		}
		for _, rule := range policy.Spec.Egress {
			for _, peer := range rule.To {
				if peer.NamespaceSelector == nil || peer.PodSelector != nil {
					continue // the cluster's DNS
				}
				into = append(into, peer.NamespaceSelector.MatchLabels[v1alpha1.LabelProjectNamespace])
			}
		}
		if len(into) != 1 || into[0] != tenant {
			t.Errorf("the connector of %s may connect into the namespaces of %v, want only its own", tenant, into)
		}
		// What runs as a connector is the operator's choice, with limits.
		c := own.Spec.Template.Spec.Containers[0]
		if c.Image != connectorImage || len(c.Resources.Requests) == 0 || len(c.Resources.Limits) == 0 {
			t.Errorf("connector of %s: image %q resources %+v", tenant, c.Image, c.Resources)
		}
	}

	// One tenant leaving takes its own connector and leaves the other's.
	deleteEnvironmentsOf(t, b)
	waitForNoEnvironment(t, b.production())
	eventually(t, "team-b's connector to be removed", func() error {
		got := connectorsOf(t)
		if len(got["team-b"]) != 0 || len(got["team-a"]) != 1 {
			return fmt.Errorf("connectors by tenant = a:%d b:%d", len(got["team-a"]), len(got["team-b"]))
		}
		return nil
	})
	waitUntilReady(t, a.production())
}

// The connector holds a credential of the private network. What image runs
// as one is the operator's setting: a Project cannot name another.
func TestAProjectCannotChooseTheConnectorImage(t *testing.T) {
	configure := withBusiness(t, operatorNamespace, "biz-image", "fsk_image")
	relay := func(extra map[string]any) map[string]any {
		config := map[string]any{
			"production": map[string]string{"mode": "none"},
			"backends":   []map[string]string{{"backend": "api", "service": "web"}},
		}
		for key, value := range extra {
			config[key] = value
		}
		return config
	}
	p := newProject(t, operatorNamespace, "imagine", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		configure(spec)
		phases(t, spec, connection.Name, relay(map[string]any{"image": "registry.example.com/not-the-connector:1"}))
	})
	p.pr(1, stackYAML(web("web")))
	p.sync()
	waitForEnvironment(t, "imagine-pr-1", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, `unknown field "image"`))
	for field, config := range map[string]map[string]any{
		"resources": {"resources": map[string]any{"limits": map[string]string{"memory": "64Gi"}}},
		"replicas":  {"network": map[string]any{"name": "n", "replicas": 50}},
	} {
		p.update(func(spec *v1alpha1.ProjectSpec) { phases(t, spec, connection.Name, relay(config)) })
		waitForEnvironment(t, "imagine-pr-1", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, `unknown field "`+field+`"`))
	}
	if n := len(deployments(t, "imagine-pr-1")); n != 0 {
		t.Errorf("%d deployments exist although the configuration was refused", n)
	}
	// Without it the relay runs the operator's image.
	p.update(func(spec *v1alpha1.ProjectSpec) { phases(t, spec, connection.Name, relay(nil)) })
	connector := waitForDeployments(t, "imagine-pr-1", "connector-api")["connector-api"]
	if c := connector.Spec.Template.Spec.Containers[0]; c.Image != connectorImage || len(c.Resources.Requests) == 0 || len(c.Resources.Limits) == 0 {
		t.Errorf("relay container: image %q resources %+v", c.Image, c.Resources)
	}
}

// ---- what a preview is trusted with ----

// A preview runs the code of a pull request. It gets the Secrets a Project
// says previews may have, and nothing of production's otherwise.
func TestPreviewsNeverGetProductionSecrets(t *testing.T) {
	makeSecret(t, operatorNamespace, "guard-prod", map[string]string{"PAYMENTS_KEY": "live"})
	makeSecret(t, operatorNamespace, "guard-both", map[string]string{"FLAGS_KEY": "shared"})
	makeSecret(t, operatorNamespace, "guard-fs-live", map[string]string{"FS_SECRET_KEY": "fsk_live"})
	makeSecret(t, operatorNamespace, "guard-fs-test", map[string]string{"FS_SECRET_KEY": "fsk_test"})
	platform.AddBusiness("biz-guard", "fsk_live")
	services := stackYAML(web("web", "    secretEnv: [FLAGS_KEY]\n"))
	p := newProject(t, operatorNamespace, "guard", services, func(spec *v1alpha1.ProjectSpec) {
		spec.Secrets = []v1alpha1.ProjectSecret{
			// Says nothing about environments: production's only.
			{Name: "payments", SecretRef: corev1.LocalObjectReference{Name: "guard-prod"}},
			{Name: "flags", SecretRef: corev1.LocalObjectReference{Name: "guard-both"},
				Environments: []v1alpha1.SecretAudience{v1alpha1.AudienceProduction, v1alpha1.AudiencePreview}},
		}
		spec.Business = &v1alpha1.BusinessSpec{Slug: "biz-guard", SecretKeyRef: v1alpha1.BusinessKeyRef{Name: "guard-fs-live"}}
		phases(t, spec, connection.Name, connection.Config{
			Production: connection.ModeConfig{Mode: connection.ModeNone},
			Backends:   []connection.Backend{{Backend: "api", Service: "web"}},
		})
	})
	p.pr(1, services)
	p.sync()

	var stored v1alpha1.Project
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(p.obj), &stored); err != nil {
		t.Fatal(err)
	}
	if got := stored.Spec.Secrets[0].Environments; len(got) != 1 || got[0] != v1alpha1.AudienceProduction {
		t.Errorf("a secret that names no environments defaults to %v, want [production]", got)
	}

	waitUntilReady(t, "guard-production")
	for _, name := range []string{"payments", "flags", v1alpha1.BusinessSecretName} {
		if _, err := secretOf("guard-production", name); err != nil {
			t.Errorf("production lacks %s: %v", name, err)
		}
	}

	// The preview: no production key, and the phase that needs one says
	// what to set instead of borrowing production's.
	env := waitForEnvironment(t, "guard-pr-1", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, "set spec.business.previewSecretKeyRef"))
	if c := findCondition(env, v1alpha1.ConditionPhasesReady); c.Reason != v1alpha1.ReasonPhaseFailed || !strings.Contains(c.Message, "previews are never given the business's production secret key") {
		t.Errorf("condition = %+v", c)
	}
	if _, err := secretOf("guard-pr-1", "flags"); err != nil {
		t.Errorf("the secret shared with previews is missing: %v", err)
	}
	consistently(t, "production's secrets to stay out of the preview", func() error {
		for _, name := range []string{"payments", v1alpha1.BusinessSecretName} {
			if _, err := secretOf("guard-pr-1", name); !apierrors.IsNotFound(err) {
				return fmt.Errorf("Secret %s is in the preview's namespace (%v)", name, err)
			}
		}
		return nil
	})
	var all corev1.SecretList
	if err := k8s.List(ctx, &all, client.InNamespace("guard-pr-1")); err != nil {
		t.Fatal(err)
	}
	for _, secret := range all.Items {
		for key, value := range secret.Data {
			if string(value) == "live" || string(value) == "fsk_live" {
				t.Errorf("Secret %s/%s of the preview holds a production value", secret.Name, key)
			}
		}
	}

	// With a key named for previews, they get that one.
	platform.AddBusiness("biz-guard", "fsk_test")
	p.update(func(spec *v1alpha1.ProjectSpec) {
		spec.Business.PreviewSecretKeyRef = &v1alpha1.BusinessKeyRef{Name: "guard-fs-test"}
	})
	eventually(t, "the previews' own key", func() error {
		got, err := secretOf("guard-pr-1", v1alpha1.BusinessSecretName)
		if err != nil {
			return err
		}
		if got["FS_SECRET_KEY"] != "fsk_test" {
			return fmt.Errorf("the preview's business key is not the previews' key")
		}
		return nil
	})
	if got, _ := secretOf("guard-production", v1alpha1.BusinessSecretName); got["FS_SECRET_KEY"] != "fsk_live" {
		t.Error("production must keep its own key")
	}

	// A secret that stops being shared with previews is taken away again.
	p.update(func(spec *v1alpha1.ProjectSpec) {
		spec.Secrets[1].Environments = []v1alpha1.SecretAudience{v1alpha1.AudienceProduction}
	})
	eventually(t, "the copy to be removed from the preview", func() error {
		return gone(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "guard-pr-1", Name: "flags"}})
	})
	if _, err := secretOf("guard-production", "flags"); err != nil {
		t.Errorf("production lost the secret too: %v", err)
	}
}

// A stack file comes from a pull request. Naming a service after one of the
// operator's own Secrets must not hand that Secret's values to the service.
func TestAServiceCannotAskForTheOperatorsSecrets(t *testing.T) {
	// "vault" is not a name the operator refuses; the Secret is marked as
	// the operator's by its label, as every Secret it and its phases write is.
	p := newProject(t, operatorNamespace, "labels", stackYAML(web("vault", "    secretEnv: [token]\n")), nil)
	p.sync()
	waitForEnvironment(t, "labels-production", hasCondition(v1alpha1.ConditionSecretsMissing, metav1.ConditionTrue, `service "vault" needs token`))
	managed := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "labels-production", Name: "vault", Labels: map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue}},
		StringData: map[string]string{"token": "the-repository-token"},
	}
	if err := k8s.Create(ctx, managed); err != nil {
		t.Fatal(err)
	}
	resync(t, "labels-production")
	consistently(t, "the operator's Secret to stay out of reach", func() error {
		env, err := getEnvironment("labels-production")
		if err != nil {
			return err
		}
		if err := hasCondition(v1alpha1.ConditionSecretsMissing, metav1.ConditionTrue, `service "vault" needs token`)(env); err != nil {
			return err
		}
		if n := len(deployments(t, "labels-production")); n != 0 {
			return fmt.Errorf("the service was deployed with a Secret that is the operator's")
		}
		return nil
	})
	// A Secret a person made under that name is the service's.
	if err := k8s.Delete(ctx, managed); err != nil {
		t.Fatal(err)
	}
	makeSecret(t, "labels-production", "vault", map[string]string{"token": "the-service's-own"})
	resync(t, "labels-production")
	waitForDeployments(t, "labels-production", "vault")

	// And a service may not be named like a Secret the operator keeps.
	bad := p.pr(1, stackYAML(web("connection-state", "    secretEnv: [CLOUD_TOKEN]\n")))
	p.sync()
	p.waitForStatus(bad, controller.StatusDeploy, "failure", "connection-state")
	waitForEnvironment(t, "labels-pr-1", hasCondition(v1alpha1.ConditionSourceResolved, metav1.ConditionFalse, `"connection-state" cannot be a service name: the name is used by the connection phase`))
}

func awaiting(t *testing.T, p *project) map[int]string {
	t.Helper()
	var current v1alpha1.Project
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(p.obj), &current); err != nil {
		t.Fatal(err)
	}
	out := map[int]string{}
	for _, waiting := range current.Status.AwaitingApproval {
		out[waiting.PullRequest] = waiting.Commit
	}
	return out
}

// Whoever can open a pull request can make the cluster run their code. So
// only pull requests of the repository's own people get an environment by
// themselves; anyone else's waits for a maintainer, commit by commit.
func TestOutsidersNeedAMaintainersApprovalForEachCommit(t *testing.T) {
	p := newProject(t, operatorNamespace, "door", stackYAML(web("web")), nil)
	insider := git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 1, Files: stackYAML(web("web")), Author: "COLLABORATOR"})
	first := git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 2, Files: stackYAML(web("web")), Author: "CONTRIBUTOR"})
	p.sync()
	waitForEnvironment(t, "door-pr-1", atCommit(insider))
	p.waitForComment(2, "has no preview environment", "not a collaborator", "add the label `safe-to-preview` to approve commit `"+first[:7]+"`")
	p.waitForStatus(first, controller.StatusDeploy, "pending", "waiting for a maintainer to approve")
	if _, err := getEnvironment("door-pr-2"); !apierrors.IsNotFound(err) {
		t.Fatalf("an outsider's pull request got an environment without approval (%v)", err)
	}
	eventually(t, "the commit that awaits approval to be on record", func() error {
		if got := awaiting(t, p); got[2] != first {
			return fmt.Errorf("awaiting approval = %v", got)
		}
		return nil
	})

	// The maintainer adds the label: that commit, and only that commit, runs.
	git.SetLabels(owner, p.repo, 2, "safe-to-preview")
	p.sync()
	env := waitForEnvironment(t, "door-pr-2", atCommit(first))
	if env.Annotations[v1alpha1.AnnotationApprovedCommit] != first || env.Spec.Fork {
		t.Errorf("approved-commit = %q, fork = %v", env.Annotations[v1alpha1.AnnotationApprovedCommit], env.Spec.Fork)
	}
	waitUntilReady(t, "door-pr-2")

	// The author pushes again. The label is still there; it approved the
	// first commit. The environment stays where it was approved.
	second := git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 2, Files: stackYAML(web("web"), worker("miner")), Author: "CONTRIBUTOR", Labels: []string{"safe-to-preview"}})
	p.sync()
	p.waitForComment(2, "Waiting for approval", "commit `"+second[:7]+"` was pushed after a maintainer approved commit `"+first[:7]+"`")
	p.waitForStatus(second, controller.StatusDeploy, "pending", "waiting for a maintainer to approve")
	consistently(t, "the environment to stay on the approved commit", func() error {
		env, err := getEnvironment("door-pr-2")
		if err != nil {
			return err
		}
		if _, deployed := deployments(t, "door-pr-2")["miner"]; deployed {
			return fmt.Errorf("the unapproved commit's service was deployed")
		}
		return atCommit(first)(env)
	})

	// Taking the label off withdraws the approval; putting it back after
	// the operator said which commit waits approves that one.
	git.SetLabels(owner, p.repo, 2)
	p.sync()
	waitForNoEnvironment(t, "door-pr-2")
	p.waitForComment(2, "add the label `safe-to-preview` to approve commit `"+second[:7]+"`")
	git.SetLabels(owner, p.repo, 2, "safe-to-preview")
	p.sync()
	waitForEnvironment(t, "door-pr-2", atCommit(second))

	// A label that was there before the operator ever saw the commit
	// without it approves nothing.
	third := git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 3, Files: stackYAML(web("web")), Author: "NONE", Labels: []string{"safe-to-preview"}})
	p.sync()
	p.waitForComment(3, "was already there when commit `"+third[:7]+"` appeared")
	if _, err := getEnvironment("door-pr-3"); !apierrors.IsNotFound(err) {
		t.Errorf("a label nobody added for this commit counted as an approval (%v)", err)
	}

	// A project may open the door to everyone.
	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Previews.Authors = v1alpha1.AuthorsAnyone })
	p.sync()
	waitForEnvironment(t, "door-pr-3", atCommit(third))
}

// Taking the label off removes the environment, which takes a while. An
// approval given meanwhile is for the next one, and must not get lost.
func TestAnApprovalGivenWhileThePreviewIsBeingRemovedCounts(t *testing.T) {
	const hold = "test.example.com/hold"
	p := newProject(t, operatorNamespace, "revolving", stackYAML(web("web")), nil)
	head := git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 2, Files: stackYAML(web("web")), Author: "CONTRIBUTOR"})
	recorded := func() {
		t.Helper()
		eventually(t, "the commit to be on record as awaiting approval", func() error {
			if got := awaiting(t, p); got[2] != head {
				return fmt.Errorf("awaiting approval = %v", got)
			}
			return nil
		})
	}
	p.sync()
	recorded()
	git.SetLabels(owner, p.repo, 2, "safe-to-preview")
	p.sync()
	env := waitForEnvironment(t, "revolving-pr-2", atCommit(head))
	setFinalizer := func(add bool) {
		t.Helper()
		body := `{"metadata":{"finalizers":["` + v1alpha1.Finalizer + `","` + hold + `"]}}`
		if !add {
			body = `{"metadata":{"finalizers":[]}}`
		}
		if err := k8s.Patch(ctx, env, client.RawPatch(types.MergePatchType, []byte(body))); err != nil {
			t.Fatal(err)
		}
	}
	setFinalizer(true)
	git.SetLabels(owner, p.repo, 2)
	p.sync()
	recorded()
	git.SetLabels(owner, p.repo, 2, "safe-to-preview")
	for range 2 { // however many polls the removal takes
		p.sync()
		if env = mustEnv(t, "revolving-pr-2"); env.DeletionTimestamp.IsZero() {
			t.Fatal("the environment is not being removed")
		}
		recorded()
	}
	eventually(t, "only the test to hold the environment", func() error {
		if env = mustEnv(t, "revolving-pr-2"); len(env.Finalizers) != 1 {
			return fmt.Errorf("finalizers = %v", env.Finalizers)
		}
		return nil
	})
	setFinalizer(false)
	eventually(t, "the approved environment to be back", func() error {
		p.sync()
		env, err := getEnvironment("revolving-pr-2")
		if err != nil {
			return err
		}
		if !env.DeletionTimestamp.IsZero() || env.Annotations[v1alpha1.AnnotationApprovedCommit] != head {
			return fmt.Errorf("deleted at %v, approved %q", env.DeletionTimestamp, env.Annotations[v1alpha1.AnnotationApprovedCommit])
		}
		return nil
	})
}

// Labels can be put on a namespace by anyone who may create one. A
// namespace that only looks like the environment's receives nothing.
func TestANamespaceWithForgedLabelsIsNotAdopted(t *testing.T) {
	makeSecret(t, operatorNamespace, "decoy-keys", map[string]string{"API_KEY": "secret"})
	theirs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "decoy-production",
		Annotations: map[string]string{v1alpha1.AnnotationNamespaceClaim: "guess"},
		Labels: map[string]string{
			v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue, v1alpha1.LabelEnvironment: "decoy-production",
			v1alpha1.LabelProject: "decoy", v1alpha1.LabelProjectNamespace: operatorNamespace, v1alpha1.LabelKind: "Production",
		}}}
	if err := k8s.Create(ctx, theirs); err != nil {
		t.Fatal(err)
	}
	p := newProject(t, operatorNamespace, "decoy", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		spec.Secrets = []v1alpha1.ProjectSecret{{Name: "keys", SecretRef: corev1.LocalObjectReference{Name: "decoy-keys"}}}
	})
	p.sync()
	env := waitForEnvironment(t, "decoy-production", hasCondition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionFalse,
		`namespace "decoy-production" already exists and is not the one on record for this environment`))
	if said := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionWorkloadsReady).Message; strings.Contains(said, "delete it or") || !strings.Contains(said, "do not delete it") {
		t.Errorf("the advice could cost somebody production: %q", said)
	}
	if _, err := secretOf("decoy-production", "keys"); !apierrors.IsNotFound(err) {
		t.Errorf("the project's secret was put into somebody else's namespace (%v)", err)
	}
	if err := k8s.Delete(ctx, env); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the environment to be gone", func() error {
		current, err := getEnvironment("decoy-production")
		if err == nil && current.UID == env.UID {
			return fmt.Errorf("still there")
		}
		return nil
	})
	var ns corev1.Namespace
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(theirs), &ns); err != nil || !ns.DeletionTimestamp.IsZero() {
		t.Errorf("somebody else's namespace was deleted (%v)", err)
	}
}

// Restoring a cluster gives a namespace another UID. The two ways out that
// docs/security.md describes work: handing the namespace back, and letting an
// environment that is being deleted go without its clean-up.
func TestARestoredNamespaceCanBeHandedBack(t *testing.T) {
	p := newProject(t, operatorNamespace, "restored", stackYAML(web("web")), nil)
	p.sync()
	const production = "restored-production"
	waitUntilReady(t, production)
	patch := func(body string) {
		t.Helper()
		env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: production}}
		if err := k8s.Status().Patch(ctx, env, client.RawPatch(types.MergePatchType, []byte(body))); err != nil {
			t.Fatal(err)
		}
	}
	ns := &corev1.Namespace{}
	if err := k8s.Get(ctx, client.ObjectKey{Name: production}, ns); err != nil {
		t.Fatal(err)
	}
	conflict := "already exists and is not the one on record"

	patch(`{"status":{"namespaceUID":"before-the-restore","namespaceClaim":""}}`)
	resync(t, production)
	waitForEnvironment(t, production, hasCondition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionFalse, conflict))
	patch(fmt.Sprintf(`{"status":{"namespaceUID":%q}}`, ns.UID))
	resync(t, production)
	waitUntilReady(t, production)

	// Being deleted, with something on record to clean up.
	patch(`{"status":{"namespaceUID":"before-the-restore","phaseState":{"database":"{}"}}}`)
	env := mustEnv(t, production)
	if err := k8s.Delete(ctx, env); err != nil {
		t.Fatal(err)
	}
	waitForEnvironment(t, production, hasCondition(v1alpha1.ConditionTerminating, metav1.ConditionTrue, conflict))
	patch(`{"status":{"phaseState":null}}`)
	eventually(t, "the environment to be gone", func() error {
		if current, err := getEnvironment(production); err == nil && current.UID == env.UID {
			return fmt.Errorf("still there: %+v", current.Status.Conditions)
		}
		return nil
	})
	if err := k8s.Get(ctx, client.ObjectKey{Name: production}, ns); err != nil || !ns.DeletionTimestamp.IsZero() {
		t.Errorf("the namespace was deleted (%v)", err)
	}
}

// Environments are cluster-wide. One that another project owns is not
// touched, and the project that wanted its name is told.
func TestAnEnvironmentNameThatIsTakenIsReported(t *testing.T) {
	other := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "squat-production"},
		Spec: v1alpha1.EnvironmentSpec{
			ProjectRef: v1alpha1.ProjectReference{Namespace: "team-b", Name: "nothing"},
			Kind:       v1alpha1.KindProduction, Commit: "1111111111111111111111111111111111111111",
			Stack: v1alpha1.Stack{Services: []v1alpha1.Service{{Name: "demo", Image: "registry.example.com/demo:1", Port: 80}}},
		},
	}
	create(t, other)
	p := newProject(t, operatorNamespace, "squat", stackYAML(web("web")), nil)
	p.sync()
	eventually(t, "the project to say whose the environment is", func() error {
		var current v1alpha1.Project
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(p.obj), &current); err != nil {
			return err
		}
		synced := meta.FindStatusCondition(current.Status.Conditions, v1alpha1.ProjectSynced)
		if synced == nil || !strings.Contains(synced.Message, `belongs to Project "nothing" in namespace "team-b"`) {
			return fmt.Errorf("Synced = %+v", synced)
		}
		return nil
	})
}

// Namespaces are named after a Project, so a name that no namespace can have
// is refused when the Project is made, not left waiting for one.
func TestAProjectNameThatNoNamespaceCanHaveIsRefused(t *testing.T) {
	for name, fine := range map[string]bool{"shop-js": true, "shop.js": false} {
		project := &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name},
			Spec: v1alpha1.ProjectSpec{Repository: v1alpha1.Repository{Owner: owner, Name: "shop.js",
				CredentialsSecretRef: v1alpha1.SecretKeyRef{Name: "token"}}}}
		err := k8s.Create(ctx, project, client.DryRunAll)
		if fine && err != nil || !fine && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "namespaces are named after it")) {
			t.Errorf("Project %q: %v; want it accepted: %v", name, err, fine)
		}
	}
}

// ---- the Environment object ----

// What an Environment belongs to never changes: otherwise changing it would
// make the operator hand one Project's Secrets to another's namespace.
func TestEnvironmentIdentityCannotBeChanged(t *testing.T) {
	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "fixed-identity"},
		Spec: v1alpha1.EnvironmentSpec{
			ProjectRef: v1alpha1.ProjectReference{Namespace: "team-a", Name: "nothing"},
			Kind:       v1alpha1.KindPreview, PullRequest: 4, Commit: "1111111111111111111111111111111111111111",
			Stack: v1alpha1.Stack{Services: []v1alpha1.Service{{Name: "demo", Image: "registry.example.com/demo:1", Port: 80}}},
		},
	}
	if err := k8s.Create(ctx, env); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, env) })
	for field, change := range map[string]func(*v1alpha1.EnvironmentSpec){
		"projectRef":  func(spec *v1alpha1.EnvironmentSpec) { spec.ProjectRef.Namespace = "team-b" },
		"kind":        func(spec *v1alpha1.EnvironmentSpec) { spec.Kind = v1alpha1.KindProduction; spec.PullRequest = 0 },
		"pullRequest": func(spec *v1alpha1.EnvironmentSpec) { spec.PullRequest = 5 },
		"fork":        func(spec *v1alpha1.EnvironmentSpec) { spec.Fork = true },
	} {
		var err error
		for attempt := 0; attempt < 20; attempt++ {
			var current *v1alpha1.Environment
			if current, err = getEnvironment("fixed-identity"); err != nil {
				t.Fatal(err)
			}
			change(&current.Spec)
			// The operator writes to the object too; try again on a conflict.
			if err = k8s.Update(ctx, current); !apierrors.IsConflict(err) {
				break
			}
		}
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), field) || !strings.Contains(err.Error(), "cannot be changed") {
			t.Errorf("changing %s: %v, want it refused as something that cannot be changed", field, err)
		}
	}
	// What does change is still accepted.
	eventually(t, "a new commit", func() error {
		current, err := getEnvironment("fixed-identity")
		if err != nil {
			return err
		}
		current.Spec.Commit = "2222222222222222222222222222222222222222"
		return k8s.Update(ctx, current)
	})
}

// ---- one pull request's trouble is its own ----

func projectCondition(p *project, conditionType string) *metav1.Condition {
	var current v1alpha1.Project
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(p.obj), &current); err != nil {
		return nil
	}
	return meta.FindStatusCondition(current.Status.Conditions, conditionType)
}

func TestOneBadPullRequestDoesNotBlockTheOthers(t *testing.T) {
	p := newProject(t, operatorNamespace, "queue", stackYAML(web("web")), nil)
	good := p.pr(1, stackYAML(web("web")))
	p.pr(2, stackYAML(web("web")))
	p.pr(3, stackYAML(web("web")))
	p.sync()
	waitForEnvironment(t, "queue-pr-1", atCommit(good))
	waitForEnvironment(t, "queue-pr-2", nil)
	waitForEnvironment(t, "queue-pr-3", nil)

	// Pull request 1 gets a commit the Git host cannot serve. In the same
	// poll, 2 gets a new commit, 3 is closed and 4 is opened.
	broken := p.pr(1, stackYAML(web("web"), worker("extra")))
	git.BreakCommit(broken, true)
	next := p.pr(2, stackYAML(web("web"), worker("mailer")))
	git.Close(owner, p.repo, 3)
	fresh := p.pr(4, stackYAML(web("web")))
	p.sync()

	waitForEnvironment(t, "queue-pr-2", atCommit(next))
	waitForEnvironment(t, "queue-pr-4", atCommit(fresh))
	waitForNoEnvironment(t, "queue-pr-3")
	// The one in trouble keeps its last good commit, and says so where
	// its author looks: on the environment, the pull request, the commit.
	env := waitForEnvironment(t, "queue-pr-1", hasCondition(v1alpha1.ConditionSourceResolved, metav1.ConditionFalse, "could not bring the environment to commit "+broken[:7]))
	if env.Spec.Commit != good {
		t.Errorf("the environment left its last good commit for %.7s", env.Spec.Commit)
	}
	p.waitForStatus(broken, controller.StatusDeploy, "failure", "could not bring the environment to commit")
	p.waitForComment(1, "The newest commit cannot be deployed", "It is tried again at the next poll")
	eventually(t, "the project to say which pull request failed", func() error {
		c := projectCondition(p, v1alpha1.ProjectSynced)
		if c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "pull request #1") {
			return fmt.Errorf("Synced = %+v", c)
		}
		return nil
	})

	// It heals by itself once the Git host does.
	git.BreakCommit(broken, false)
	p.sync()
	waitForEnvironment(t, "queue-pr-1", atCommit(broken))
	waitForEnvironment(t, "queue-pr-1", hasCondition(v1alpha1.ConditionSourceResolved, metav1.ConditionTrue, ""))
}

// Deleting a preview can delete its database branch.
// A pull request missing from one answer of the Git host is not reason enough.
func TestAnEnvironmentIsOnlyDeletedWhenItsPullRequestIsReallyClosed(t *testing.T) {
	p := newProject(t, operatorNamespace, "census", stackYAML(web("web")), nil)
	for n := 1; n <= 3; n++ {
		p.pr(n, stackYAML(web("web")))
	}
	p.sync()
	names := []string{"census-pr-1", "census-pr-2", "census-pr-3"}
	for _, name := range names {
		waitForEnvironment(t, name, nil)
	}
	allStay := func(what string) {
		t.Helper()
		consistently(t, what, func() error {
			for _, name := range names {
				env, err := getEnvironment(name)
				if err != nil {
					return fmt.Errorf("%s: %v", name, err)
				}
				if !env.DeletionTimestamp.IsZero() {
					return fmt.Errorf("%s is being deleted although its pull request is open", name)
				}
			}
			return nil
		})
	}

	// A list that leaves one out (a page boundary that moved while the
	// list was being read). The pull request is open when asked directly,
	// and goes on being followed.
	git.HideFromList(owner, p.repo, 2, true)
	moved := p.pr(2, stackYAML(web("web"), worker("mailer")))
	p.sync()
	waitForEnvironment(t, "census-pr-2", atCommit(moved))
	allStay("an environment whose pull request is missing from the list")

	// A list that comes back empty.
	git.HideFromList(owner, p.repo, 1, true)
	git.HideFromList(owner, p.repo, 3, true)
	p.sync()
	allStay("environments after an empty list")

	// The question cannot be answered: keep, and say so.
	git.BreakPullLookups(true)
	p.sync()
	eventually(t, "the project to say what it could not find out", func() error {
		c := projectCondition(p, v1alpha1.ProjectSynced)
		if c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "could not be asked about") || !strings.Contains(c.Message, "is kept") {
			return fmt.Errorf("Synced = %+v", c)
		}
		return nil
	})
	allStay("environments while the Git host cannot be asked")
	git.BreakPullLookups(false)

	// Really closed: gone. The others stay.
	git.Close(owner, p.repo, 3)
	p.sync()
	waitForNoEnvironment(t, "census-pr-3")
	names = names[:2]
	allStay("the environments of open pull requests")
}

// The operator holds tokens. A Project or a DatabaseBinding cannot make it
// send them to an address inside the cluster.
func TestAPIURLsInsideTheClusterAreRefused(t *testing.T) {
	p := newProject(t, operatorNamespace, "inward", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		spec.Repository.APIURL = "https://kubernetes.default.svc/api/v1/namespaces/kube-system/secrets"
	})
	eventually(t, "the refusal", func() error {
		c := projectCondition(p, v1alpha1.ProjectSynced)
		if c == nil || c.Reason != "APIURLNotAllowed" || !strings.Contains(c.Message, "spec.repository.apiURL") || !strings.Contains(c.Message, "inside the cluster") {
			return fmt.Errorf("Synced = %+v", c)
		}
		return nil
	})
	for _, bad := range []string{"https://user:pw@example.com", "https://example.com/api?x=1", "ftp://example.com", "https://169.254.169.254/latest"} {
		p.update(func(spec *v1alpha1.ProjectSpec) { spec.Repository.APIURL = bad })
		eventually(t, "the refusal of "+bad, func() error {
			c := projectCondition(p, v1alpha1.ProjectSynced)
			if c == nil || c.Reason != "APIURLNotAllowed" || !strings.Contains(c.Message, bad) {
				return fmt.Errorf("Synced = %+v", c)
			}
			return nil
		})
	}
	if _, err := getEnvironment("inward-production"); !apierrors.IsNotFound(err) {
		t.Errorf("an environment was made from a refused URL (%v)", err)
	}
	// A Project that is refused is not looked at again by itself. Deleting it
	// still removes it.
	if err := k8s.Delete(ctx, p.obj); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the refused project to be gone", func() error {
		return gone(&v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: p.obj.Namespace, Name: p.obj.Name}})
	})

	// The same for the provider a DatabaseBinding names.
	before := database.Requests()
	makeSecret(t, operatorNamespace, "inward-neon", map[string]string{"token": neonToken})
	create(t, binding(operatorNamespace, "inward", v1alpha1.DatabaseBindingSpec{
		Provider: v1alpha1.DatabaseNeon, APIURL: "https://10.96.0.1/api/v2",
		CredentialsSecretRef: &v1alpha1.SecretKeyRef{Name: "inward-neon"},
		Neon:                 &v1alpha1.NeonDatabase{ProjectID: "orders", Database: "app", Role: "app"},
	}))
	q := newProject(t, operatorNamespace, "inward-db", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		phases(t, spec, "database", map[string]any{"bindingRef": map[string]string{"name": "inward"}})
	})
	q.sync()
	env := waitForEnvironment(t, "inward-db-production", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, `apiURL "https://10.96.0.1/api/v2" cannot be used`))
	if c := findCondition(env, v1alpha1.ConditionPhasesReady); c.Reason != v1alpha1.ReasonPhaseFailed {
		t.Errorf("reason = %q, want Failed", c.Reason)
	}
	if after := database.Requests(); after != before {
		t.Errorf("%d requests were made although the URL was refused", after-before)
	}
}

// ---- nothing is left behind ----

// What a phase created outside the cluster is on record on the Environment
// itself. Deleting the environment's namespace by hand therefore loses
// nothing: the branch is still removed.
func TestCleanupSurvivesANamespaceDeletedBehindTheOperatorsBack(t *testing.T) {
	database.AddNeonProject("ledger", "main")
	makeSecret(t, operatorNamespace, "ledger-neon", map[string]string{"token": neonToken})
	create(t, binding(operatorNamespace, "ledger", v1alpha1.DatabaseBindingSpec{
		Provider: v1alpha1.DatabaseNeon, APIURL: databaseURL + fakedb.NeonPath,
		CredentialsSecretRef: &v1alpha1.SecretKeyRef{Name: "ledger-neon"},
		Neon:                 &v1alpha1.NeonDatabase{ProjectID: "ledger", Database: "app", Role: "app"},
		Previews:             v1alpha1.DatabasePreviews{Create: true},
	}))
	p := newProject(t, operatorNamespace, "ledger", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		phases(t, spec, "database", map[string]any{"bindingRef": map[string]string{"name": "ledger"}})
	})
	p.pr(5, stackYAML(web("web")))
	p.sync()
	env := waitUntilReady(t, "ledger-pr-5")
	branch, ok := database.State().NeonBranch("ledger", "preview/ledger-pr-5")
	if !ok {
		t.Fatal("the branch was not created")
	}
	// The record is on the Environment, not only in its namespace.
	if !strings.Contains(env.Status.PhaseState["database"], branch.ID) {
		t.Fatalf("status.phaseState = %v", env.Status.PhaseState)
	}

	// Someone deletes the namespace by hand, and with it everything in it.
	// (The test's control plane runs nothing that empties a deleted
	// namespace, so the test takes away what deleting it would.)
	for _, list := range []client.ObjectList{&corev1.ConfigMapList{}, &corev1.SecretList{}, &batchv1.JobList{}} {
		if err := k8s.List(ctx, list, client.InNamespace("ledger-pr-5")); err != nil {
			t.Fatal(err)
		}
		_ = meta.EachListItem(list, func(obj runtime.Object) error {
			return client.IgnoreNotFound(k8s.Delete(ctx, obj.(client.Object), client.PropagationPolicy(metav1.DeletePropagationBackground)))
		})
	}
	// Then the pull request is closed.
	git.Close(owner, p.repo, 5)
	p.sync()
	waitForNoEnvironment(t, "ledger-pr-5")
	if deleted := database.State().Neon["ledger"].Deleted; len(deleted) != 1 || deleted[0] != branch.ID {
		t.Errorf("deleted branches = %v, want [%s]: the branch was left behind", deleted, branch.ID)
	}
}

// A provider can create a branch and fail to say so. The operator wrote
// down that it was about to create it before it asked, so the branch is
// still known to be its own, and is deleted with the environment.
func TestABranchWhoseCreationWasNeverConfirmedIsStillDeleted(t *testing.T) {
	database.AddNeonProject("lost", "main")
	makeSecret(t, operatorNamespace, "lost-neon", map[string]string{"token": neonToken})
	create(t, binding(operatorNamespace, "lost", v1alpha1.DatabaseBindingSpec{
		Provider: v1alpha1.DatabaseNeon, APIURL: databaseURL + fakedb.NeonPath,
		CredentialsSecretRef: &v1alpha1.SecretKeyRef{Name: "lost-neon"},
		Neon:                 &v1alpha1.NeonDatabase{ProjectID: "lost", Database: "app", Role: "app"},
		Previews:             v1alpha1.DatabasePreviews{Create: true},
	}))
	p := newProject(t, operatorNamespace, "lost", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		phases(t, spec, "database", map[string]any{"bindingRef": map[string]string{"name": "lost"}})
	})
	database.SetNeonSettings(fakedb.NeonSettings{LoseCreateAnswers: 1})
	t.Cleanup(func() { database.SetNeonSettings(fakedb.NeonSettings{}) })
	p.pr(8, stackYAML(web("web")))
	p.sync()
	var branch fakedb.NeonBranch
	eventually(t, "the branch to exist at the provider", func() error {
		var ok bool
		if branch, ok = database.State().NeonBranch("lost", "preview/lost-pr-8"); !ok {
			return fmt.Errorf("not created")
		}
		return nil
	})
	waitUntilReady(t, "lost-pr-8")
	if created := database.State().Neon["lost"].Created; len(created) != 1 {
		t.Errorf("%d branches were created, want the one", len(created))
	}

	git.Close(owner, p.repo, 8)
	p.sync()
	waitForNoEnvironment(t, "lost-pr-8")
	if deleted := database.State().Neon["lost"].Deleted; len(deleted) != 1 || deleted[0] != branch.ID {
		t.Errorf("deleted branches = %v, want [%s]: a branch the operator created was left behind", deleted, branch.ID)
	}
}

// ---- turning something off undoes it ----

func TestTurningAPhaseOrExposureOffUndoesIt(t *testing.T) {
	database.AddNeonProject("toggle", "main")
	makeSecret(t, operatorNamespace, "toggle-neon", map[string]string{"token": neonToken})
	create(t, binding(operatorNamespace, "toggle", v1alpha1.DatabaseBindingSpec{
		Provider: v1alpha1.DatabaseNeon, APIURL: databaseURL + fakedb.NeonPath,
		CredentialsSecretRef: &v1alpha1.SecretKeyRef{Name: "toggle-neon"},
		Neon:                 &v1alpha1.NeonDatabase{ProjectID: "toggle", Database: "app", Role: "app"},
		Previews:             v1alpha1.DatabasePreviews{Create: true},
	}))
	public := web("web", "    public: true\n")
	p := newProject(t, operatorNamespace, "toggle", stackYAML(public), func(spec *v1alpha1.ProjectSpec) {
		spec.Exposure = v1alpha1.ExposureSpec{Mode: v1alpha1.ExposureGateway, Gateway: &v1alpha1.GatewayExposure{
			ParentRef:        v1alpha1.GatewayParentRef{Name: "public", Namespace: "gateways"},
			HostnameTemplate: "{{.Service}}-{{.Environment}}.preview.example.com",
		}}
		phases(t, spec, "database", map[string]any{"bindingRef": map[string]string{"name": "toggle"}})
	})
	p.pr(6, stackYAML(public))
	p.sync()
	env := waitUntilReady(t, "toggle-pr-6")
	if got := strings.Join(env.Status.ActivePhases, ","); !strings.Contains(got, "database") || !strings.Contains(got, "exposure-gateway") {
		t.Fatalf("status.activePhases = %q", got)
	}
	branch, ok := database.State().NeonBranch("toggle", "preview/toggle-pr-6")
	if !ok {
		t.Fatal("the branch was not created")
	}
	route := &unstructured.Unstructured{}
	route.SetAPIVersion("gateway.networking.k8s.io/v1")
	route.SetKind("HTTPRoute")
	route.SetNamespace("toggle-pr-6")
	route.SetName("web")
	allow := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "toggle-pr-6", Name: "allow-from-gateway"}}
	for _, obj := range []client.Object{route, allow} {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatalf("%T: %v", obj, err)
		}
	}

	// Exposure off: the service must stop being reachable from outside.
	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Exposure = v1alpha1.ExposureSpec{Mode: v1alpha1.ExposureNone} })
	eventually(t, "the route and the way in from the Gateway to be removed", func() error {
		if err := gone(route); err != nil {
			return err
		}
		return gone(allow)
	})
	waitForEnvironment(t, "toggle-pr-6", hasCondition(v1alpha1.ConditionExposed, metav1.ConditionFalse, "have no outside URL"))

	// The database phase off: its branch is deleted, its Secret is taken
	// away, and the environment goes on without it.
	p.update(func(spec *v1alpha1.ProjectSpec) { delete(spec.Phases, "database") })
	eventually(t, "the branch to be deleted", func() error {
		if deleted := database.State().Neon["toggle"].Deleted; len(deleted) != 1 || deleted[0] != branch.ID {
			return fmt.Errorf("deleted branches = %v", deleted)
		}
		return gone(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "toggle-pr-6", Name: "database"}})
	})
	env = waitUntilReady(t, "toggle-pr-6")
	if len(env.Status.ActivePhases) != 0 || len(env.Status.PhaseState) != 0 {
		t.Errorf("after turning everything off: activePhases = %v, phaseState = %v", env.Status.ActivePhases, env.Status.PhaseState)
	}
	// The phase is on record as off just before the service is changed.
	eventually(t, "the service to stop reading the database's Secret", func() error {
		if from := deployments(t, "toggle-pr-6")["web"].Spec.Template.Spec.Containers[0].EnvFrom; len(from) != 0 {
			return fmt.Errorf("it still reads %+v", from)
		}
		return nil
	})
}

// ---- workloads ----

// A service that goes from a fixed number of replicas to autoscaling keeps
// the replicas it has; it does not fall to one until the autoscaler notices.
func TestReplicasAreKeptWhenAutoscalingTakesOver(t *testing.T) {
	fixed := "  - name: web\n    image: registry.example.com/web:1\n    port: 8080\n    replicas: 5\n    resources: {requests: {cpu: 100m}}\n"
	scaled := "  - name: web\n    image: registry.example.com/web:1\n    port: 8080\n    resources: {requests: {cpu: 100m}}\n    autoscaling: {min: 2, max: 8, targetCPU: 60}\n"
	p := newProject(t, operatorNamespace, "handover", stackYAML(fixed), nil)
	p.sync()
	eventually(t, "five replicas", func() error {
		if d := deployments(t, "handover-production")["web"]; d == nil || d.Spec.Replicas == nil || *d.Spec.Replicas != 5 {
			return fmt.Errorf("not yet")
		}
		return nil
	})
	head := git.Commit(owner, p.repo, "main", stackYAML(scaled))
	p.release()
	p.sync()
	waitForEnvironment(t, "handover-production", func(env *v1alpha1.Environment) error {
		if env.Status.ObservedCommit != head {
			return fmt.Errorf("not deployed yet")
		}
		return nil
	})
	d := deployments(t, "handover-production")["web"]
	if d.Spec.Replicas == nil || *d.Spec.Replicas != 5 {
		t.Fatalf("replicas after switching to autoscaling = %v, want the 5 it had", d.Spec.Replicas)
	}
	// From here the count is the autoscaler's: the operator does not set it back.
	d.Spec.Replicas = new(int32)
	*d.Spec.Replicas = 7
	if err := k8s.Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	resync(t, "handover-production")
	consistently(t, "the autoscaler's count to stand", func() error {
		if d := deployments(t, "handover-production")["web"]; *d.Spec.Replicas != 7 {
			return fmt.Errorf("replicas = %d, want the autoscaler's 7", *d.Spec.Replicas)
		}
		return nil
	})
}

// Code from a stack file runs with few privileges unless the service says
// it needs more; scheduled jobs have a deadline to start by; and pods can
// send DNS queries to the cluster's DNS only.
func TestWorkloadsRunWithFewPrivileges(t *testing.T) {
	services := web("web") +
		"  - name: legacy\n    type: worker\n    image: registry.example.com/legacy:1\n    relaxedSecurity: true\n" +
		"  - name: nightly\n    type: cron\n    image: registry.example.com/jobs:1\n    schedule: \"0 3 * * *\"\n"
	p := newProject(t, operatorNamespace, "tight", stackYAML(services), nil)
	p.sync()
	got := waitForDeployments(t, "tight-production", "web", "legacy")
	sc := got["web"].Spec.Template.Spec.Containers[0].SecurityContext
	if sc == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" ||
		sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("security context of a service = %+v", sc)
	}
	if sc != nil && sc.RunAsNonRoot != nil {
		t.Error("running as another user is not forced: many images only start as the user they were built for")
	}
	if relaxed := got["legacy"].Spec.Template.Spec.Containers[0].SecurityContext; relaxed != nil {
		t.Errorf("a service that asked for relaxedSecurity got %+v", relaxed)
	}
	var cron batchv1.CronJob
	eventually(t, "the cron job", func() error {
		return k8s.Get(ctx, client.ObjectKey{Namespace: "tight-production", Name: "nightly"}, &cron)
	})
	if cron.Spec.StartingDeadlineSeconds == nil || *cron.Spec.StartingDeadlineSeconds <= 0 {
		t.Error("a cron job has no deadline to start by")
	}
	if sc := cron.Spec.JobTemplate.Spec.Template.Spec.Containers[0].SecurityContext; sc == nil || sc.Capabilities == nil {
		t.Errorf("security context of a cron job = %+v", sc)
	}

	var isolation networkingv1.NetworkPolicy
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "tight-production", Name: "environment-isolation"}, &isolation); err != nil {
		t.Fatal(err)
	}
	dnsRules := 0
	for _, rule := range isolation.Spec.Egress {
		for _, port := range rule.Ports {
			if port.Port == nil || port.Port.IntValue() != 53 {
				continue
			}
			dnsRules++
			// The cluster's DNS pods, and the cache a cluster may run on
			// each node (as Google's does).
			var apps []string
			for _, peer := range rule.To {
				if peer.NamespaceSelector == nil || peer.PodSelector == nil || peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != "kube-system" {
					t.Fatalf("port 53 is open to %+v", peer)
				}
				apps = append(apps, peer.PodSelector.MatchLabels["k8s-app"])
			}
			if !slices.Equal(apps, []string{"kube-dns", "node-local-dns"}) {
				t.Errorf("port 53 is open to the pods %v, want the cluster's DNS pods and the node cache only", apps)
			}
		}
	}
	if dnsRules == 0 {
		t.Error("no DNS rule at all")
	}
}

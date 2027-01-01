package controller_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/controller"
	"github.com/farther-shore/kubernetes-environments/phase/example"
	"github.com/farther-shore/kubernetes-environments/test/fakegit"
)

// The whole life of a repository: production from the newest release, a
// preview per pull request built from that branch's own stack file, reports
// on the pull request, and what closing, merging and releasing do.
func TestEnvironmentsFollowTheRepository(t *testing.T) {
	p := newProject(t, operatorNamespace, "shop", stackYAML(web("web"), worker("mailer")), nil)
	mainSHA := p.state().Branches["main"]
	pr1 := p.pr(1, stackYAML(web("web"), worker("mailer"), web("cache"))) // adds a service
	pr2 := p.pr(2, stackYAML(web("web", "    env:\n      MODE: fast\n"), worker("mailer")))
	p.sync()

	production := waitForEnvironment(t, "shop-production", atCommit(mainSHA))
	if production.Spec.Kind != v1alpha1.KindProduction || production.Spec.Branch != "main" || len(production.Spec.Stack.Services) != 2 {
		t.Errorf("production spec = %+v", production.Spec)
	}
	preview1 := waitForEnvironment(t, "shop-pr-1", atCommit(pr1))
	if preview1.Spec.Kind != v1alpha1.KindPreview || preview1.Spec.PullRequest != 1 || len(preview1.Spec.Stack.Services) != 3 {
		t.Errorf("preview 1 spec = %+v", preview1.Spec)
	}
	waitForEnvironment(t, "shop-pr-2", atCommit(pr2))

	// Each environment has its own namespace holding its own stack.
	waitForDeployments(t, "shop-production", "web", "mailer")
	got := waitForDeployments(t, "shop-pr-1", "web", "mailer", "cache")
	if image := got["web"].Spec.Template.Spec.Containers[0].Image; image != "registry.example.com/web:"+pr1[:7] {
		t.Errorf("preview image = %q, want the pull request's commit", image)
	}
	if strategy := got["web"].Spec.Strategy.RollingUpdate; strategy == nil || strategy.MaxUnavailable.IntValue() != 0 {
		t.Errorf("rollout strategy = %+v, want maxUnavailable 0", got["web"].Spec.Strategy)
	}
	// A web pod keeps serving for a moment after it is told to stop: the
	// cluster stops sending it requests at the same time, not before, and a
	// request sent in between would fail (seen on GKE, 2026-12-29: one
	// request in 45 failed during a rollout).
	if hook := got["web"].Spec.Template.Spec.Containers[0].Lifecycle; hook == nil || hook.PreStop == nil || hook.PreStop.Sleep == nil || hook.PreStop.Sleep.Seconds != 5 {
		t.Errorf("web container lifecycle = %+v, want a 5 second sleep before stopping", hook)
	}
	if hook := got["mailer"].Spec.Template.Spec.Containers[0].Lifecycle; hook != nil {
		t.Errorf("a worker takes no requests and needs no wait before stopping: %+v", hook)
	}
	if token := got["web"].Spec.Template.Spec.AutomountServiceAccountToken; token == nil || *token {
		t.Error("environment pods must not get an API token")
	}
	if env := waitForDeployments(t, "shop-pr-2", "web", "mailer")["web"].Spec.Template.Spec.Containers[0].Env; len(env) != 1 || env[0].Name != "MODE" || env[0].Value != "fast" {
		t.Errorf("preview 2 env = %+v", env)
	}

	var ns corev1.Namespace
	if err := k8s.Get(ctx, client.ObjectKey{Name: "shop-pr-1"}, &ns); err != nil {
		t.Fatal(err)
	}
	for label, want := range map[string]string{
		v1alpha1.LabelProject: "shop", v1alpha1.LabelEnvironment: "shop-pr-1", v1alpha1.LabelKind: "Preview",
		"pod-security.kubernetes.io/enforce": "baseline",
	} {
		if ns.Labels[label] != want {
			t.Errorf("namespace label %s = %q, want %q", label, ns.Labels[label], want)
		}
	}
	var policy networkingv1.NetworkPolicy
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "shop-pr-1", Name: "environment-isolation"}, &policy); err != nil {
		t.Fatal(err)
	}
	if len(policy.Spec.Ingress) != 1 || policy.Spec.Ingress[0].From[0].PodSelector == nil || policy.Spec.Ingress[0].From[0].NamespaceSelector != nil {
		t.Errorf("ingress must allow the environment's own namespace only: %+v", policy.Spec.Ingress)
	}
	var service corev1.Service
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "shop-pr-1", Name: "cache"}, &service); err != nil {
		t.Errorf("web service has no Service: %v", err)
	}
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "shop-pr-1", Name: "mailer"}, &service); !apierrors.IsNotFound(err) {
		t.Errorf("worker has a Service (%v)", err)
	}

	// Reports: pending while deploying, then success with a promotion preview.
	p.waitForStatus(pr1, controller.StatusDeploy, "pending", "")
	waitUntilReady(t, "shop-production")
	ready := waitUntilReady(t, "shop-pr-1")
	if len(ready.Status.Services) != 3 || !ready.Status.Services[0].Ready || ready.Status.Services[0].URL != "http://web.shop-pr-1.svc:8080" {
		t.Errorf("services status = %+v", ready.Status.Services)
	}
	p.waitForStatus(pr1, controller.StatusDeploy, "success", "all 3 services")
	p.waitForStatus(pr1, controller.StatusPromotion, "success", "adds 1, changes 0 and removes 0")
	p.waitForStatus(mainSHA, controller.StatusDeploy, "success", "")
	p.waitForComment(1, "Preview environment `shop-pr-1`", "**Ready** at commit `"+pr1[:7]+"`", "| `cache` | ✅ |",
		"What this pull request will change in production", "Merging does not change production: this goes out with the next release", "`cache` is added")
	waitUntilReady(t, "shop-pr-2")
	p.waitForComment(2, "`web` changes", "`env.MODE`: _unset_ → `fast`")

	var status v1alpha1.Project
	eventually(t, "project status", func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(p.obj), &status); err != nil {
			return err
		}
		synced := meta.FindStatusCondition(status.Status.Conditions, v1alpha1.ProjectSynced)
		if synced == nil || synced.Status != metav1.ConditionTrue || len(status.Status.Environments) != 3 ||
			status.Status.ObservedProductionSHA != mainSHA || status.Status.LastPollTime == nil {
			return fmt.Errorf("status = %+v", status.Status)
		}
		return nil
	})

	// A new commit on the pull request moves its environment.
	pr2b := p.pr(2, stackYAML(web("web", "    env:\n      MODE: slow\n"), worker("mailer")))
	p.sync()
	waitForEnvironment(t, "shop-pr-2", atCommit(pr2b))
	p.waitForStatus(pr2b, controller.StatusDeploy, "pending", "")

	// Closing a pull request deletes its environment and namespace.
	git.Close(owner, p.repo, 2)
	p.sync()
	waitForNoEnvironment(t, "shop-pr-2")

	// Merging retires the preview and leaves production alone. The release
	// after it is what brings the branch's stack to production.
	merged, err := git.Merge(owner, p.repo, 1)
	if err != nil {
		t.Fatal(err)
	}
	p.sync()
	waitForNoEnvironment(t, "shop-pr-1")
	if production, err := getEnvironment("shop-production"); err != nil || production.Spec.Commit != mainSHA {
		t.Errorf("after the merge production = %+v, %v; want it to stay at commit %.7s", production, err, mainSHA)
	}
	p.release()
	p.sync()
	waitForEnvironment(t, "shop-production", atCommit(merged))
	waitForDeployments(t, "shop-production", "web", "mailer", "cache")
	if comments := p.state().Comments[1]; len(comments) != 1 {
		t.Errorf("pull request 1 has %d comments, want exactly one that was updated in place", len(comments))
	}
}

func TestPauseLabelHoldsTheEnvironmentOnItsCommit(t *testing.T) {
	p := newProject(t, operatorNamespace, "pause", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		spec.Previews.PauseLabel = "hold"
	})
	first := p.pr(1, stackYAML(web("web")))
	p.sync()
	waitForEnvironment(t, "pause-pr-1", atCommit(first))

	second := p.pr(1, stackYAML(web("web"), web("extra")), "hold")
	p.sync()
	p.waitForComment(1, "Paused by label", first[:7], second[:7])
	consistently(t, "paused environment", func() error {
		env, err := getEnvironment("pause-pr-1")
		if err != nil {
			return err
		}
		return atCommit(first)(env)
	})

	git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 1}) // label removed, same commit
	p.sync()
	waitForEnvironment(t, "pause-pr-1", atCommit(second))
}

func TestRequireLabelAndForks(t *testing.T) {
	p := newProject(t, operatorNamespace, "gated", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		spec.Previews.RequireLabel = "preview"
	})
	p.pr(1, stackYAML(web("web")))
	labelled := p.pr(2, stackYAML(web("web")), "preview")
	git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 3, Files: stackYAML(web("web")), Labels: []string{"preview"}, Fork: true})
	p.sync()

	waitForEnvironment(t, "gated-pr-2", atCommit(labelled))
	consistently(t, "pull requests without the label or from forks", func() error {
		for _, name := range []string{"gated-pr-1", "gated-pr-3"} {
			if _, err := getEnvironment(name); !apierrors.IsNotFound(err) {
				return fmt.Errorf("%s exists (%v)", name, err)
			}
		}
		return nil
	})
	if p.comment(1) != "" || p.comment(3) != "" {
		t.Error("pull requests that never had an environment must not be commented on")
	}

	// Adding the label creates the environment; removing it deletes it and says why.
	git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 1, Labels: []string{"preview"}})
	p.sync()
	waitForEnvironment(t, "gated-pr-1", nil)
	git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 1})
	p.sync()
	waitForNoEnvironment(t, "gated-pr-1")
	p.waitForComment(1, "has no preview environment", "does not have the `preview` label")

	// Forks get environments once the project allows them, and then only
	// after a maintainer approved the commit: the label that was there all
	// along does not count.
	git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 3, Labels: []string{"preview"}, Fork: true})
	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Previews.AllowForks = true })
	p.sync()
	p.waitForComment(3, "has no preview environment", "was already there when commit", "remove the label")
	if _, err := getEnvironment("gated-pr-3"); !apierrors.IsNotFound(err) {
		t.Fatalf("a fork got an environment without an approval (%v)", err)
	}
	git.SetLabels(owner, p.repo, 3)
	p.sync()
	p.waitForComment(3, "add the label `preview` to approve commit")
	git.SetLabels(owner, p.repo, 3, "preview")
	p.sync()
	fork := waitForEnvironment(t, "gated-pr-3", nil)
	if !fork.Spec.Fork {
		t.Error("the environment of a fork's pull request must say that it is one")
	}

	// Turning previews off removes them all; production stays.
	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Previews.Enabled = ptr.To(false) })
	p.sync()
	waitForNoEnvironment(t, "gated-pr-2")
	waitForNoEnvironment(t, "gated-pr-3")
	if _, err := getEnvironment("gated-production"); err != nil {
		t.Errorf("production: %v", err)
	}
}

func TestPreviewExpiresAfterTTL(t *testing.T) {
	p := newProject(t, operatorNamespace, "ttl", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		spec.Previews.TTLAfterLastCommit = &metav1.Duration{Duration: time.Hour}
	})
	fresh := p.pr(1, stackYAML(web("web")))
	git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 2, Files: stackYAML(web("web")), CommittedAt: time.Now().Add(-30 * time.Minute)})
	p.sync()
	waitForEnvironment(t, "ttl-pr-1", atCommit(fresh))
	waitForEnvironment(t, "ttl-pr-2", nil)

	// The same pull request, now with a newest commit older than the TTL.
	git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 2, Files: stackYAML(web("web")), CommittedAt: time.Now().Add(-2 * time.Hour)})
	p.sync()
	waitForNoEnvironment(t, "ttl-pr-2")
	p.waitForComment(2, "has no preview environment", "older than 1h0m0s", "Push a new commit")
	if _, err := getEnvironment("ttl-pr-1"); err != nil {
		t.Errorf("the fresh preview must stay: %v", err)
	}

	// A new commit brings it back.
	revived := p.pr(2, stackYAML(web("web")))
	p.sync()
	waitForEnvironment(t, "ttl-pr-2", atCommit(revived))
	p.waitForComment(2, "Preview environment `ttl-pr-2`", revived[:7])
}

func TestProductionRetainKeepsRemovedServicesAndDeleteRemovesThem(t *testing.T) {
	full := stackYAML(web("web"), worker("mailer"))
	trimmed := stackYAML(web("web"))
	retain := newProject(t, operatorNamespace, "keeper", full, nil) // Retain is the default
	remove := newProject(t, operatorNamespace, "sweeper", full, func(spec *v1alpha1.ProjectSpec) {
		spec.Production.RemovalPolicy = v1alpha1.RemovalDelete
	})
	retain.sync()
	remove.sync()
	waitForDeployments(t, "keeper-production", "web", "mailer")
	waitForDeployments(t, "sweeper-production", "web", "mailer")

	// A pull request that removes the service says what that will do.
	retain.pr(1, trimmed)
	remove.pr(1, trimmed)
	retain.sync()
	remove.sync()
	retain.waitForComment(1, "`mailer` is removed from the stack. It keeps running in production, labelled orphaned")
	remove.waitForComment(1, "`mailer` is removed and deleted from production")

	for _, p := range []*project{retain, remove} {
		if _, err := git.Merge(owner, p.repo, 1); err != nil {
			t.Fatal(err)
		}
		p.release()
		p.sync()
	}

	waitForDeployments(t, "sweeper-production", "web")
	env := waitForEnvironment(t, "keeper-production", func(env *v1alpha1.Environment) error {
		if len(env.Status.OrphanedServices) != 1 || env.Status.OrphanedServices[0] != "mailer" {
			return fmt.Errorf("orphanedServices = %v", env.Status.OrphanedServices)
		}
		return nil
	})
	if len(env.Status.Services) != 1 {
		t.Errorf("an orphan is no longer one of the environment's services: %+v", env.Status.Services)
	}
	kept := waitForDeployments(t, "keeper-production", "web", "mailer")
	if kept["mailer"].Labels[v1alpha1.LabelOrphaned] != "true" || kept["web"].Labels[v1alpha1.LabelOrphaned] != "" {
		t.Errorf("orphan labels: mailer=%q web=%q", kept["mailer"].Labels[v1alpha1.LabelOrphaned], kept["web"].Labels[v1alpha1.LabelOrphaned])
	}

	// Bringing the service back adopts the orphan again.
	git.Commit(owner, retain.repo, "main", full)
	retain.release()
	retain.sync()
	eventually(t, "orphan to be adopted again", func() error {
		if label, has := deployments(t, "keeper-production")["mailer"].Labels[v1alpha1.LabelOrphaned]; has {
			return fmt.Errorf("still labelled orphaned=%s", label)
		}
		return nil
	})
	waitForEnvironment(t, "keeper-production", func(env *v1alpha1.Environment) error {
		if len(env.Status.OrphanedServices) != 0 {
			return fmt.Errorf("orphanedServices = %v", env.Status.OrphanedServices)
		}
		return nil
	})
}

func TestPhasesGateWorkloadsAndFinalizeInReverseOrder(t *testing.T) {
	p := newProject(t, operatorNamespace, "phased", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		spec.Phases = map[string]runtime.RawExtension{
			"first":      raw(t, map[string]bool{"on": true}),
			example.Name: raw(t, example.Config{Name: "release-notes"}),
			"last":       raw(t, map[string]bool{"on": true}),
		}
	})
	p.pr(1, stackYAML(web("web")))
	p.sync()

	// The example phase waits for a ConfigMap: nothing is deployed, and the
	// phase after it has not run.
	waitForEnvironment(t, "phased-pr-1", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse,
		`phase "wait-for-configmap": waiting for ConfigMap "release-notes" in namespace "phased-pr-1"`))
	consistently(t, "gated workloads", func() error {
		if n := len(deployments(t, "phased-pr-1")); n != 0 {
			return fmt.Errorf("%d deployments exist before the phases are ready", n)
		}
		return nil
	})
	if got := strings.Join(recorded.of("phased-pr-1"), ","); got != "reconcile:first" {
		t.Errorf("phases run so far = %q, want only the one before the gate", got)
	}
	p.waitForStatus(p.state().OpenPulls[1], controller.StatusDeploy, "pending", "waiting for ConfigMap")

	// Satisfying the phase lets the rest run, and what phases return reaches the services.
	notes := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "phased-pr-1", Name: "release-notes"}, Data: map[string]string{"RELEASE_NAME": "aurora"}}
	if err := k8s.Create(ctx, notes); err != nil {
		t.Fatal(err)
	}
	resync(t, "phased-pr-1") // the phase also asked to be retried; this just makes the test quick
	env := waitForDeployments(t, "phased-pr-1", "web")["web"].Spec.Template.Spec.Containers[0].Env
	values := map[string]string{}
	for _, e := range env {
		values[e.Name] = e.Value
	}
	if values["RELEASE_NAME"] != "aurora" || values["FROM_FIRST"] != "yes" || values["FROM_LAST"] != "yes" {
		t.Errorf("phase env did not reach the service: %v", values)
	}
	waitForEnvironment(t, "phased-pr-1", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionTrue, "ready: first, wait-for-configmap, last"))

	// Deletion finalizes phases last-to-first while the namespace still exists.
	git.Close(owner, p.repo, 1)
	p.sync()
	waitForNoEnvironment(t, "phased-pr-1")
	want := "reconcile:first,reconcile:last,finalize:last:namespace-present,finalize:first:namespace-present"
	if got := strings.Join(recorded.of("phased-pr-1"), ","); got != want {
		t.Errorf("phase calls = %q\nwant         %q", got, want)
	}
}

func TestTwoProjectsWithTheSameNameAreIsolated(t *testing.T) {
	configure := func(spec *v1alpha1.ProjectSpec) {
		spec.Secrets = []v1alpha1.ProjectSecret{{Name: "shared", SecretRef: corev1.LocalObjectReference{Name: "api-keys"}}}
	}
	for ns, value := range map[string]string{"team-a": "alpha", "team-b": "beta"} {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "api-keys"}, StringData: map[string]string{"API_KEY": value}}
		if err := k8s.Create(ctx, secret); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = k8s.Delete(ctx, secret) })
	}
	a := newProject(t, "team-a", "site", stackYAML(web("web", "    secretEnv: [API_KEY]\n")), configure)
	b := newProject(t, "team-b", "site", stackYAML(web("web", "    secretEnv: [API_KEY]\n"), worker("jobs")), configure)
	a.pr(1, stackYAML(web("web")))
	b.pr(1, stackYAML(web("web")))
	a.sync()
	b.sync()

	names := map[*project][]string{}
	eventually(t, "four environments", func() error {
		names = map[*project][]string{}
		var all v1alpha1.EnvironmentList
		if err := k8s.List(ctx, &all); err != nil {
			return err
		}
		for _, env := range all.Items {
			for _, p := range []*project{a, b} {
				if env.Spec.ProjectRef.Namespace == p.obj.Namespace && env.Spec.ProjectRef.Name == "site" {
					names[p] = append(names[p], env.Name)
				}
			}
		}
		if len(names[a]) != 2 || len(names[b]) != 2 {
			return fmt.Errorf("environments: a=%v b=%v", names[a], names[b])
		}
		return nil
	})
	seen := map[string]bool{}
	for _, list := range names {
		for _, name := range list {
			if seen[name] {
				t.Fatalf("two projects share the environment name %q", name)
			}
			seen[name] = true
			if !strings.HasPrefix(name, "site-") || name == "site-production" || name == "site-pr-1" {
				t.Errorf("a project outside the operator's namespace got the name %q; it must carry its namespace's hash", name)
			}
		}
	}

	// Each project's environments hold that project's stack and secret, not the other's.
	for p, want := range map[*project]struct {
		deployments []string
		key         string
	}{a: {[]string{"web"}, "alpha"}, b: {[]string{"web", "jobs"}, "beta"}} {
		var production string
		for _, name := range names[p] {
			if strings.HasSuffix(name, "-production") {
				production = name
			}
		}
		got := waitForDeployments(t, production, want.deployments...)
		var copied corev1.Secret
		eventually(t, "copied secret", func() error {
			return k8s.Get(ctx, client.ObjectKey{Namespace: production, Name: "shared"}, &copied)
		})
		if string(copied.Data["API_KEY"]) != want.key {
			t.Errorf("%s got the secret value %q, want %q", production, copied.Data["API_KEY"], want.key)
		}
		env := got["web"].Spec.Template.Spec.Containers[0].Env
		if len(env) != 1 || env[0].ValueFrom == nil || env[0].ValueFrom.SecretKeyRef.Name != "shared" || env[0].ValueFrom.SecretKeyRef.Key != "API_KEY" {
			t.Errorf("secretEnv is not wired to the copied secret: %+v", env)
		}
		var ns corev1.Namespace
		if err := k8s.Get(ctx, client.ObjectKey{Name: production}, &ns); err != nil {
			t.Fatal(err)
		}
		if ns.Labels[v1alpha1.LabelProjectNamespace] != p.obj.Namespace {
			t.Errorf("namespace %s is labelled for project namespace %q", production, ns.Labels[v1alpha1.LabelProjectNamespace])
		}
	}

	// Deleting one project removes its previews and leaves the other project alone.
	if err := k8s.Delete(ctx, a.obj); err != nil {
		t.Fatal(err)
	}
	for _, name := range names[a] {
		if strings.Contains(name, "-pr-") {
			waitForNoEnvironment(t, name)
		} else if _, err := getEnvironment(name); err != nil {
			t.Errorf("production with the Retain policy must outlive its project: %v", err)
		}
	}
	for _, name := range names[b] {
		if env, err := getEnvironment(name); err != nil || !env.DeletionTimestamp.IsZero() {
			t.Errorf("environment %s of the other project was touched (%v)", name, err)
		}
	}
}

func TestInvalidStackIsReportedAndTheLastGoodCommitKeepsRunning(t *testing.T) {
	p := newProject(t, operatorNamespace, "strict", stackYAML(web("web")), nil)
	broken := map[string]string{stackFile: "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: web\n    imge: nope\n    image: x:1\n    port: 80\n"}

	// A pull request that starts out broken, and one that breaks after a good commit.
	bad := p.pr(1, broken)
	good := p.pr(2, stackYAML(web("web")))
	p.sync()
	waitForEnvironment(t, "strict-pr-1", hasCondition(v1alpha1.ConditionSourceResolved, metav1.ConditionFalse,
		"deploy/stack.yaml at commit "+bad[:7]+" is not valid: line 5: services[0].imge: unknown field"))
	p.waitForStatus(bad, controller.StatusDeploy, "failure", "line 5: services[0].imge: unknown field")
	p.waitForComment(1, "The newest commit cannot be deployed", "line 5")
	if n := len(deployments(t, "strict-pr-1")); n != 0 {
		t.Errorf("%d deployments for an invalid stack", n)
	}
	waitUntilReady(t, "strict-pr-2")

	worse := p.pr(2, broken)
	p.sync()
	env := waitForEnvironment(t, "strict-pr-2", hasCondition(v1alpha1.ConditionSourceResolved, metav1.ConditionFalse, "Still running commit "+good[:7]))
	if env.Spec.Commit != good || len(env.Spec.Stack.Services) != 1 {
		t.Errorf("the environment left its last good commit: %+v", env.Spec)
	}
	waitForEnvironment(t, "strict-pr-2", inPhase(v1alpha1.PhaseDegraded))
	p.waitForStatus(worse, controller.StatusDeploy, "failure", "unknown field")
	waitForDeployments(t, "strict-pr-2", "web")

	// Fixing the file clears the error.
	fixed := p.pr(2, stackYAML(web("web"), worker("mailer")))
	p.sync()
	waitForEnvironment(t, "strict-pr-2", atCommit(fixed))
	waitForEnvironment(t, "strict-pr-2", hasCondition(v1alpha1.ConditionSourceResolved, metav1.ConditionTrue, ""))

	// A commit without the file at all.
	missing := p.pr(3, map[string]string{"README.md": "hello"})
	p.sync()
	p.waitForStatus(missing, controller.StatusDeploy, "failure", "has no stack file at deploy/stack.yaml")
}

func TestMissingSecretsBlockTheServiceAndThePromotion(t *testing.T) {
	needsKeys := web("api", "    secretEnv: [PAYMENTS_KEY, SIGNING_KEY]\n")
	p := newProject(t, operatorNamespace, "vault", stackYAML(web("web")), nil)
	head := p.pr(1, stackYAML(web("web"), needsKeys))
	p.sync()

	// In the preview: the service that lacks its secrets is not deployed; the rest is.
	waitForEnvironment(t, "vault-pr-1", hasCondition(v1alpha1.ConditionSecretsMissing, metav1.ConditionTrue,
		`service "api" needs PAYMENTS_KEY, SIGNING_KEY: add them to a Secret named "api" in namespace "vault-pr-1"`))
	waitForDeployments(t, "vault-pr-1", "web")
	waitForEnvironment(t, "vault-pr-1", inPhase(v1alpha1.PhaseDegraded))
	p.waitForStatus(head, controller.StatusDeploy, "failure", "PAYMENTS_KEY")

	// A Secret named after the service satisfies part, a project secret the rest.
	own := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "vault-pr-1", Name: "api"}, StringData: map[string]string{"SIGNING_KEY": "s"}}
	if err := k8s.Create(ctx, own); err != nil {
		t.Fatal(err)
	}
	shared := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: "vault-keys"}, StringData: map[string]string{"PAYMENTS_KEY": "p"}}
	if err := k8s.Create(ctx, shared); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, shared) })
	p.update(func(spec *v1alpha1.ProjectSpec) {
		spec.Secrets = []v1alpha1.ProjectSecret{{Name: "project-keys", SecretRef: corev1.LocalObjectReference{Name: "vault-keys"},
			Environments: []v1alpha1.SecretAudience{v1alpha1.AudienceProduction, v1alpha1.AudiencePreview}}}
	})
	api := waitForDeployments(t, "vault-pr-1", "web", "api")["api"]
	sources := map[string]string{}
	for _, e := range api.Spec.Template.Spec.Containers[0].Env {
		sources[e.Name] = e.ValueFrom.SecretKeyRef.Name
	}
	if sources["SIGNING_KEY"] != "api" || sources["PAYMENTS_KEY"] != "project-keys" {
		t.Errorf("secret sources = %v", sources)
	}
	waitForEnvironment(t, "vault-pr-1", hasCondition(v1alpha1.ConditionSecretsMissing, metav1.ConditionFalse, ""))
	const hashAnnotation = "environments.farthershore.com/secrets-hash"
	hash := api.Spec.Template.Annotations[hashAnnotation]

	// The preview is fine now, but production has no SIGNING_KEY for the new
	// service: merging would break it, and the pull request says so.
	waitUntilReady(t, "vault-production")
	waitUntilReady(t, "vault-pr-1")
	p.waitForStatus(head, controller.StatusDeploy, "success", "")
	p.waitForStatus(head, controller.StatusPromotion, "failure", "api needs SIGNING_KEY")
	p.waitForComment(1, "Production is missing secret values this change needs:** `api` needs `SIGNING_KEY`")

	// Supplying it in production turns the check green.
	prodOwn := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "vault-production", Name: "api"}, StringData: map[string]string{"SIGNING_KEY": "s"}}
	if err := k8s.Create(ctx, prodOwn); err != nil {
		t.Fatal(err)
	}
	p.sync()
	p.waitForStatus(head, controller.StatusPromotion, "success", "adds 1")

	// Changing a secret value restarts the pods that use it.
	shared.StringData = map[string]string{"PAYMENTS_KEY": "rotated"}
	if err := k8s.Update(ctx, shared); err != nil {
		t.Fatal(err)
	}
	resync(t, "vault-pr-1")
	eventually(t, "pods to be restarted for the rotated secret", func() error {
		if now := deployments(t, "vault-pr-1")["api"].Spec.Template.Annotations[hashAnnotation]; now == hash {
			return fmt.Errorf("secrets hash is unchanged")
		}
		return nil
	})
}

// resync nudges an Environment the way its periodic resync would.
func resync(t *testing.T, name string) {
	t.Helper()
	eventually(t, "resync of "+name, func() error {
		env, err := getEnvironment(name)
		if err != nil {
			return err
		}
		before := env.DeepCopy()
		if env.Annotations == nil {
			env.Annotations = map[string]string{}
		}
		env.Annotations["test/resync"] = fmt.Sprint(time.Now().UnixNano())
		return k8s.Patch(ctx, env, client.MergeFrom(before))
	})
}

func TestGatewayExposureCreatesRoutes(t *testing.T) {
	public := web("web", "    public: true\n")
	p := newProject(t, operatorNamespace, "edge", stackYAML(public, web("internal")), func(spec *v1alpha1.ProjectSpec) {
		spec.Exposure = v1alpha1.ExposureSpec{Mode: v1alpha1.ExposureGateway, Gateway: &v1alpha1.GatewayExposure{
			ParentRef:                  v1alpha1.GatewayParentRef{Name: "public", Namespace: "gateways"},
			HostnameTemplate:           "{{.Service}}-{{.Environment}}.preview.example.com",
			ProductionHostnameTemplate: "{{.Service}}.example.com",
		}}
	})
	p.pr(4, stackYAML(public, web("internal")))
	p.sync()

	route := func(namespace, name string) (*unstructured.Unstructured, error) {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("gateway.networking.k8s.io/v1")
		u.SetKind("HTTPRoute")
		return u, k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, u)
	}
	for namespace, host := range map[string]string{"edge-pr-4": "web-edge-pr-4.preview.example.com", "edge-production": "web.example.com"} {
		var got *unstructured.Unstructured
		eventually(t, "route in "+namespace, func() (err error) { got, err = route(namespace, "web"); return })
		hosts, _, _ := unstructured.NestedStringSlice(got.Object, "spec", "hostnames")
		parents, _, _ := unstructured.NestedSlice(got.Object, "spec", "parentRefs")
		if len(hosts) != 1 || hosts[0] != host || len(parents) != 1 || parents[0].(map[string]any)["namespace"] != "gateways" {
			t.Errorf("route in %s: hostnames=%v parentRefs=%v", namespace, hosts, parents)
		}
		if _, err := route(namespace, "internal"); !apierrors.IsNotFound(err) {
			t.Errorf("a service that is not public got a route (%v)", err)
		}
		env := waitUntilReady(t, namespace)
		if env.Status.Services[0].URL != "https://"+host {
			t.Errorf("status URL = %q", env.Status.Services[0].URL)
		}
		if err := hasCondition(v1alpha1.ConditionExposed, metav1.ConditionTrue, "")(env); err != nil {
			t.Error(err)
		}
		var allow networkingv1.NetworkPolicy
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "allow-from-gateway"}, &allow); err != nil {
			t.Errorf("the Gateway's namespace is not let in: %v", err)
		}
	}
	p.waitForComment(4, "https://web-edge-pr-4.preview.example.com", "`http://internal.edge-pr-4.svc:8080` (inside the cluster only)")

	// A service that stops being public loses its route.
	p.pr(4, stackYAML(web("web"), web("internal")))
	p.sync()
	eventually(t, "route to be removed", func() error {
		if _, err := route("edge-pr-4", "web"); !apierrors.IsNotFound(err) {
			return fmt.Errorf("still there (%v)", err)
		}
		return nil
	})
}

func TestPublicServiceWithoutExposureSaysSo(t *testing.T) {
	p := newProject(t, operatorNamespace, "quiet", stackYAML(web("web", "    public: true\n")), nil)
	p.sync()
	waitForEnvironment(t, "quiet-production", hasCondition(v1alpha1.ConditionExposed, metav1.ConditionFalse,
		"public services web have no outside URL: the project's spec.exposure.mode is None"))
}

func TestPreviewOverridesAndProductionScaling(t *testing.T) {
	scaled := "  - name: web\n    image: registry.example.com/web:1\n    port: 8080\n    healthPath: /healthz\n    replicas: 3\n" +
		"    resources: {requests: {cpu: 500m, memory: 256Mi}}\n" +
		"  - name: api\n    image: registry.example.com/api:1\n    port: 9000\n    resources: {requests: {cpu: 250m}}\n    autoscaling: {min: 2, max: 5, targetCPU: 60}\n" +
		"  - name: nightly\n    type: cron\n    image: registry.example.com/jobs:1\n    schedule: \"0 3 * * *\"\n"
	p := newProject(t, operatorNamespace, "scale", stackYAML(scaled), func(spec *v1alpha1.ProjectSpec) {
		spec.Previews.Overrides.Resources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}}
		spec.Previews.Overrides.ResourceQuota = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("10")}
		staging(spec)
	})
	git.Commit(owner, p.repo, "staging", stackYAML(scaled))
	p.pr(1, stackYAML(scaled))
	p.sync()

	production := waitForDeployments(t, "scale-production", "web", "api")
	if got := *production["web"].Spec.Replicas; got != 3 {
		t.Errorf("production web replicas = %d, want 3", got)
	}
	if cpu := production["web"].Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String(); cpu != "500m" {
		t.Errorf("production cpu request = %s", cpu)
	}
	if probe := production["web"].Spec.Template.Spec.Containers[0].ReadinessProbe; probe == nil || probe.HTTPGet == nil || probe.HTTPGet.Path != "/healthz" {
		t.Errorf("readiness probe = %+v", probe)
	}
	exists := func(namespace, name string, obj client.Object) error {
		return k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, obj)
	}
	var hpa autoscalingv2.HorizontalPodAutoscaler
	eventually(t, "production autoscaler, disruption budgets and cron job", func() error {
		for name, obj := range map[string]client.Object{"web": &policyv1.PodDisruptionBudget{}, "api": &policyv1.PodDisruptionBudget{}, "nightly": &batchv1.CronJob{}} {
			if err := exists("scale-production", name, obj); err != nil {
				return err
			}
		}
		return exists("scale-production", "api", &hpa)
	})
	if *hpa.Spec.MinReplicas != 2 || hpa.Spec.MaxReplicas != 5 || *hpa.Spec.Metrics[0].Resource.Target.AverageUtilization != 60 {
		t.Errorf("autoscaler = %+v", hpa.Spec)
	}
	var quota corev1.ResourceQuota
	if err := exists("scale-production", "environment-quota", &quota); !apierrors.IsNotFound(err) {
		t.Errorf("production has a preview quota (%v)", err)
	}
	// An environment the project lists has the size production has.
	if got := *waitForDeployments(t, "scale-staging", "web", "api")["web"].Spec.Replicas; got != 3 {
		t.Errorf("staging web replicas = %d, want 3", got)
	}
	eventually(t, "staging's autoscaler and disruption budget", func() error {
		if err := exists("scale-staging", "web", &policyv1.PodDisruptionBudget{}); err != nil {
			return err
		}
		return exists("scale-staging", "api", &autoscalingv2.HorizontalPodAutoscaler{})
	})
	if err := exists("scale-staging", "environment-quota", &quota); !apierrors.IsNotFound(err) {
		t.Errorf("staging has a preview quota (%v)", err)
	}

	preview := waitForDeployments(t, "scale-pr-1", "web", "api")
	for name, d := range preview {
		if got := *d.Spec.Replicas; got != 1 {
			t.Errorf("preview %s replicas = %d, want the override 1", name, got)
		}
		if cpu := d.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String(); cpu != "50m" {
			t.Errorf("preview %s cpu request = %s, want the override 50m", name, cpu)
		}
	}
	eventually(t, "preview quota", func() error { return exists("scale-pr-1", "environment-quota", &quota) })
	if pods := quota.Spec.Hard[corev1.ResourcePods]; pods.String() != "10" {
		t.Errorf("quota = %v", quota.Spec.Hard)
	}
	if err := exists("scale-pr-1", "api", &autoscalingv2.HorizontalPodAutoscaler{}); !apierrors.IsNotFound(err) {
		t.Errorf("preview has an autoscaler (%v)", err)
	}
	if err := exists("scale-pr-1", "web", &policyv1.PodDisruptionBudget{}); !apierrors.IsNotFound(err) {
		t.Errorf("preview has a disruption budget (%v)", err)
	}
}

func TestExistingNamespaceIsNeverAdopted(t *testing.T) {
	theirs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "taken-production"}}
	if err := k8s.Create(ctx, theirs); err != nil {
		t.Fatal(err)
	}
	p := newProject(t, operatorNamespace, "taken", stackYAML(web("web")), nil)
	p.sync()
	waitForEnvironment(t, "taken-production", hasCondition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionFalse,
		`namespace "taken-production" already exists and is not the one on record for this environment`))
	if n := len(deployments(t, "taken-production")); n != 0 {
		t.Errorf("%d deployments were put into someone else's namespace", n)
	}
	// Deleting the environment must leave the foreign namespace alone.
	env, _ := getEnvironment("taken-production")
	if err := k8s.Delete(ctx, env); err != nil {
		t.Fatal(err)
	}
	eventually(t, "environment to be gone", func() error {
		if _, err := getEnvironment("taken-production"); !apierrors.IsNotFound(err) {
			return fmt.Errorf("still there (%v)", err)
		}
		return nil
	})
	var ns corev1.Namespace
	if err := k8s.Get(ctx, client.ObjectKey{Name: "taken-production"}, &ns); err != nil || !ns.DeletionTimestamp.IsZero() {
		t.Errorf("the foreign namespace was deleted (%v)", err)
	}
}

func TestHandMadeEnvironmentIsReconciledAndLeftAlone(t *testing.T) {
	p := newProject(t, operatorNamespace, "manual", stackYAML(web("web")), nil)
	p.sync()
	waitForEnvironment(t, "manual-production", nil)

	byHand := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "manual-demo"},
		Spec: v1alpha1.EnvironmentSpec{
			ProjectRef: v1alpha1.ProjectReference{Namespace: operatorNamespace, Name: "manual"},
			Kind:       v1alpha1.KindPreview, Commit: "1111111111111111111111111111111111111111",
			Stack: v1alpha1.Stack{Services: []v1alpha1.Service{{Name: "demo", Image: "registry.example.com/demo:{{ .ShortCommit }}", Port: 80}}},
		},
	}
	if err := k8s.Create(ctx, byHand); err != nil {
		t.Fatal(err)
	}
	got := waitForDeployments(t, "manual-demo", "demo")
	if image := got["demo"].Spec.Template.Spec.Containers[0].Image; image != "registry.example.com/demo:1111111" {
		t.Errorf("image = %q", image)
	}
	p.sync()
	consistently(t, "hand-made environment", func() error {
		env, err := getEnvironment("manual-demo")
		if err == nil && !env.DeletionTimestamp.IsZero() {
			err = fmt.Errorf("the project controller deleted an environment it does not manage")
		}
		return err
	})

	// Suspending stops changes.
	eventually(t, "suspend", func() error {
		env, err := getEnvironment("manual-demo")
		if err != nil {
			return err
		}
		env.Annotations = map[string]string{v1alpha1.AnnotationSuspend: "true"}
		env.Spec.Stack.Services[0].Image = "registry.example.com/demo:other"
		return k8s.Update(ctx, env)
	})
	waitForEnvironment(t, "manual-demo", hasCondition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionUnknown, v1alpha1.AnnotationSuspend+" is set"))
	if image := deployments(t, "manual-demo")["demo"].Spec.Template.Spec.Containers[0].Image; image != "registry.example.com/demo:1111111" {
		t.Errorf("a suspended environment was changed: image = %q", image)
	}

	// Deleting one that nothing else would look at again still removes it.
	if err := k8s.Delete(ctx, byHand); err != nil {
		t.Fatal(err)
	}
	waitForNoEnvironment(t, "manual-demo")
}

func TestProblemsReachingTheGitHostAreExplained(t *testing.T) {
	synced := func(t *testing.T, p *project, reason, fragment string) {
		t.Helper()
		eventually(t, "Synced condition "+reason, func() error {
			var current v1alpha1.Project
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(p.obj), &current); err != nil {
				return err
			}
			c := meta.FindStatusCondition(current.Status.Conditions, v1alpha1.ProjectSynced)
			if c == nil || c.Reason != reason || !strings.Contains(c.Message, fragment) {
				return fmt.Errorf("condition = %+v", c)
			}
			return nil
		})
	}

	t.Run("rate limit", func(t *testing.T) {
		p := newProject(t, operatorNamespace, "limited", stackYAML(web("web")), nil)
		waitUntilReady(t, "limited-production")
		p.waitForStatus(p.state().Branches["main"], controller.StatusDeploy, "success", "") // nothing left to report
		head := git.Commit(owner, p.repo, "main", stackYAML(web("web"), worker("mailer")))
		p.release()
		git.RateLimit(1, 2)
		p.sync()
		synced(t, p, "RateLimited", "rate limiting")
		// It recovers by itself once the wait is over.
		waitForEnvironment(t, "limited-production", atCommit(head))
		synced(t, p, "Polled", "")
	})
	t.Run("missing branch", func(t *testing.T) {
		p := newProject(t, operatorNamespace, "branchless", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
			spec.Production.Branch = "release"
		})
		synced(t, p, "PollFailed", `branch "release" was not found`)
	})
	t.Run("missing token", func(t *testing.T) {
		p := newProject(t, operatorNamespace, "tokenless", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
			spec.Repository.CredentialsSecretRef.Key = "other"
		})
		synced(t, p, "CredentialsUnavailable", `must hold the repository token under the key "other"`)
	})
	t.Run("poll interval below the minimum is refused", func(t *testing.T) {
		tooFast := &v1alpha1.Project{
			ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: "hasty"},
			Spec: v1alpha1.ProjectSpec{
				Repository:   v1alpha1.Repository{Owner: owner, Name: "x", CredentialsSecretRef: v1alpha1.SecretKeyRef{Name: "x"}},
				PollInterval: &metav1.Duration{Duration: 500 * time.Millisecond},
			},
		}
		if err := k8s.Create(ctx, tooFast); err == nil || !strings.Contains(err.Error(), "at least 1s") {
			t.Errorf("err = %v, want the poll interval to be refused", err)
		}
		fastest := tooFast.DeepCopy()
		fastest.Name, fastest.Spec.PollInterval = "brisk", &metav1.Duration{Duration: time.Second}
		if err := k8s.Create(ctx, fastest); err != nil {
			t.Errorf("a poll interval of one second was refused: %v", err)
		} else if err := k8s.Delete(ctx, fastest); err != nil {
			t.Error(err)
		}
	})
}

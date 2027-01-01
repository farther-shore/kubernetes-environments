package controller_test

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/controller"
	"github.com/farther-shore/kubernetes-environments/test/fakegit"
)

func staging(spec *v1alpha1.ProjectSpec) {
	spec.Environments = []v1alpha1.PersistentEnvironment{{Name: "staging", Branch: "staging"}}
}

// envOf is what the first container of a service sees in its environment.
func envOf(t *testing.T, namespace, service string) map[string]string {
	t.Helper()
	d := deployments(t, namespace)[service]
	if d == nil {
		return nil
	}
	return containerEnv(ctx, namespace, d.Spec.Template.Spec.Containers[0])
}

func waitForValues(t *testing.T, namespace, service string, want map[string]string) {
	t.Helper()
	eventually(t, "values of "+service+" in "+namespace, func() error {
		got := envOf(t, namespace, service)
		for key, value := range want {
			if got == nil || got[key] != value {
				return fmt.Errorf("%s = %q, want %q", key, got[key], value)
			}
		}
		return nil
	})
}

// An environment the Project lists follows its own branch, runs services as
// production does, and goes once it is taken off the list.
func TestAListedEnvironmentFollowsItsBranch(t *testing.T) {
	scaled := web("web", "    replicas: 3\n")
	p := newProject(t, operatorNamespace, "long", stackYAML(scaled), staging)
	head := git.Commit(owner, p.repo, "staging", stackYAML(scaled, web("admin")))
	p.sync()

	env := waitForEnvironment(t, "long-staging", atCommit(head))
	if env.Spec.Kind != v1alpha1.KindPersistent || env.Spec.Name != "staging" || env.Spec.Branch != "staging" {
		t.Errorf("spec = %+v", env.Spec)
	}
	waitUntilReady(t, "long-staging")
	if got := waitForDeployments(t, "long-staging", "web", "admin")["web"].Spec.Replicas; got == nil || *got != 3 {
		t.Errorf("web runs %v replicas, want the 3 production has", got)
	}
	waitForDeployments(t, "long-production", "web")
	p.waitForStatus(head, controller.StatusDeploy+"/staging", "success", "")

	// The next commit is followed, and a broken one leaves the last good running.
	next := git.Commit(owner, p.repo, "staging", stackYAML(web("web")))
	p.sync()
	waitForEnvironment(t, "long-staging", atCommit(next))
	waitForDeployments(t, "long-staging", "web")
	broken := git.Commit(owner, p.repo, "staging", map[string]string{stackFile: "kind: Nope\n"})
	p.sync()
	p.waitForStatus(broken, controller.StatusDeploy+"/staging", "failure", "")
	waitForEnvironment(t, "long-staging", atCommit(next))
	eventually(t, "the project to name the environment", func() error {
		c := projectCondition(p, v1alpha1.ProjectSynced)
		if c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, `environment "staging": `) {
			return fmt.Errorf("Synced = %+v", c)
		}
		return nil
	})

	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Environments = nil })
	p.sync()
	waitForNoEnvironment(t, "long-staging")
	if _, err := getEnvironment("long-production"); err != nil {
		t.Errorf("production went with it: %v", err)
	}
}

// Production and a listed environment on one commit each have a status of
// their own there.
func TestEnvironmentsOnOneCommitReportSeparately(t *testing.T) {
	p := newProject(t, operatorNamespace, "twins", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		spec.Environments = []v1alpha1.PersistentEnvironment{{Name: "staging", Branch: "main"}}
	})
	p.sync()
	waitUntilReady(t, "twins-production")
	waitUntilReady(t, "twins-staging")
	sha := p.state().Branches["main"]
	p.waitForStatus(sha, controller.StatusDeploy, "success", "")
	p.waitForStatus(sha, controller.StatusDeploy+"/staging", "success", "")
}

// A branch that is not there is that environment's problem alone.
func TestAMissingBranchStopsNothingElse(t *testing.T) {
	p := newProject(t, operatorNamespace, "absent", stackYAML(web("web")), staging)
	p.pr(4, stackYAML(web("web")))
	p.sync()
	waitForDeployments(t, "absent-production", "web")
	waitForDeployments(t, "absent-pr-4", "web")
	eventually(t, "the missing branch to be reported", func() error {
		c := projectCondition(p, v1alpha1.ProjectSynced)
		if c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, `environment "staging": branch "staging" was not found`) {
			return fmt.Errorf("Synced = %+v", c)
		}
		return nil
	})
	if _, err := getEnvironment("absent-staging"); !apierrors.IsNotFound(err) {
		t.Errorf("there is an environment for a branch that does not exist (%v)", err)
	}
}

// A pull request from staging to production needs no second copy of
// staging, and still says what it changes in production. A fork's branch of the same
// name is only a branch.
func TestAPullRequestFromAListedEnvironmentHasNoPreview(t *testing.T) {
	p := newProject(t, operatorNamespace, "promote", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		staging(spec)
		spec.Previews.AllowForks = true
	})
	files := stackYAML(web("web"), web("admin"))
	head := git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 1, Branch: "staging", Files: files})
	git.SetBranch(owner, p.repo, "staging", head)
	git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 2, Branch: "staging", Files: files, Fork: true, Author: "CONTRIBUTOR"})
	p.sync()

	waitUntilReady(t, "promote-staging")
	p.waitForComment(1, "its branch `staging` already runs as `promote-staging`", "What this pull request will change in production", "`admin`")
	eventually(t, "the promotion status", func() error {
		if _, ok := p.state().Latest(head, controller.StatusPromotion); !ok {
			return fmt.Errorf("none on %.7s", head)
		}
		return nil
	})
	if _, err := getEnvironment("promote-pr-1"); !apierrors.IsNotFound(err) {
		t.Errorf("the pull request has a preview as well (%v)", err)
	}
	eventually(t, "the fork to be treated as a fork", func() error {
		if text := p.comment(2); text == "" || strings.Contains(text, "already runs as") {
			return fmt.Errorf("comment: %s", text)
		}
		return nil
	})
}

// Which environments outlive the Project is one setting for all that live on.
func TestDeletingTheProjectKeepsListedEnvironmentsWithProduction(t *testing.T) {
	for name, policy := range map[string]v1alpha1.RemovalPolicy{"stays": v1alpha1.RemovalRetain, "leaves": v1alpha1.RemovalDelete} {
		p := newProject(t, operatorNamespace, name, stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
			staging(spec)
			spec.Production.RemovalPolicy = policy
		})
		git.Commit(owner, p.repo, "staging", stackYAML(web("web")))
		p.pr(1, stackYAML(web("web")))
		p.sync()
		waitForDeployments(t, name+"-staging", "web")
		waitForDeployments(t, name+"-pr-1", "web")
		if err := k8s.Delete(ctx, p.obj); err != nil {
			t.Fatal(err)
		}
		waitForNoEnvironment(t, name+"-pr-1")
		if policy == v1alpha1.RemovalDelete {
			waitForNoEnvironment(t, name+"-staging")
			continue
		}
		consistently(t, "staging to stay", func() error {
			env, err := getEnvironment(name + "-staging")
			if err == nil && !env.DeletionTimestamp.IsZero() {
				err = fmt.Errorf("it is being deleted")
			}
			return err
		})
	}
}

// A listed environment is given what names it, the key that is not
// production's, and never what is production's alone.
func TestAListedEnvironmentNeverGetsProductionSecrets(t *testing.T) {
	makeSecret(t, operatorNamespace, "apart-prod", map[string]string{"PAYMENTS_KEY": "live"})
	makeSecret(t, operatorNamespace, "apart-staging", map[string]string{"PAYMENTS_KEY": "sandbox"})
	makeSecret(t, operatorNamespace, "apart-fs-live", map[string]string{"FS_SECRET_KEY": "fsk_live"})
	makeSecret(t, operatorNamespace, "apart-fs-test", map[string]string{"FS_SECRET_KEY": "fsk_test"})
	services := stackYAML(web("web", "    secretEnv: [PAYMENTS_KEY]\n"))
	p := newProject(t, operatorNamespace, "apart", services, func(spec *v1alpha1.ProjectSpec) {
		staging(spec)
		spec.Secrets = []v1alpha1.ProjectSecret{
			{Name: "payments", SecretRef: corev1.LocalObjectReference{Name: "apart-prod"}},
			{Name: "payments-staging", SecretRef: corev1.LocalObjectReference{Name: "apart-staging"}, Environments: []v1alpha1.SecretAudience{"staging"}},
		}
		spec.Business = &v1alpha1.BusinessSpec{Slug: "biz-apart", SecretKeyRef: v1alpha1.BusinessKeyRef{Name: "apart-fs-live"},
			PreviewSecretKeyRef: &v1alpha1.BusinessKeyRef{Name: "apart-fs-test"}}
	})
	git.Commit(owner, p.repo, "staging", services)
	p.sync()

	waitForValues(t, "apart-production", "web", map[string]string{"PAYMENTS_KEY": "live"})
	waitForValues(t, "apart-staging", "web", map[string]string{"PAYMENTS_KEY": "sandbox"})
	var all corev1.SecretList
	if err := k8s.List(ctx, &all, client.InNamespace("apart-staging")); err != nil {
		t.Fatal(err)
	}
	for _, secret := range all.Items {
		for key, value := range secret.Data {
			if string(value) == "live" || string(value) == "fsk_live" {
				t.Errorf("Secret %s/%s of staging holds a production value", secret.Name, key)
			}
		}
	}
	if key, err := secretOf("apart-staging", v1alpha1.BusinessSecretName); err != nil || key["FS_SECRET_KEY"] != "fsk_test" {
		t.Errorf("staging's business key = %v (%v), want the one that is not production's", keysOf(key), err)
	}
	if _, err := secretOf("apart-production", "payments-staging"); !apierrors.IsNotFound(err) {
		t.Errorf("production has staging's secret (%v)", err)
	}
}

// Previews take what they are not given themselves from the environment
// they refer to, and nothing beyond what their services ask for.
func TestPreviewsTakeValuesFromTheirReference(t *testing.T) {
	makeSecret(t, operatorNamespace, "refer-shared", map[string]string{"SHARED": "from-staging", "BOTH": "staging's", "FS_SECRET_KEY": "fsk_staging"})
	makeSecret(t, operatorNamespace, "refer-preview", map[string]string{"BOTH": "previews'"})
	services := stackYAML(web("web", "    secretEnv: [SHARED, BOTH, OWN, MINE]\n"), web("keyed", "    secretEnv: [FS_SECRET_KEY, OWN]\n"))
	p := newProject(t, operatorNamespace, "refer", services, func(spec *v1alpha1.ProjectSpec) {
		staging(spec)
		spec.Previews.Reference = "staging"
		spec.Previews.AllowForks = true
		spec.Secrets = []v1alpha1.ProjectSecret{
			{Name: "shared", SecretRef: corev1.LocalObjectReference{Name: "refer-shared"}, Environments: []v1alpha1.SecretAudience{"staging"}},
			{Name: "preview", SecretRef: corev1.LocalObjectReference{Name: "refer-preview"}, Environments: []v1alpha1.SecretAudience{"preview"}},
		}
	})
	git.Commit(owner, p.repo, "staging", services)
	p.pr(1, services)
	fork := git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 2, Files: services, Fork: true, Author: "CONTRIBUTOR"})
	p.sync()
	waitForEnvironment(t, "refer-staging", func(*v1alpha1.Environment) error { return nil })

	// What is missing is asked for where the next preview finds it as well.
	waitForEnvironment(t, "refer-pr-1", func(env *v1alpha1.Environment) error {
		if text := conditions(env); !strings.Contains(text, "OWN") || !strings.Contains(text, "refer-staging") {
			return fmt.Errorf("conditions: %s", text)
		}
		return nil
	})
	makeSecret(t, "refer-staging", "web", map[string]string{"OWN": "by hand", "MINE": "staging's", "UNASKED": "secret", "FS_SECRET_KEY": "fsk_staging"})
	makeSecret(t, "refer-staging", "keyed", map[string]string{"OWN": "by hand", "FS_SECRET_KEY": "fsk_staging"})
	makeSecret(t, "refer-staging", "unrelated", map[string]string{"ELSE": "secret"})
	makeSecret(t, "refer-pr-1", "web", map[string]string{"MINE": "this preview's"})
	resync(t, "refer-pr-1")
	waitForValues(t, "refer-pr-1", "web", map[string]string{"SHARED": "from-staging", "BOTH": "previews'", "OWN": "by hand", "MINE": "this preview's"})

	if keyed, err := secretOf("refer-pr-1", "reference-keyed"); err != nil || keyed["OWN"] != "by hand" {
		t.Errorf("the second service got %v (%v)", keysOf(keyed), err)
	}
	var all corev1.SecretList
	if err := k8s.List(ctx, &all, client.InNamespace("refer-pr-1")); err != nil {
		t.Fatal(err)
	}
	for _, secret := range all.Items {
		for key, value := range secret.Data {
			if string(value) == "secret" || string(value) == "fsk_staging" {
				t.Errorf("Secret %s of the preview holds staging's %s, which no service asks for or may have", secret.Name, key)
			}
		}
	}

	// The service that asks for the business's key is told it has none.
	waitForEnvironment(t, "refer-pr-1", func(env *v1alpha1.Environment) error {
		if text := conditions(env); !strings.Contains(text, "FS_SECRET_KEY") {
			return fmt.Errorf("conditions: %s", text)
		}
		return nil
	})

	// Setting the value in the reference is enough for a change, too.
	makeSecret(t, "refer-staging", "web", map[string]string{"OWN": "changed", "MINE": "staging's"})
	resync(t, "refer-pr-1")
	waitForValues(t, "refer-pr-1", "web", map[string]string{"OWN": "changed"})

	// An approved fork runs, and takes nothing from staging.
	eventually(t, "the fork to await approval", func() error {
		if got := awaiting(t, p); got[2] != fork {
			return fmt.Errorf("awaiting approval = %v", got)
		}
		return nil
	})
	git.SetLabels(owner, p.repo, 2, "safe-to-preview")
	p.sync()
	waitForEnvironment(t, "refer-pr-2", func(env *v1alpha1.Environment) error {
		if text := conditions(env); !strings.Contains(text, "SHARED") || !strings.Contains(text, "OWN") || strings.Contains(text, "refer-staging") {
			return fmt.Errorf("conditions: %s", text)
		}
		return nil
	})
	for _, name := range []string{"reference-web", "shared"} {
		if _, err := secretOf("refer-pr-2", name); !apierrors.IsNotFound(err) {
			t.Errorf("the fork has Secret %s of staging (%v)", name, err)
		}
	}

	// Without the setting, the copies go.
	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Previews.Reference = "" })
	eventually(t, "staging's values to leave the preview", func() error {
		for _, name := range []string{"reference-web", "shared"} {
			if _, err := secretOf("refer-pr-1", name); !apierrors.IsNotFound(err) {
				return fmt.Errorf("Secret %s is still there (%v)", name, err)
			}
		}
		return nil
	})
}

// Values are only read from the namespace the operator made for the
// reference: one of that name that was there before is somebody else's.
func TestAReferenceInSomebodyElsesNamespaceGivesNothing(t *testing.T) {
	if err := k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "foreign-staging"}}); err != nil {
		t.Fatal(err)
	}
	makeSecret(t, "foreign-staging", "web", map[string]string{"TOKEN": "theirs"})
	services := stackYAML(web("web", "    secretEnv: [TOKEN]\n"))
	p := newProject(t, operatorNamespace, "foreign", services, func(spec *v1alpha1.ProjectSpec) {
		staging(spec)
		spec.Previews.Reference = "staging"
	})
	git.Commit(owner, p.repo, "staging", services)
	p.pr(1, services)
	p.sync()
	waitForEnvironment(t, "foreign-staging", hasCondition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionFalse, "already exists"))
	resync(t, "foreign-pr-1")
	waitForEnvironment(t, "foreign-pr-1", hasCondition(v1alpha1.ConditionSecretsMissing, metav1.ConditionTrue,
		`the environment "staging", which previews take values from (spec.previews.reference), is not there yet`))
	if _, err := secretOf("foreign-pr-1", "reference-web"); !apierrors.IsNotFound(err) {
		t.Errorf("the preview was given somebody else's Secret (%v)", err)
	}
}

// Mistakes in the two lists are refused when the Project is written.
func TestTheProjectChecksItsEnvironments(t *testing.T) {
	for want, change := range map[string]func(*v1alpha1.ProjectSpec){
		"previews.reference must be": func(s *v1alpha1.ProjectSpec) { s.Previews.Reference = "qa" },
		"secrets[].environments can hold": func(s *v1alpha1.ProjectSpec) {
			s.Secrets = []v1alpha1.ProjectSecret{{Name: "x", SecretRef: corev1.LocalObjectReference{Name: "x"}, Environments: []v1alpha1.SecretAudience{"stagign"}}}
		},
		"cannot be called 'production'": func(s *v1alpha1.ProjectSpec) { s.Environments[0].Name = "production" },
		"should match":                  func(s *v1alpha1.ProjectSpec) { s.Environments[0].Name = "pr-1" },
	} {
		spec := v1alpha1.ProjectSpec{Repository: v1alpha1.Repository{Owner: owner, Name: "x", CredentialsSecretRef: v1alpha1.SecretKeyRef{Name: "x"}}}
		staging(&spec)
		change(&spec)
		err := k8s.Create(ctx, &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: "wrong"}, Spec: spec}, client.DryRunAll)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
	for _, reference := range []string{"", "production", "staging"} {
		spec := v1alpha1.ProjectSpec{Repository: v1alpha1.Repository{Owner: owner, Name: "x", CredentialsSecretRef: v1alpha1.SecretKeyRef{Name: "x"}}}
		staging(&spec)
		spec.Previews.Reference = reference
		if err := k8s.Create(ctx, &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: "right"}, Spec: spec}, client.DryRunAll); err != nil {
			t.Errorf("reference %q: %v", reference, err)
		}
	}
}

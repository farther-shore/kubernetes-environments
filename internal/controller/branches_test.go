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
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
	"github.com/farther-shore/kubernetes-environments/test/fakegit"
)

func neonBinding(t *testing.T, project string, previews v1alpha1.DatabasePreviews, production string) *v1alpha1.DatabaseBinding {
	t.Helper()
	makeSecret(t, operatorNamespace, project+"-neon", map[string]string{"token": neonToken})
	b := binding(operatorNamespace, project, v1alpha1.DatabaseBindingSpec{
		Provider: v1alpha1.DatabaseNeon, APIURL: databaseURL + fakedb.NeonPath,
		CredentialsSecretRef: &v1alpha1.SecretKeyRef{Name: project + "-neon"},
		Neon:                 &v1alpha1.NeonDatabase{ProjectID: project, Database: "app", Role: "app"},
		Production:           v1alpha1.DatabaseProduction{Branch: production}, Previews: previews,
	})
	create(t, b)
	return b
}

// A pull request's author chooses the name of its Git branch. Whatever the
// templates make of it, a preview never gets production's database, nor
// production's place on Farther Shore.
func TestAPreviewNeverUsesProductionsBranchOrEnvironment(t *testing.T) {
	database.AddNeonProject("vault", "trunk")
	if _, err := database.AddNeonBranch("vault", "live", "trunk"); err != nil {
		t.Fatal(err)
	}
	neonBinding(t, "vault", v1alpha1.DatabasePreviews{BranchTemplate: "{{.Branch}}", Create: true}, "live")
	database.AddSupabaseProject("vaultbase")
	makeSecret(t, operatorNamespace, "vaultbase-api", map[string]string{"token": supabaseToken})
	makeSecret(t, operatorNamespace, "vaultbase-db", map[string]string{"DATABASE_URL": "postgres://production"})
	create(t, binding(operatorNamespace, "vaultbase", v1alpha1.DatabaseBindingSpec{
		Provider: v1alpha1.DatabaseSupabase, APIURL: databaseURL + fakedb.SupabasePath,
		CredentialsSecretRef: &v1alpha1.SecretKeyRef{Name: "vaultbase-api"},
		Supabase:             &v1alpha1.SupabaseDatabase{ProjectRef: "vaultbase"},
		Production:           v1alpha1.DatabaseProduction{SecretRef: &corev1.LocalObjectReference{Name: "vaultbase-db"}},
		Previews:             v1alpha1.DatabasePreviews{Create: true},
	}))
	with := func(name string) func(*v1alpha1.ProjectSpec) {
		return func(spec *v1alpha1.ProjectSpec) {
			spec.Previews.AllowForks, spec.Previews.Authors = true, v1alpha1.AuthorsAnyone
			phases(t, spec, "database", map[string]any{"bindingRef": map[string]string{"name": name}})
		}
	}
	refusedFor := func(p *project, number int, head string) {
		t.Helper()
		git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: number, Branch: head, Fork: true, Files: stackYAML(web("web"))})
		p.sync()
		name := fmt.Sprintf("%s-pr-%d", p.obj.Name, number)
		waitForEnvironment(t, name, hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse,
			fmt.Sprintf("the preview's branch would be %q, which is production's", head)))
		if data, err := secretOf(name, "database"); err == nil {
			t.Errorf("%s was given a database: %v", name, keysOf(data))
		}
	}
	p := newProject(t, operatorNamespace, "vault", stackYAML(web("web")), with("vault"))
	refusedFor(p, 1, "live")  // the branch production uses
	refusedFor(p, 2, "trunk") // the provider's default branch
	q := newProject(t, operatorNamespace, "vaultbase", stackYAML(web("web")), with("vaultbase"))
	refusedFor(q, 3, "main")

	relayed := newProject(t, operatorNamespace, "guise", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		phases(t, spec, "connection", map[string]any{
			"environmentTemplate": "{{.Branch}}", "backends": []map[string]string{{"backend": "main", "service": "web"}}})
	})
	git.OpenPullRequest(owner, relayed.repo, fakegit.PullRequest{Number: 4, Branch: "production", Files: stackYAML(web("web"))})
	relayed.sync()
	waitForEnvironment(t, "guise-pr-4", hasCondition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, "which is production's"))
}

// Changing how branches are named gives every preview another branch. The
// ones the operator created before go away, and nobody else's do.
func TestChangingTheBranchTemplateLeavesNothingBehind(t *testing.T) {
	database.AddNeonProject("rename", "main")
	theirs, err := database.AddNeonBranch("rename", "ci-7", "main")
	if err != nil {
		t.Fatal(err)
	}
	b := neonBinding(t, "rename", v1alpha1.DatabasePreviews{Create: true}, "main")
	p := newProject(t, operatorNamespace, "rename", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		phases(t, spec, "database", map[string]any{"bindingRef": map[string]string{"name": "rename"}})
	})
	p.pr(7, stackYAML(web("web")))
	p.sync()
	waitUntilReady(t, "rename-pr-7")
	first, ok := database.State().NeonBranch("rename", "preview/rename-pr-7")
	if !ok {
		t.Fatal("the branch was not created")
	}
	use := func(template, branch string) {
		t.Helper()
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(b), b); err != nil {
			t.Fatal(err)
		}
		b.Spec.Previews.BranchTemplate = template
		if err := k8s.Update(ctx, b); err != nil {
			t.Fatal(err)
		}
		resync(t, "rename-pr-7")
		eventually(t, "the preview to use branch "+branch, func() error {
			wanted, ok := database.State().NeonBranch("rename", branch)
			if data, _ := secretOf("rename-pr-7", "database"); !ok || !strings.Contains(data["DATABASE_URL"], wanted.ID) {
				return fmt.Errorf("branch exists: %v; the Secret does not name it", ok)
			}
			return nil
		})
	}
	use("other-{{.PullRequest}}", "other-7")
	second, _ := database.State().NeonBranch("rename", "other-7")
	// The old pods still use the first branch: it stays until they are gone.
	consistently(t, "the branch the running pods use", func() error {
		if deleted := database.State().Neon["rename"].Deleted; len(deleted) != 0 {
			return fmt.Errorf("deleted = %v before the rollout finished", deleted)
		}
		return nil
	})
	waitUntilReady(t, "rename-pr-7")
	eventually(t, "the replaced branch to be deleted", func() error {
		if deleted := database.State().Neon["rename"].Deleted; len(deleted) != 1 || deleted[0] != first.ID {
			return fmt.Errorf("deleted = %v, want [%s]", deleted, first.ID)
		}
		return nil
	})
	// A branch that something else made is used, never taken over.
	use("ci-{{.PullRequest}}", "ci-7")
	git.Close(owner, p.repo, 7)
	p.sync()
	waitForNoEnvironment(t, "rename-pr-7")
	state := database.State()
	if deleted := state.Neon["rename"].Deleted; len(deleted) != 2 || deleted[1] != second.ID {
		t.Errorf("deleted = %v, want [%s %s]", deleted, first.ID, second.ID)
	}
	if _, kept := state.NeonBranch("rename", "ci-7"); !kept {
		t.Errorf("branch %s, which the operator did not create, was deleted", theirs.ID)
	}
}

// Private images are pulled with the project's registry login. The login is
// for the nodes: no service can read it.
func TestPrivateImagesArePulledWithTheProjectsLogin(t *testing.T) {
	login := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: "ghcr"}, Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"ghcr.io":{"auth":"eDp5"}}}`)},
	}
	create(t, login)
	makeSecret(t, operatorNamespace, "not-a-login", map[string]string{"password": "x"})
	both := []v1alpha1.SecretAudience{v1alpha1.AudienceProduction, v1alpha1.AudiencePreview}
	p := newProject(t, operatorNamespace, "private", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		spec.ImagePullSecrets = []v1alpha1.ImagePullSecret{{Name: "ghcr", Environments: both}, {Name: "not-a-login"}}
	})
	p.pr(1, stackYAML(web("web", "    secretEnv: ['.dockerconfigjson']\n")))
	p.sync()
	uses := func(environment string, want ...string) {
		t.Helper()
		eventually(t, "the pull secrets of "+environment, func() error {
			d, ok := deployments(t, environment)["web"]
			if !ok {
				return fmt.Errorf("not deployed")
			}
			var got []string
			for _, ref := range d.Spec.Template.Spec.ImagePullSecrets {
				got = append(got, ref.Name)
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				return fmt.Errorf("imagePullSecrets = %v, want %v", got, want)
			}
			return nil
		})
	}
	uses("private-production", "image-pull-ghcr")
	waitForEnvironment(t, "private-production", hasCondition(v1alpha1.ConditionSecretsMissing, metav1.ConditionTrue, `image pull secret "not-a-login": the Secret in namespace`))
	var copied corev1.Secret
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "private-pr-1", Name: "image-pull-ghcr"}, &copied); err != nil || copied.Type != corev1.SecretTypeDockerConfigJson {
		t.Errorf("the preview's copy: type %q, %v", copied.Type, err)
	}
	waitForEnvironment(t, "private-pr-1", hasCondition(v1alpha1.ConditionSecretsMissing, metav1.ConditionTrue, `needs .dockerconfigjson`))

	// Taken away again, it is gone from the pods and the namespace.
	p.update(func(spec *v1alpha1.ProjectSpec) { spec.ImagePullSecrets = nil })
	uses("private-production")
	eventually(t, "the copy to be removed", func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "private-production", Name: "image-pull-ghcr"}, &copied); !apierrors.IsNotFound(err) {
			return fmt.Errorf("still there (%v)", err)
		}
		return nil
	})
}

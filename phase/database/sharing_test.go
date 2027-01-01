package database

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/phase"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
)

// edit changes the DatabaseBinding.
func (s *setup) edit(change func(*v1alpha1.DatabaseBinding)) {
	s.t.Helper()
	binding := &v1alpha1.DatabaseBinding{}
	if err := s.req.Client.Get(context.Background(), client.ObjectKey{Namespace: "team", Name: "db"}, binding); err != nil {
		s.t.Fatal(err)
	}
	change(binding)
	if err := s.req.Client.Update(context.Background(), binding); err != nil {
		s.t.Fatal(err)
	}
}

// ready reconciles a request until its database is there.
func (s *setup) ready(req phase.Request) {
	s.t.Helper()
	var got phase.Result
	for range 20 {
		var err error
		if got, err = s.p.Reconcile(context.Background(), req); err != nil {
			s.t.Fatal(err)
		}
		if got.Ready {
			return
		}
	}
	s.t.Fatalf("the database of %s never became ready: %+v", req.Environment.Name, got)
}

// another is the preview of the same pull request number of a second
// Project that uses the same DatabaseBinding.
func (s *setup) another() phase.Request {
	req := s.req
	req.Project = &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "blog"}}
	req.Project.Spec.Production.Branch = "main"
	req.Environment = &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "blog-pr-1"},
		Spec: v1alpha1.EnvironmentSpec{Kind: v1alpha1.KindPreview, PullRequest: 1, Branch: "topic"}}
	req.Namespace, req.State = "blog-pr-1", &phase.MemoryState{}
	return req
}

// settle tells the phase that every service runs with what it gave them.
func (s *setup) settle(req phase.Request) {
	s.t.Helper()
	if err := s.p.Settle(context.Background(), req); err != nil {
		s.t.Fatal(err)
	}
}

func (s *setup) branchOf(req phase.Request) string {
	s.t.Helper()
	secret := &corev1.Secret{}
	if err := req.Client.Get(context.Background(), client.ObjectKey{Namespace: req.Namespace, Name: "database"}, secret); err != nil {
		s.t.Fatal(err)
	}
	return secret.Annotations[AnnotationBranch]
}

// Two Projects that keep their previews in one Neon project have pull
// requests with the same numbers. Each preview gets a database of its own,
// and closing one leaves the other's alone.
func TestTwoProjectsInOneNeonProjectDoNotShareABranch(t *testing.T) {
	s := newSetup(t, v1alpha1.DatabaseNeon)
	s.edit(func(b *v1alpha1.DatabaseBinding) { b.Spec.Previews.BranchTemplate = "" })
	blog := s.another()
	s.ready(s.req)
	s.ready(blog)

	shop, other := s.branchOf(s.req), s.branchOf(blog)
	if shop == other || shop != "preview/shop-pr-1" || other != "preview/blog-pr-1" {
		t.Fatalf("the two previews use branches %q and %q, want one each, named after the environment", shop, other)
	}
	if created := s.db.State().Neon["shop"].Created; len(created) != 2 {
		t.Fatalf("branches created = %v, want two", created)
	}
	// shop's pull request closes.
	if deleted, _ := s.teardown(); deleted != 1 {
		t.Fatalf("deleted %d branches, want shop's own", deleted)
	}
	if _, kept := s.db.State().NeonBranch("shop", other); !kept {
		t.Error("closing one Project's pull request deleted the other Project's database")
	}
}

// A preview that has its branch under the name that was the default before
// keeps that branch: a new name would be a new, empty database.
func TestAPreviewKeepsTheBranchItHasUnderTheEarlierDefault(t *testing.T) {
	s := newSetup(t, v1alpha1.DatabaseNeon)
	s.edit(func(b *v1alpha1.DatabaseBinding) { b.Spec.Previews.BranchTemplate = "preview/pr-{{.PullRequest}}" })
	s.ready(s.req)
	// The template is taken out again, as if it had never been set.
	s.edit(func(b *v1alpha1.DatabaseBinding) { b.Spec.Previews.BranchTemplate = "" })
	s.ready(s.req)
	if got := s.branchOf(s.req); got != "preview/pr-1" {
		t.Errorf("the preview moved to branch %q", got)
	}
	if created := s.db.State().Neon["shop"].Created; len(created) != 1 {
		t.Errorf("branches created = %v, want the one it had", created)
	}
	// One the operator did not create, found before the default changed,
	// is kept the same way: the Secret says which branch is in use.
	other := newSetup(t, v1alpha1.DatabaseNeon)
	other.edit(func(b *v1alpha1.DatabaseBinding) { b.Spec.Previews.BranchTemplate = "" })
	if _, err := other.db.AddNeonBranch("shop", "preview/pr-1", "main"); err != nil {
		t.Fatal(err)
	}
	labels := phase.Labels(other.req.Environment, component)
	if err := other.req.Client.Create(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop-pr-1", Name: "database",
		Labels: labels, Annotations: map[string]string{AnnotationBinding: "db", AnnotationBranch: "preview/pr-1"}}}); err != nil {
		t.Fatal(err)
	}
	other.ready(other.req)
	if got := other.branchOf(other.req); got != "preview/pr-1" || len(other.db.State().Neon["shop"].Created) != 0 {
		t.Errorf("branch %q, created %v: want the branch the preview had", got, other.db.State().Neon["shop"].Created)
	}
}

// A branch is a branch of one provider project. When the binding is
// pointed at another project, the branch the operator created in the first
// is deleted there, not forgotten under its namesake in the second.
func TestChangingTheProviderProjectDeletesTheBranchesLeftBehind(t *testing.T) {
	s := newSetup(t, v1alpha1.DatabaseNeon)
	s.db.AddNeonProject("warehouse", "main")
	s.ready(s.req)
	first, ok := s.db.State().NeonBranch("shop", "topic")
	if !ok {
		t.Fatal("no branch in the first project")
	}
	s.edit(func(b *v1alpha1.DatabaseBinding) { b.Spec.Neon.ProjectID = "warehouse" })
	s.ready(s.req)
	// Until the new pods are up, the old ones use the first branch.
	if deleted := s.db.State().Neon["shop"].Deleted; len(deleted) != 0 {
		t.Fatalf("the branch in use was deleted before the services moved off it: %v", deleted)
	}
	s.settle(s.req)
	state := s.db.State()
	if _, there := state.NeonBranch("warehouse", "topic"); !there {
		t.Fatal("no branch in the second project")
	}
	if deleted := state.Neon["shop"].Deleted; len(deleted) != 1 || deleted[0] != first.ID {
		t.Fatalf("branches deleted in the first project = %v, want %s: it was left behind", deleted, first.ID)
	}
	// The environment goes: the second project's branch goes with it.
	if got, err := s.p.Teardown(context.Background(), s.req); err != nil || !got.Done || len(got.Notes) != 0 {
		t.Fatalf("Teardown = %+v, %v", got, err)
	}
	if deleted := s.db.State().Neon["warehouse"].Deleted; len(deleted) != 1 {
		t.Errorf("branches deleted in the second project = %v", deleted)
	}
}

// The same when the environment is deleted before the operator has acted
// on the change: the branch is deleted where it was created.
func TestABranchIsDeletedInTheProjectItWasCreatedIn(t *testing.T) {
	s := newSetup(t, v1alpha1.DatabaseNeon)
	s.db.AddNeonProject("warehouse", "main")
	s.ready(s.req)
	s.edit(func(b *v1alpha1.DatabaseBinding) { b.Spec.Neon.ProjectID = "warehouse" })
	got, err := s.p.Teardown(context.Background(), s.req)
	if err != nil || !got.Done || len(got.Notes) != 0 {
		t.Fatalf("Teardown = %+v, %v", got, err)
	}
	if deleted := s.db.State().Neon["shop"].Deleted; len(deleted) != 1 {
		t.Errorf("the branch in the first project was left behind: deleted %v", deleted)
	}
}

// A branch that cannot be deleted any more, because the binding uses
// another provider now, is said to be left: at once as an event, and on the
// pull request when the environment goes.
func TestABranchThatCanNoLongerBeDeletedIsReported(t *testing.T) {
	s := newSetup(t, v1alpha1.DatabaseNeon)
	events := record.NewFakeRecorder(10)
	s.p.Events = events
	s.ready(s.req)
	s.edit(func(b *v1alpha1.DatabaseBinding) {
		b.Spec.Provider = v1alpha1.DatabaseSupabase
		b.Spec.APIURL = strings.Replace(b.Spec.APIURL, fakedb.NeonPath, fakedb.SupabasePath, 1)
	})
	s.ready(s.req)
	s.settle(s.req)
	s.ready(s.req)
	s.settle(s.req)
	select {
	case event := <-events.Events:
		if !strings.Contains(event, `Database branch "topic" in neon project "shop"`) || !strings.Contains(event, "Delete it by hand") {
			t.Errorf("event = %q", event)
		}
	default:
		t.Fatal("nothing said that the branch in the first provider was left behind")
	}
	if len(events.Events) != 0 {
		t.Errorf("the warning was repeated: %d more", len(events.Events))
	}
	got, err := s.p.Teardown(context.Background(), s.req)
	if err != nil || !got.Done {
		t.Fatalf("Teardown = %+v, %v", got, err)
	}
	if len(got.Notes) != 1 || !strings.Contains(got.Notes[0], `Database branch "topic" in neon project "shop"`) {
		t.Errorf("notes = %v, want the branch that was left", got.Notes)
	}
	if deleted := s.db.State().Supabase["shop"].Deleted; len(deleted) != 1 {
		t.Errorf("the branch of the provider in use was not deleted: %v", deleted)
	}
}

// The Secret the phase writes is written whole. One of that name that the
// phase did not write is somebody's, and is not written over.
func TestASecretThePhaseDidNotWriteIsLeftAlone(t *testing.T) {
	s := newSetup(t, v1alpha1.DatabaseNeon)
	theirs := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop-pr-1", Name: "database"},
		Data: map[string][]byte{"DB_ENCRYPTION_KEY": []byte("keep")}}
	if err := s.req.Client.Create(context.Background(), theirs); err != nil {
		t.Fatal(err)
	}
	var got phase.Result
	for range 5 {
		got = s.reconcile()
	}
	if got.Ready || !got.Failed || !strings.Contains(got.Message, `Secret "database" in namespace "shop-pr-1" was not written by the operator's database phase`) ||
		!strings.Contains(got.Message, "spec.secretName") {
		t.Fatalf("Reconcile = %+v, want a refusal that names the Secret", got)
	}
	if err := s.req.Client.Get(context.Background(), client.ObjectKeyFromObject(theirs), theirs); err != nil {
		t.Fatal(err)
	}
	if string(theirs.Data["DB_ENCRYPTION_KEY"]) != "keep" || len(theirs.Data) != 1 {
		t.Errorf("the Secret was written over: %v", theirs.Data)
	}
	// Under a name of its own the phase goes on, and still leaves it alone.
	s.edit(func(b *v1alpha1.DatabaseBinding) { b.Spec.SecretName = "database-url" })
	s.ready(s.req)
	if _, err := s.p.Teardown(context.Background(), s.req); err != nil {
		t.Fatal(err)
	}
	if err := s.req.Client.Get(context.Background(), client.ObjectKeyFromObject(theirs), theirs); err != nil {
		t.Errorf("the Secret was removed with the phase: %v", err)
	}
}

// A project secret is copied into the environment on every pass, whole,
// like the phase's own Secret. Two of one name would undo each other.
func TestAProjectSecretOfTheSameNameIsRefused(t *testing.T) {
	s := newSetup(t, v1alpha1.DatabaseNeon)
	s.req.Project.Spec.Secrets = []v1alpha1.ProjectSecret{{Name: "database", Environments: []v1alpha1.SecretAudience{v1alpha1.AudiencePreview}}}
	got := s.reconcile()
	if got.Ready || !got.Failed || !strings.Contains(got.Message, `which is also the name of a project secret`) {
		t.Fatalf("Reconcile = %+v", got)
	}
	// One that is not shared with previews is not in the way.
	s.req.Project.Spec.Secrets[0].Environments = nil
	s.ready(s.req)
}

// A fork's author chooses the name of the fork's Git branch. It may be the
// name of a branch of the repository itself, and that branch's database is
// not the fork's.
func TestAForkIsNotGivenAnotherPullRequestsBranch(t *testing.T) {
	s := newSetup(t, v1alpha1.DatabaseSupabase)
	// Made for pull request 10 of the repository, from its branch "topic".
	theirs := s.db.AddSupabaseBranch("shop", fakedb.SupabaseBranch{Name: "topic", GitBranch: "topic", PullRequest: 10})
	// A branch of that name with no pull request at all: also not the fork's.
	plain := s.db.AddSupabaseBranch("shop", fakedb.SupabaseBranch{Name: "topic-2", GitBranch: "topic"})
	s.req.Environment.Spec.Fork = true
	s.ready(s.req)
	s.ready(s.req)

	state := s.db.State().Supabase["shop"]
	if len(state.Created) != 1 {
		t.Fatalf("branches created = %v, want one of the fork's own", state.Created)
	}
	own, _ := s.db.State().SupabaseBranch("shop", state.Created[0])
	if own.GitBranch != "fork/pr-1/topic" || own.ID == theirs.ID || own.ID == plain.ID {
		t.Fatalf("the fork's branch = %+v", own)
	}
	if got := s.branchOf(s.req); got != own.Name {
		t.Errorf("the fork's preview uses branch %q, want its own %q", got, own.Name)
	}
	if deleted, _ := s.teardown(); deleted != 1 {
		t.Errorf("deleted %d branches, want the fork's own", deleted)
	}
	for _, id := range []string{theirs.ID, plain.ID} {
		if _, kept := s.db.State().SupabaseBranch("shop", id); !kept {
			t.Errorf("branch %s, which is not the fork's, was deleted", id)
		}
	}
}

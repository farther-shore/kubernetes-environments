package database

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/phase"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
)

// staging is the request of an environment that lives on beside production.
func (s *setup) staging() phase.Request {
	s.req.Project.Spec.Environments = []v1alpha1.PersistentEnvironment{{Name: "staging", Branch: "release"}}
	req := s.req
	req.Environment = &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "shop-staging"},
		Spec: v1alpha1.EnvironmentSpec{Kind: v1alpha1.KindPersistent, Name: "staging", Branch: "release"}}
	req.Namespace, req.State = "shop-staging", &phase.MemoryState{}
	return req
}

func (s *setup) message(req phase.Request) string {
	s.t.Helper()
	got, err := s.p.Reconcile(s.t.Context(), req)
	if err != nil {
		s.t.Fatal(err)
	}
	if got.Ready {
		return "ready"
	}
	return got.Message
}

// Its database branch is one a person made: called like the environment on
// Neon, of its Git branch on Supabase. The operator uses it, and neither
// creates nor deletes it.
func TestAPersistentEnvironmentUsesABranchThatIsThere(t *testing.T) {
	for _, provider := range []v1alpha1.DatabaseProvider{v1alpha1.DatabaseNeon, v1alpha1.DatabaseSupabase} {
		s := newSetup(t, provider)
		staging := s.staging()
		if got := s.message(staging); !strings.Contains(got, "waiting for") {
			t.Fatalf("%s: without its branch: %s", provider, got)
		}
		if state := s.db.State(); len(state.Neon["shop"].Created)+len(state.Supabase["shop"].Created) != 0 {
			t.Fatalf("%s: the operator created a branch for staging", provider)
		}
		if provider == v1alpha1.DatabaseSupabase {
			s.db.AddSupabaseBranch("shop", fakedb.SupabaseBranch{Name: "release", GitBranch: "release"})
		} else if _, err := s.db.AddNeonBranch("shop", "staging", "main"); err != nil {
			t.Fatal(err)
		}
		s.ready(staging)
		s.settle(staging)
		got, err := s.p.Teardown(t.Context(), staging)
		if err != nil || !got.Done {
			t.Fatalf("%s: Teardown = %+v, %v", provider, got, err)
		}
		if state := s.db.State(); len(state.Neon["shop"].Deleted)+len(state.Supabase["shop"].Deleted) != 0 {
			t.Errorf("%s: staging's database was deleted with the environment", provider)
		}
	}
}

func TestAPersistentEnvironmentIsNeverGivenProductionsDatabase(t *testing.T) {
	for _, provider := range []v1alpha1.DatabaseProvider{v1alpha1.DatabaseNeon, v1alpha1.DatabaseSupabase} {
		s := newSetup(t, provider)
		s.edit(func(b *v1alpha1.DatabaseBinding) {
			b.Spec.Environments = []v1alpha1.DatabaseEnvironment{{Name: "staging", Branch: "main"}}
		})
		if got := s.message(s.staging()); !strings.Contains(got, `"main", which is production's`) {
			t.Errorf("%s: %s", provider, got)
		}
	}
	// Neon's default branch counts as production's whatever the binding says.
	s := newSetup(t, v1alpha1.DatabaseNeon)
	s.edit(func(b *v1alpha1.DatabaseBinding) {
		b.Spec.Production.Branch = "live"
		b.Spec.Environments = []v1alpha1.DatabaseEnvironment{{Name: "staging", Branch: "main"}}
	})
	if got := s.message(s.staging()); !strings.Contains(got, "production's") {
		t.Errorf("the default branch: %s", got)
	}
}

// A Secret can say it all, for any provider; without one a static binding
// says what to set rather than handing out production's.
func TestAPersistentEnvironmentsDatabaseCanBeASecret(t *testing.T) {
	for _, provider := range []v1alpha1.DatabaseProvider{v1alpha1.DatabaseStatic, v1alpha1.DatabaseNeon} {
		s := newSetup(t, provider)
		staging := s.staging()
		for name, url := range map[string]string{"live-db": "postgres://live", "staging-db": "postgres://staging"} {
			if err := s.req.Client.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name},
				Data: map[string][]byte{"DATABASE_URL": []byte(url)}}); err != nil {
				t.Fatal(err)
			}
		}
		s.edit(func(b *v1alpha1.DatabaseBinding) {
			b.Spec.Production.SecretRef = &corev1.LocalObjectReference{Name: "live-db"}
		})
		if provider == v1alpha1.DatabaseStatic {
			if got := s.message(staging); !strings.Contains(got, `a secretRef for "staging" under environments`) {
				t.Errorf("without a Secret: %s", got)
			}
		}
		s.edit(func(b *v1alpha1.DatabaseBinding) {
			b.Spec.Environments = []v1alpha1.DatabaseEnvironment{{Name: "staging", SecretRef: &corev1.LocalObjectReference{Name: "staging-db"}}}
		})
		s.ready(staging)
		secret := &corev1.Secret{}
		if err := s.req.Client.Get(t.Context(), client.ObjectKey{Namespace: "shop-staging", Name: "database"}, secret); err != nil || string(secret.Data["DATABASE_URL"]) != "postgres://staging" {
			t.Errorf("%s: DATABASE_URL = %q (%v)", provider, secret.Data["DATABASE_URL"], err)
		}
	}
}

// A preview whose branch would be staging's is refused, and one whose
// branch has become staging's since does not take it along.
func TestAPreviewLeavesAPersistentEnvironmentsDatabaseAlone(t *testing.T) {
	for _, provider := range []v1alpha1.DatabaseProvider{v1alpha1.DatabaseNeon, v1alpha1.DatabaseSupabase} {
		claim := func(s *setup) {
			s.staging()
			s.edit(func(b *v1alpha1.DatabaseBinding) {
				b.Spec.Environments = []v1alpha1.DatabaseEnvironment{{Name: "staging", Branch: "topic"}}
			})
		}
		s := newSetup(t, provider)
		claim(s)
		if got := s.message(s.req); !strings.Contains(got, `the database of environment "staging"`) {
			t.Errorf("%s: %s", provider, got)
		}

		s = newSetup(t, provider)
		s.ready(s.req)
		claim(s)
		if deleted, notes := s.teardown(); deleted != 0 || !strings.Contains(strings.Join(notes, " "), `the branch of environment "staging" now`) {
			t.Errorf("%s: %d branches deleted, notes %v", provider, deleted, notes)
		}
	}
}

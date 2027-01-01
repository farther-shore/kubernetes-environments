package database

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/netguard"
	"github.com/farther-shore/kubernetes-environments/phase"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
)

// setup is a preview with a database, and the provider it asks.
type setup struct {
	t   *testing.T
	db  *fakedb.Server
	p   Phase
	req phase.Request
	// refuse, when set, answers the next request to create a branch instead
	// of the provider. The provider's own goroutine takes it.
	refuse atomic.Pointer[func(http.ResponseWriter)]
}

// refuseWith sets how the next request to create a branch is answered.
func (s *setup) refuseWith(answer func(http.ResponseWriter)) { s.refuse.Store(&answer) }

func newSetup(t *testing.T, provider v1alpha1.DatabaseProvider) *setup {
	t.Helper()
	s := &setup{t: t, db: fakedb.New(fakedb.Options{})}
	s.db.AddNeonProject("shop", "main")
	s.db.AddSupabaseProject("shop")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if answer := s.refuse.Swap(nil); answer != nil {
				(*answer)(w)
				return
			}
		}
		s.db.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	s.p = New(Options{HTTPClient: server.Client(), Guard: &netguard.Policy{AllowInsecure: true, AllowedHosts: []string{"127.0.0.1"}}})

	meta := metav1.ObjectMeta{Namespace: "team", Name: "db"}
	binding := &v1alpha1.DatabaseBinding{ObjectMeta: meta, Spec: v1alpha1.DatabaseBindingSpec{
		Provider: provider, APIURL: server.URL + fakedb.NeonPath, CredentialsSecretRef: &v1alpha1.SecretKeyRef{Name: "db"},
		Neon:     &v1alpha1.NeonDatabase{ProjectID: "shop", Database: "app", Role: "app"},
		Supabase: &v1alpha1.SupabaseDatabase{ProjectRef: "shop"},
		Previews: v1alpha1.DatabasePreviews{Create: true, BranchTemplate: "topic"},
	}}
	if provider == v1alpha1.DatabaseSupabase {
		binding.Spec.APIURL = server.URL + fakedb.SupabasePath
	}
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	raw, _ := json.Marshal(Config{BindingRef: &BindingRef{Name: "db"}})
	s.req = phase.Request{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(binding,
			&corev1.Secret{ObjectMeta: meta, Data: map[string][]byte{"token": []byte("t")}}).Build(),
		Project:     &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "shop"}},
		Environment: &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "shop-pr-1"}, Spec: v1alpha1.EnvironmentSpec{Kind: v1alpha1.KindPreview, PullRequest: 1, Branch: "topic"}},
		Namespace:   "shop-pr-1", Config: runtime.RawExtension{Raw: raw}, State: &phase.MemoryState{},
	}
	s.req.Project.Spec.Production.Branch = "main"
	return s
}

func (s *setup) reconcile() phase.Result {
	s.t.Helper()
	got, err := s.p.Reconcile(context.Background(), s.req)
	if err != nil {
		s.t.Fatal(err)
	}
	return got
}

// teardown removes the environment and returns how many branches were deleted.
func (s *setup) teardown() (int, []string) {
	s.t.Helper()
	got, err := s.p.Teardown(context.Background(), s.req)
	if err != nil || !got.Done {
		s.t.Fatalf("Teardown = %+v, %v", got, err)
	}
	state := s.db.State()
	return len(state.Neon["shop"].Deleted) + len(state.Supabase["shop"].Deleted), got.Notes
}

// somebodyElse makes the branch the preview is looking for.
func (s *setup) somebodyElse(provider v1alpha1.DatabaseProvider) {
	s.t.Helper()
	if provider == v1alpha1.DatabaseSupabase {
		s.db.AddSupabaseBranch("shop", fakedb.SupabaseBranch{Name: "topic", GitBranch: "topic"})
	} else if _, err := s.db.AddNeonBranch("shop", "topic", "main"); err != nil {
		s.t.Fatal(err)
	}
}

func answer(status int, header ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		if len(header) == 2 {
			w.Header().Set(header[0], header[1])
		}
		w.WriteHeader(status)
	}
}

// When the provider says no, the operator has created nothing, and a branch
// of that name that somebody makes later is not the operator's to delete.
// When nobody can tell, it still counts as the operator's.
func TestABranchTheProviderRefusedToCreateIsNotTheOperators(t *testing.T) {
	for _, provider := range []v1alpha1.DatabaseProvider{v1alpha1.DatabaseNeon, v1alpha1.DatabaseSupabase} {
		for name, c := range map[string]struct {
			answer func(http.ResponseWriter)
			ours   bool
		}{
			"403":                  {answer(403), false},
			"409":                  {answer(409), false},
			"422":                  {answer(422), false},
			"423":                  {answer(423), false},
			"429":                  {answer(429, "Retry-After", "1"), false},
			"408":                  {answer(408), true},
			"500":                  {answer(500), true},
			"503 with Retry-After": {answer(503, "Retry-After", "1"), true},
			"no answer":            {func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, true},
		} {
			s := newSetup(t, provider)
			s.refuseWith(c.answer)
			if got := s.reconcile(); got.Ready || s.refuse.Load() != nil {
				t.Fatalf("%s, %s: the provider was not asked, or did not refuse: %+v", provider, name, got)
			}
			s.somebodyElse(provider)
			if got := s.reconcile(); !got.Ready {
				t.Fatalf("%s, %s: the branch is not used: %+v", provider, name, got)
			}
			if deleted, _ := s.teardown(); (deleted == 1) != c.ours {
				t.Errorf("%s, %s: %d branches deleted, want it deleted: %v", provider, name, deleted, c.ours)
			}
		}

		// A refusal says nothing about an earlier attempt nobody knows the
		// end of.
		s := newSetup(t, provider)
		for _, status := range []int{500, 403} {
			s.refuseWith(answer(status))
			s.reconcile()
		}
		s.somebodyElse(provider)
		s.reconcile()
		if deleted, _ := s.teardown(); deleted != 1 {
			t.Errorf("%s: a refusal made the operator forget an earlier attempt whose end is not known", provider)
		}
	}
}

// Nothing was asked for when the parent branch does not exist.
func TestABranchThatWasNeverAskedForIsNotTheOperators(t *testing.T) {
	s := newSetup(t, v1alpha1.DatabaseNeon)
	binding := &v1alpha1.DatabaseBinding{}
	if err := s.req.Client.Get(context.Background(), client.ObjectKey{Namespace: "team", Name: "db"}, binding); err != nil {
		t.Fatal(err)
	}
	binding.Spec.Previews.Parent = "nowhere"
	if err := s.req.Client.Update(context.Background(), binding); err != nil {
		t.Fatal(err)
	}
	s.reconcile()
	s.somebodyElse(v1alpha1.DatabaseNeon)
	s.reconcile()
	if deleted, _ := s.teardown(); deleted != 0 {
		t.Error("a branch somebody else made was deleted")
	}
}

// A lost answer does not make the operator take the branch that Supabase's
// own Git integration made for the pull request for the one it asked for.
func TestTheGitIntegrationsBranchIsNotTheOperators(t *testing.T) {
	for _, seen := range []bool{true, false} {
		s := newSetup(t, v1alpha1.DatabaseSupabase)
		s.refuseWith(answer(500))
		s.reconcile()
		s.db.AddSupabaseBranch("shop", fakedb.SupabaseBranch{Name: "integration", GitBranch: "other", PullRequest: 1})
		if seen {
			s.reconcile()
		}
		if deleted, _ := s.teardown(); deleted != 0 {
			t.Errorf("seen before: %v: the integration's branch was deleted", seen)
		}
	}
}

// A branch the operator created and that has become production's since stays.
func TestABranchThatIsProductionsNowIsKept(t *testing.T) {
	for _, provider := range []v1alpha1.DatabaseProvider{v1alpha1.DatabaseNeon, v1alpha1.DatabaseSupabase} {
		s := newSetup(t, provider)
		if got := s.reconcile(); !got.Ready {
			t.Fatalf("%s: %+v", provider, got)
		}
		if provider == v1alpha1.DatabaseSupabase {
			s.req.Project.Spec.Production.Branch = "topic"
		} else {
			binding := &v1alpha1.DatabaseBinding{}
			if err := s.req.Client.Get(context.Background(), client.ObjectKey{Namespace: "team", Name: "db"}, binding); err != nil {
				t.Fatal(err)
			}
			binding.Spec.Production.Branch = "topic"
			if err := s.req.Client.Update(context.Background(), binding); err != nil {
				t.Fatal(err)
			}
		}
		deleted, notes := s.teardown()
		if deleted != 0 || !strings.Contains(strings.Join(notes, " "), "production's branch now") {
			t.Errorf("%s: %d branches deleted, notes %v; want production's branch kept, and said", provider, deleted, notes)
		}
	}
}

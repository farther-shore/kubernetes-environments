package dbprovider_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/farther-shore/kubernetes-environments/internal/dbprovider"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
)

func TestSupabaseStatuses(t *testing.T) {
	statuses := []string{
		"ACTIVE_HEALTHY", "FUNCTIONS_DEPLOYED",
		"COMING_UP", "CREATING_PROJECT", "RUNNING_MIGRATIONS", "MIGRATIONS_PASSED", "MIGRATIONS_FAILED",
		"FUNCTIONS_FAILED", "INACTIVE", "ACTIVE_UNHEALTHY", "INIT_FAILED", "REMOVED", "GOING_DOWN", "UNKNOWN",
		"RESTORING", "UPGRADING", "PAUSING", "SOMETHING_NEW",
	}
	for _, healthy := range dbprovider.SupabaseHealthyStatuses {
		if !slices.Contains(statuses, healthy) {
			t.Errorf("the table does not cover the healthy status %s", healthy)
		}
	}
	if !slices.Equal(dbprovider.SupabaseHealthyStatuses, []string{"ACTIVE_HEALTHY", "FUNCTIONS_DEPLOYED"}) {
		t.Errorf("SupabaseHealthyStatuses = %v; widening it lets services start against a database that is not usable", dbprovider.SupabaseHealthyStatuses)
	}
	for _, status := range statuses {
		t.Run(status, func(t *testing.T) {
			h := setup(t)
			branch := h.fake.AddSupabaseBranch(projectRef, fakedb.SupabaseBranch{GitBranch: "feature/cart", PullRequest: 12, Status: status})

			out, err := h.resolveSupabase(dbprovider.SupabaseRequest{PullRequest: 12})
			if err != nil {
				t.Fatalf("an unhealthy branch must not be an error: %v", err)
			}
			if out.BranchID != branch.ID || out.BranchName != "feature/cart" || out.Created {
				t.Errorf("Resolve = %+v", redact(out))
			}
			want := slices.Contains(dbprovider.SupabaseHealthyStatuses, status)
			if out.Ready != want {
				t.Fatalf("status %s: ready = %v, want %v", status, out.Ready, want)
			}
			if want {
				return
			}
			if !strings.HasPrefix(out.Message, "Supabase branch for pull request #12 is not ready: ") ||
				!strings.Contains(out.Message, status) || out.RetryAfter <= 0 {
				t.Errorf("Resolve = %+v; want a message naming the status", out)
			}
		})
	}
}

func TestSupabaseStatusMessagesUsePlainWords(t *testing.T) {
	h := setup(t)
	branch := h.fake.AddSupabaseBranch(projectRef, fakedb.SupabaseBranch{GitBranch: "feature/cart", Status: "MIGRATIONS_FAILED"})
	failed, err := h.resolveSupabase(dbprovider.SupabaseRequest{GitBranch: "feature/cart"})
	if err != nil || failed.Message != `Supabase branch for git branch "feature/cart" is not ready: its migrations failed (status MIGRATIONS_FAILED)` {
		t.Errorf("Resolve = %+v, %v", failed, err)
	}
	_, err = h.fake.UpdateSupabaseBranch(branch.ID, fakedb.SupabaseUpdate{Status: "COMING_UP"})
	h.noError(err)
	starting, err := h.resolveSupabase(dbprovider.SupabaseRequest{GitBranch: "feature/cart"})
	if err != nil || starting.Message != `Supabase branch for git branch "feature/cart" is not ready: it is still starting (status COMING_UP)` {
		t.Errorf("Resolve = %+v, %v", starting, err)
	}
	if starting.RetryAfter >= failed.RetryAfter {
		t.Errorf("a failed branch (%s) should be looked at less often than a starting one (%s)", failed.RetryAfter, starting.RetryAfter)
	}
}

func TestSupabaseMatchesByPullRequestOrGitBranch(t *testing.T) {
	h := setup(t)
	byPR := h.fake.AddSupabaseBranch(projectRef, fakedb.SupabaseBranch{Name: "cart", GitBranch: "feature/cart", PullRequest: 12})
	byGit := h.fake.AddSupabaseBranch(projectRef, fakedb.SupabaseBranch{Name: "search", GitBranch: "feature/search"})
	h.fake.AddSupabaseBranch("another-project", fakedb.SupabaseBranch{GitBranch: "feature/search", PullRequest: 12})

	for _, tc := range []struct {
		name string
		req  dbprovider.SupabaseRequest
		want fakedb.SupabaseBranch
	}{
		{"pull request number", dbprovider.SupabaseRequest{PullRequest: 12}, byPR},
		{"git branch", dbprovider.SupabaseRequest{GitBranch: "feature/search"}, byGit},
		{"git branch when the pull request number is unknown to Supabase", dbprovider.SupabaseRequest{GitBranch: "feature/search", PullRequest: 40}, byGit},
		{"pull request number wins over git branch", dbprovider.SupabaseRequest{GitBranch: "feature/search", PullRequest: 12}, byPR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := h.resolveSupabase(tc.req)
			if err != nil || !out.Ready {
				t.Fatalf("Resolve = %+v, %v; want ready", redact(out), err)
			}
			if out.BranchID != tc.want.ID || out.BranchName != tc.want.Name {
				t.Errorf("bound to %q (%s), want %q (%s)", out.BranchName, out.BranchID, tc.want.Name, tc.want.ID)
			}
			if got, want := out.Values[dbprovider.ValueSupabaseURL], "https://"+tc.want.Ref+".supabase.co"; got != want {
				t.Errorf("supabaseURL = %q, want %q", got, want)
			}
		})
	}

	// The project's own default branch is production; it is never a match.
	out, err := h.resolveSupabase(dbprovider.SupabaseRequest{GitBranch: "main"})
	if !errors.Is(err, dbprovider.ErrProduction) || out.Ready || out.BranchID != "" {
		t.Errorf("Resolve of the default branch = %+v, %v; want ErrProduction", redact(out), err)
	}
	// Nor is a branch for the Git branch production is deployed from, except
	// to the pull request it was made for.
	named := dbprovider.SupabaseRequest{GitBranch: "feature/search", Production: "feature/search", Create: true}
	if out, err := h.resolveSupabase(named); !errors.Is(err, dbprovider.ErrProduction) || out.Created {
		t.Errorf("Resolve of production's Git branch = %+v, %v; want ErrProduction", redact(out), err)
	}
	named.PullRequest = 12
	if out, err := h.resolveSupabase(named); err != nil || out.BranchID != byPR.ID {
		t.Errorf("Resolve by pull request = %+v, %v; want %s", redact(out), err, byPR.ID)
	}
}

func TestSupabaseMissingBranchWaitsForAnotherSystem(t *testing.T) {
	h := setup(t)
	out, err := h.resolveSupabase(dbprovider.SupabaseRequest{GitBranch: "feature/cart", PullRequest: 12})
	if err != nil || out.Ready || out.Message != "waiting for Supabase branch for pull request #12" || out.RetryAfter <= 0 {
		t.Errorf("Resolve = %+v, %v", out, err)
	}
	out, err = h.resolveSupabase(dbprovider.SupabaseRequest{GitBranch: "feature/cart"})
	if err != nil || out.Ready || out.Message != `waiting for Supabase branch for git branch "feature/cart"` || out.Created {
		t.Errorf("Resolve = %+v, %v", out, err)
	}
	if state := h.fake.State(); len(state.Supabase[projectRef].Branches) != 1 {
		t.Errorf("Resolve created a branch without being asked to")
	}
}

func TestSupabaseValuesAndPasswordRotation(t *testing.T) {
	h := setup(t)
	const password = "p@ss word/with:odd?chars#1"
	branch := h.fake.AddSupabaseBranch(projectRef, fakedb.SupabaseBranch{GitBranch: "feature/cart", PullRequest: 12, Password: password})

	out, err := h.resolveSupabase(dbprovider.SupabaseRequest{PullRequest: 12})
	if err != nil || !out.Ready {
		t.Fatalf("Resolve = %+v, %v; want ready", redact(out), err)
	}
	parsed, err := url.Parse(out.Values[dbprovider.ValueURL])
	if err != nil {
		t.Fatalf("url does not parse as a URL")
	}
	got, _ := parsed.User.Password()
	if parsed.Scheme != "postgresql" || parsed.User.Username() != "postgres" || got != password ||
		parsed.Host != "db."+branch.Ref+".supabase.co:5432" || parsed.Path != "/postgres" || parsed.RawQuery != "" {
		t.Errorf("url has the wrong parts (scheme %q, host %q, path %q, query %q)", parsed.Scheme, parsed.Host, parsed.Path, parsed.RawQuery)
	}
	if strings.Contains(out.Values[dbprovider.ValueURL], password) {
		t.Errorf("the password was not escaped for use in a URL")
	}
	if out.Values[dbprovider.ValueJWTSecret] != branch.JWTSecret || branch.JWTSecret == "" {
		t.Errorf("jwtSecret is not the branch's JWT secret")
	}
	if _, has := out.Values[dbprovider.ValueDirectURL]; has {
		t.Errorf("Supabase has no separate direct URL to report")
	}
	if got := h.fake.LastAuthorization(); got != "Bearer "+supabaseToken {
		t.Errorf("Authorization header was not the bearer token")
	}

	// A rotated password and another database name show up on the next look.
	_, err = h.fake.UpdateSupabaseBranch(branch.ID, fakedb.SupabaseUpdate{Password: "rotated-pass-2", JWTSecret: "rotated-jwt-2"})
	h.noError(err)
	out, err = h.resolveSupabase(dbprovider.SupabaseRequest{PullRequest: 12, Database: "shop"})
	if err != nil || !out.Ready {
		t.Fatalf("Resolve after rotation = %+v, %v", redact(out), err)
	}
	if want := "postgresql://postgres:rotated-pass-2@db." + branch.Ref + ".supabase.co:5432/shop"; out.Values[dbprovider.ValueURL] != want {
		t.Errorf("url after rotation does not carry the new password and database")
	}
	if out.Values[dbprovider.ValueJWTSecret] != "rotated-jwt-2" {
		t.Errorf("jwtSecret after rotation is not the new one")
	}
	h.secrets = append(h.secrets, password)
}

func TestSupabaseCreatesTheBranch(t *testing.T) {
	h := setup(t)
	h.fake.SetSupabaseSettings(fakedb.SupabaseSettings{PollsUntilHealthy: 2})

	first, err := h.resolveSupabase(dbprovider.SupabaseRequest{GitBranch: "feature/cart", PullRequest: 12, Create: true})
	if err != nil {
		t.Fatal(err)
	}
	if first.Ready || !first.Created || first.BranchID == "" || first.BranchName != "feature/cart" ||
		first.Message != "Supabase branch for pull request #12 is not ready: it is still starting (status COMING_UP)" {
		t.Errorf("first Resolve = %+v", first)
	}
	state := h.fake.State()
	if !slices.Equal(state.Supabase[projectRef].Created, []string{first.BranchID}) {
		t.Errorf("created through the API: %v", state.Supabase[projectRef].Created)
	}
	if b, _ := state.SupabaseBranch(projectRef, first.BranchID); b.GitBranch != "feature/cart" {
		t.Errorf("the new branch is for git branch %q", b.GitBranch)
	}

	second, err := h.resolveSupabase(dbprovider.SupabaseRequest{GitBranch: "feature/cart", PullRequest: 12, Create: true})
	if err != nil || second.Ready || second.Created || second.BranchID != first.BranchID {
		t.Errorf("second Resolve = %+v, %v", second, err)
	}
	third, err := h.resolveSupabase(dbprovider.SupabaseRequest{GitBranch: "feature/cart", PullRequest: 12, Create: true})
	if err != nil || !third.Ready || third.Created || third.BranchID != first.BranchID {
		t.Errorf("third Resolve = %+v, %v", redact(third), err)
	}
	if created := h.fake.State().Supabase[projectRef].Created; len(created) != 1 {
		t.Errorf("created through the API: %v, want one branch", created)
	}

	// Without a Git branch there is nothing to create a branch for.
	out, err := h.supabase.Resolve(context.Background(), dbprovider.SupabaseRequest{ProjectRef: projectRef, PullRequest: 13, Create: true})
	h.heard(out, err)
	if err == nil {
		t.Errorf("Resolve = %+v, want an error", out)
	}
}

func TestSupabaseDeleteBranch(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	foreign := h.fake.AddSupabaseBranch(projectRef, fakedb.SupabaseBranch{GitBranch: "someone-elses"})
	out, err := h.resolveSupabase(dbprovider.SupabaseRequest{GitBranch: "feature/cart", Create: true})
	if err != nil || !out.Created || !out.Ready {
		t.Fatalf("Resolve = %+v, %v", redact(out), err)
	}

	h.noError(h.supabase.DeleteBranch(ctx, out.BranchID))
	state := h.fake.State()
	if !slices.Equal(state.Supabase[projectRef].Deleted, state.Supabase[projectRef].Created) {
		t.Errorf("deleted %v, created %v; want only the created branch deleted", state.Supabase[projectRef].Deleted, state.Supabase[projectRef].Created)
	}
	if _, exists := state.SupabaseBranch(projectRef, foreign.ID); !exists {
		t.Errorf("a branch the operator did not create was deleted")
	}

	// Already gone is fine.
	h.noError(h.supabase.DeleteBranch(ctx, out.BranchID))

	err = h.supabase.DeleteBranch(ctx, "")
	h.heard(dbprovider.Outcome{}, err)
	if err == nil {
		t.Errorf("deleting without an id must be an error")
	}
}

func TestSupabaseUnknownProjectIsAClearError(t *testing.T) {
	h := setup(t)
	out, err := h.resolveSupabase(dbprovider.SupabaseRequest{ProjectRef: "nosuchref", GitBranch: "feature/cart", Create: true})
	var refusal *dbprovider.HTTPError
	if !errors.As(err, &refusal) || refusal.Status != http.StatusNotFound {
		t.Fatalf("Resolve = %+v, %v; want a 404 HTTPError", out, err)
	}
	if !strings.Contains(err.Error(), `Supabase project "nosuchref" was not found`) {
		t.Errorf("error = %v", err)
	}
}

func TestSupabaseBranchThatVanishesBetweenListAndDetail(t *testing.T) {
	// A hand-made API: the list names a branch whose detail answers 404.
	api := http.NewServeMux()
	api.HandleFunc("GET /v1/projects/ref/branches", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"branches":[{"id":"b1","name":"cart","git_branch":"feature/cart","is_default":false,"status":"CREATING_PROJECT"}]}`))
	})
	api.HandleFunc("GET /v1/branches/b1", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	h := handMade(t, api)
	out, err := h.supabase.Resolve(context.Background(), dbprovider.SupabaseRequest{ProjectRef: "ref", GitBranch: "feature/cart"})
	h.heard(out, err)
	if err != nil || out.Ready || out.BranchID != "b1" || out.Message != `Supabase branch for git branch "feature/cart" is not available yet` {
		t.Errorf("Resolve = %+v, %v", out, err)
	}
}

// A branch that carries a pull request's number is that pull request's. It
// is never found for another pull request because the two Git branches
// happen to have one name, as a fork's and the repository's can.
func TestSupabaseNeverMatchesAnotherPullRequestsBranchByItsGitBranch(t *testing.T) {
	h := setup(t)
	theirs := h.fake.AddSupabaseBranch(projectRef, fakedb.SupabaseBranch{Name: "checkout", GitBranch: "feature/checkout", PullRequest: 10})

	out, err := h.resolveSupabase(dbprovider.SupabaseRequest{GitBranch: "feature/checkout", PullRequest: 11})
	if err != nil || out.Ready || out.BranchID != "" || len(out.Values) != 0 {
		t.Fatalf("pull request 11 was given %q (%s), the branch of pull request 10: %+v, %v", out.BranchName, out.BranchID, redact(out), err)
	}
	if id, err := h.supabase.FindBranchID(context.Background(), dbprovider.SupabaseRequest{ProjectRef: projectRef, GitBranch: "feature/checkout", PullRequest: 11}); err != nil || id != "" {
		t.Errorf("FindBranchID = %q, %v", id, err)
	}
	// Its own pull request still finds it, and so does a lookup that names
	// no pull request (how the operator finds a branch it created).
	for _, req := range []dbprovider.SupabaseRequest{{GitBranch: "feature/checkout", PullRequest: 10}, {GitBranch: "feature/checkout"}} {
		if out, err := h.resolveSupabase(req); err != nil || out.BranchID != theirs.ID {
			t.Errorf("%+v: bound to %q, want %q (%v)", req, out.BranchID, theirs.ID, err)
		}
	}
}

// A fork's preview has a branch name of its own, derived from the Git branch
// it was opened from. The production check is made on the Git branch itself,
// so a fork cannot get around it by being called like production.
func TestSupabaseRefusesProductionsBranchUnderADerivedName(t *testing.T) {
	h := setup(t)
	for _, production := range []string{"live", ""} {
		asked := production
		if asked == "" {
			asked = "main" // the provider's default branch in the fake
		}
		req := dbprovider.SupabaseRequest{GitBranch: "fork/pr-3/" + asked, Asked: asked, PullRequest: 3, Production: production, Create: true}
		if out, err := h.resolveSupabase(req); !errors.Is(err, dbprovider.ErrProduction) {
			t.Errorf("asked %q: got %+v, %v; want ErrProduction", asked, redact(out), err)
		}
	}
	if out, err := h.resolveSupabase(dbprovider.SupabaseRequest{GitBranch: "fork/pr-3/topic", Asked: "topic", PullRequest: 3, Production: "live", Create: true}); err != nil || out.BranchName == "" {
		t.Errorf("an ordinary fork branch was refused: %+v, %v", redact(out), err)
	}
}

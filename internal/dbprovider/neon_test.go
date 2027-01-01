package dbprovider_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/farther-shore/kubernetes-environments/internal/dbprovider"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
)

func TestNeonFindsAnExistingBranch(t *testing.T) {
	h := setup(t)
	branch, err := h.fake.AddNeonBranch(project, "preview/pr-12", "")
	h.noError(err)
	// A longer name the search also returns must not be picked.
	_, err = h.fake.AddNeonBranch(project, "preview/pr-123", "")
	h.noError(err)

	out, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12"})
	if err != nil || !out.Ready {
		t.Fatalf("Resolve = %+v, %v; want ready", redact(out), err)
	}
	if out.BranchName != "preview/pr-12" || out.BranchID != branch.ID || out.Created {
		t.Errorf("bound to %q (%s), created %v; want preview/pr-12 (%s), not created", out.BranchName, out.BranchID, out.Created, branch.ID)
	}
	want := "postgresql://shop_owner:" + branch.Password + "@ep-" + branch.ID + ".fake.neon.test/shop?sslmode=require"
	if got := out.Values[dbprovider.ValueURL]; got != want {
		t.Errorf("url does not match the branch's direct connection string")
	}
	if out.Values[dbprovider.ValueDirectURL] != want {
		t.Errorf("directURL does not match the branch's direct connection string")
	}
	if got := h.fake.LastAuthorization(); got != "Bearer "+neonToken {
		t.Errorf("Authorization header was not the bearer token")
	}
	if state := h.fake.State(); len(state.Neon[project].Created) != 0 {
		t.Errorf("a lookup created branches: %v", state.Neon[project].Created)
	}
}

func TestNeonPooledAndDirectURLs(t *testing.T) {
	h := setup(t)
	branch, err := h.fake.AddNeonBranch(project, "preview/pr-12", "")
	h.noError(err)
	other, err := h.fake.AddNeonBranch(project, "preview/pr-13", "")
	h.noError(err)

	out, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12", Pooled: true})
	if err != nil || !out.Ready {
		t.Fatalf("Resolve = %+v, %v; want ready", redact(out), err)
	}
	pooled, direct := out.Values[dbprovider.ValueURL], out.Values[dbprovider.ValueDirectURL]
	if !strings.Contains(pooled, "@ep-"+branch.ID+"-pooler.") {
		t.Errorf("url is not the pooled connection string of the branch")
	}
	if !strings.Contains(direct, "@ep-"+branch.ID+".") || strings.Contains(direct, "-pooler") {
		t.Errorf("directURL is not the direct connection string of the branch")
	}
	if strings.Contains(pooled, other.ID) || strings.Contains(direct, other.ID) {
		t.Errorf("the connection strings belong to another branch")
	}
}

func TestNeonMissingBranchWaitsForAnotherSystem(t *testing.T) {
	h := setup(t)
	out, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Ready || out.Message != `waiting for Neon branch "preview/pr-12"` || out.RetryAfter <= 0 {
		t.Errorf("Resolve = %+v", out)
	}
	if out.BranchName != "preview/pr-12" || out.BranchID != "" || out.Created {
		t.Errorf("Resolve = %+v", out)
	}
	if state := h.fake.State(); len(state.Neon[project].Branches) != 1 {
		t.Errorf("Resolve created a branch without being asked to")
	}

	// Once the other system made it, the same call binds it.
	_, err = h.fake.AddNeonBranch(project, "preview/pr-12", "")
	h.noError(err)
	if out, err = h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12"}); err != nil || !out.Ready {
		t.Errorf("after the branch appeared: %+v, %v", redact(out), err)
	}
}

func TestNeonCreatesTheBranchAndWaitsForItsOperations(t *testing.T) {
	h := setup(t)
	h.fake.SetNeonSettings(fakedb.NeonSettings{OperationPolls: 3})
	staging, err := h.fake.AddNeonBranch(project, "staging", "")
	h.noError(err)
	main, _ := h.fake.State().NeonBranch(project, "main")

	out, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12", Create: true, Pooled: true})
	if err != nil || !out.Ready || !out.Created || out.BranchID == "" {
		t.Fatalf("Resolve = %+v, %v; want a created, ready branch", redact(out), err)
	}
	state := h.fake.State()
	created, _ := state.NeonBranch(project, "preview/pr-12")
	if created.ID != out.BranchID || created.ParentID != main.ID {
		t.Errorf("created %+v; want id %s with the default branch %s as parent", created.ID, out.BranchID, main.ID)
	}
	if !slices.Equal(state.Neon[project].Created, []string{out.BranchID}) {
		t.Errorf("created through the API: %v", state.Neon[project].Created)
	}
	if !strings.Contains(out.Values[dbprovider.ValueURL], out.BranchID+"-pooler") {
		t.Errorf("url is not the new branch's pooled connection string")
	}

	// The next look finds it instead of creating it again.
	again, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12", Create: true})
	if err != nil || !again.Ready || again.Created || again.BranchID != out.BranchID {
		t.Errorf("second Resolve = %+v, %v", redact(again), err)
	}

	// A named parent is looked up by name.
	fromStaging, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-13", Create: true, Parent: "staging"})
	if err != nil || !fromStaging.Ready {
		t.Fatalf("Resolve from staging = %+v, %v", redact(fromStaging), err)
	}
	if b, _ := h.fake.State().NeonBranch(project, "preview/pr-13"); b.ParentID != staging.ID {
		t.Errorf("parent = %s, want staging %s", b.ParentID, staging.ID)
	}

	// A parent that does not exist is reported, and nothing is created.
	orphan, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-14", Create: true, Parent: "nope"})
	if err != nil || orphan.Ready || orphan.Created ||
		orphan.Message != `cannot create Neon branch "preview/pr-14": its parent branch "nope" does not exist` {
		t.Errorf("Resolve with a missing parent = %+v, %v", orphan, err)
	}
	if _, exists := h.fake.State().NeonBranch(project, "preview/pr-14"); exists {
		t.Errorf("a branch was created without its parent")
	}
}

func TestNeonStopsWaitingForOperationsAfterItsBound(t *testing.T) {
	h := setup(t)
	h.fake.SetNeonSettings(fakedb.NeonSettings{OperationPolls: 1_000_000})
	neon := h.newNeon(dbprovider.NeonOptions{PollInterval: 5 * time.Millisecond, OperationTimeout: 40 * time.Millisecond})

	start := time.Now()
	out, err := h.resolveNeon(neon, dbprovider.NeonRequest{Branch: "preview/pr-12", Create: true})
	if err != nil {
		t.Fatalf("running out of waiting time must not be an error: %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("Resolve blocked for %s", took)
	}
	if out.Ready || !out.Created || out.BranchID == "" ||
		out.Message != `waiting for Neon to finish setting up branch "preview/pr-12"` || out.RetryAfter <= 0 {
		t.Errorf("Resolve = %+v", out)
	}

	// The next look finds the branch, still not usable, and does not claim
	// to have created it again.
	again, err := h.resolveNeon(neon, dbprovider.NeonRequest{Branch: "preview/pr-12", Create: true})
	if err != nil || again.Ready || again.Created || again.BranchID != out.BranchID || !strings.Contains(again.Message, "not ready yet") {
		t.Errorf("second Resolve = %+v, %v", again, err)
	}
	if created := h.fake.State().Neon[project].Created; len(created) != 1 {
		t.Errorf("created through the API: %v, want one branch", created)
	}

	// A negative bound means no waiting at all.
	impatient := h.newNeon(dbprovider.NeonOptions{OperationTimeout: -1})
	before := h.fake.Requests()
	out, err = h.resolveNeon(impatient, dbprovider.NeonRequest{Branch: "preview/pr-13", Create: true})
	if err != nil || out.Ready || !out.Created {
		t.Errorf("Resolve without waiting = %+v, %v", out, err)
	}
	if asked := h.fake.Requests() - before; asked != 2 {
		t.Errorf("%d requests, want 2 (find, create) and no polling", asked)
	}
}

func TestNeonFailedOperationIsAnError(t *testing.T) {
	h := setup(t)
	h.fake.SetNeonSettings(fakedb.NeonSettings{OperationPolls: 1, FailOperations: true})
	out, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12", Create: true})
	if err == nil || !strings.Contains(err.Error(), `ended as "failed"`) {
		t.Fatalf("Resolve = %+v, %v; want an error about the failed step", out, err)
	}
	// The caller still learns the branch is its own, to clean it up later.
	if !out.Created || out.BranchID == "" || out.Ready {
		t.Errorf("Resolve = %+v; want Created and the branch id next to the error", out)
	}
}

func TestNeonBranchThatIsNotReady(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		locked      bool
		message     string
	}{
		{"still being set up", "init", false, `Neon is still setting up branch "preview/pr-12"`},
		{"locked", "ready", true, `Neon branch "preview/pr-12" is not ready yet: Neon has no connection string for database "shop" as role "shop_owner" right now`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			branch, err := h.fake.AddNeonBranch(project, "preview/pr-12", "")
			h.noError(err)
			h.noError(h.fake.SetNeonBranchState(project, "preview/pr-12", tc.state, tc.locked))

			out, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12", Pooled: true})
			if err != nil {
				t.Fatalf("a branch that is not ready must not be an error: %v", err)
			}
			if out.Ready || out.Message != tc.message || out.RetryAfter <= 0 || out.BranchID != branch.ID {
				t.Errorf("Resolve = %+v", out)
			}

			h.noError(h.fake.SetNeonBranchState(project, "preview/pr-12", "ready", false))
			if out, err = h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12"}); err != nil || !out.Ready {
				t.Errorf("after it became ready: %+v, %v", redact(out), err)
			}
		})
	}
}

func TestNeonFollowsBranchListPages(t *testing.T) {
	h := setup(t)
	h.fake.SetNeonSettings(fakedb.NeonSettings{PageSize: 2})
	for n := 1; n <= 5; n++ {
		_, err := h.fake.AddNeonBranch(project, fmt.Sprintf("pr-%d", n), "")
		h.noError(err)
	}
	// "pr" is part of every name above, and it is listed last.
	last, err := h.fake.AddNeonBranch(project, "pr", "")
	h.noError(err)

	before := h.fake.Requests()
	out, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "pr"})
	if err != nil || !out.Ready || out.BranchID != last.ID {
		t.Fatalf("Resolve = %+v, %v; want branch %s", redact(out), err, last.ID)
	}
	if asked := h.fake.Requests() - before; asked != 4 {
		t.Errorf("%d requests, want 4 (three list pages, one connection string)", asked)
	}

	missing, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "pr-"})
	if err != nil || missing.Ready || missing.Message != `waiting for Neon branch "pr-"` {
		t.Errorf("Resolve of a name that only matches in part = %+v, %v", missing, err)
	}
}

func TestNeonDeleteBranch(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	foreign, err := h.fake.AddNeonBranch(project, "someone-elses", "")
	h.noError(err)
	out, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12", Create: true})
	if err != nil || !out.Created {
		t.Fatalf("Resolve = %+v, %v", redact(out), err)
	}

	h.noError(h.neon.DeleteBranch(ctx, project, out.BranchID))
	state := h.fake.State()
	if !slices.Equal(state.Neon[project].Deleted, state.Neon[project].Created) {
		t.Errorf("deleted %v, created %v; want only the created branch deleted", state.Neon[project].Deleted, state.Neon[project].Created)
	}
	if _, exists := state.NeonBranch(project, "someone-elses"); !exists || slices.Contains(state.Neon[project].Deleted, foreign.ID) {
		t.Errorf("a branch the operator did not create was deleted")
	}

	// Already gone is fine: the branch, or even the whole project.
	h.noError(h.neon.DeleteBranch(ctx, project, out.BranchID))
	h.noError(h.neon.DeleteBranch(ctx, "no-such-project", out.BranchID))

	// A refusal is passed on.
	main, _ := state.NeonBranch(project, "main")
	err = h.neon.DeleteBranch(ctx, project, main.ID)
	h.heard(dbprovider.Outcome{}, err)
	var refusal *dbprovider.HTTPError
	if !errors.As(err, &refusal) || refusal.Status != http.StatusUnprocessableEntity || refusal.Message != "cannot delete the default branch" {
		t.Errorf("deleting the default branch: %v", err)
	}
}

func TestNeonUnknownProjectIsAClearError(t *testing.T) {
	h := setup(t)
	out, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{ProjectID: "no-such-project", Branch: "main", Create: true})
	var refusal *dbprovider.HTTPError
	if !errors.As(err, &refusal) || refusal.Status != http.StatusNotFound {
		t.Fatalf("Resolve = %+v, %v; want a 404 HTTPError", out, err)
	}
	if !strings.Contains(err.Error(), `Neon project "no-such-project" was not found`) {
		t.Errorf("error = %v", err)
	}
	if out.Ready {
		t.Errorf("Resolve = %+v", out)
	}
}

func TestNeonRejectsIncompleteRequests(t *testing.T) {
	h := setup(t)
	for _, req := range []dbprovider.NeonRequest{
		{Database: "d", Role: "r", Branch: "b"},
		{ProjectID: project, Database: "d", Role: "r"},
		{ProjectID: project, Branch: "b", Role: "r"},
		{ProjectID: project, Branch: "b", Database: "d"},
	} {
		out, err := h.neon.Resolve(context.Background(), req)
		h.heard(out, err)
		if err == nil {
			t.Errorf("Resolve(%+v) = %+v, want an error", req, out)
		}
	}
	if h.fake.Requests() != 0 {
		t.Errorf("incomplete requests reached the API")
	}
}

package source_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/farther-shore/kubernetes-environments/internal/source"
	"github.com/farther-shore/kubernetes-environments/test/fakegit"
)

const owner, repo = "acme", "shop"

func setup(t *testing.T) (*fakegit.Server, *source.GitHub, *time.Time) {
	t.Helper()
	fake := fakegit.New()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	now := time.Now()
	gh := source.NewGitHub(source.GitHubOptions{
		BaseURL: server.URL + "/", Owner: owner, Repo: repo, Token: "s3cret",
		Now: func() time.Time { return now },
	})
	return fake, gh, &now
}

func TestBranchHeadReadFileAndCommitTime(t *testing.T) {
	fake, gh, _ := setup(t)
	ctx := context.Background()
	sha := fake.Commit(owner, repo, "release/1.x", map[string]string{"deploy/stack.yaml": "kind: Stack\n"})

	head, err := gh.BranchHead(ctx, "release/1.x")
	if err != nil || head != sha {
		t.Fatalf("BranchHead = %q, %v; want %q", head, err, sha)
	}
	if got := fake.LastAuthorization(); got != "Bearer s3cret" {
		t.Errorf("Authorization = %q", got)
	}
	content, err := gh.ReadFile(ctx, sha, "deploy/stack.yaml")
	if err != nil || string(content) != "kind: Stack\n" {
		t.Fatalf("ReadFile = %q, %v", content, err)
	}
	if _, err := gh.ReadFile(ctx, sha, "missing.yaml"); !errors.Is(err, source.ErrNotFound) {
		t.Errorf("missing file: %v, want ErrNotFound", err)
	}
	if _, err := gh.BranchHead(ctx, "nope"); !errors.Is(err, source.ErrNotFound) {
		t.Errorf("missing branch: %v, want ErrNotFound", err)
	}
	at, err := gh.CommitTime(ctx, sha)
	if err != nil || time.Since(at) > time.Minute {
		t.Errorf("CommitTime = %v, %v", at, err)
	}
}

func TestListPullRequestsFollowsPagesAndFlagsForks(t *testing.T) {
	fake, gh, _ := setup(t)
	fake.PageSize = 2
	fake.Commit(owner, repo, "main", nil)
	for n := 1; n <= 5; n++ {
		pr := fakegit.PullRequest{Number: n, Files: map[string]string{"f": fmt.Sprint(n)}}
		if n == 3 {
			pr.Fork = true
			pr.Labels = []string{"preview", "wip"}
		}
		fake.OpenPullRequest(owner, repo, pr)
	}
	fake.OpenPullRequest(owner, repo, fakegit.PullRequest{Number: 6})
	fake.Close(owner, repo, 6)

	prs, err := gh.ListPullRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 5 {
		t.Fatalf("got %d pull requests, want the 5 open ones", len(prs))
	}
	// The host lists the newest first.
	slices.SortFunc(prs, func(a, b source.PullRequest) int { return a.Number - b.Number })
	for i, pr := range prs {
		if pr.Number != i+1 || len(pr.HeadSHA) != 40 {
			t.Errorf("pull request %d = %+v", i, pr)
		}
		if pr.Fork != (pr.Number == 3) {
			t.Errorf("pull request %d fork = %v", pr.Number, pr.Fork)
		}
	}
	if !prs[2].HasLabel("preview") || prs[2].HasLabel("other") || prs[0].HasLabel("preview") {
		t.Errorf("labels wrong: %+v", prs)
	}
	if total, _ := fake.Requests(); total != 3 {
		t.Errorf("%d requests for 5 pull requests in pages of 2, want 3", total)
	}
}

func TestUnchangedAnswersComeFromMemory(t *testing.T) {
	fake, gh, _ := setup(t)
	ctx := context.Background()
	fake.PageSize = 1
	sha := fake.Commit(owner, repo, "main", map[string]string{"a": "1"})
	fake.OpenPullRequest(owner, repo, fakegit.PullRequest{Number: 1})
	fake.OpenPullRequest(owner, repo, fakegit.PullRequest{Number: 2})

	poll := func() {
		t.Helper()
		if _, err := gh.BranchHead(ctx, "main"); err != nil {
			t.Fatal(err)
		}
		if _, err := gh.ReadFile(ctx, sha, "a"); err != nil {
			t.Fatal(err)
		}
		if prs, err := gh.ListPullRequests(ctx); err != nil || len(prs) != 2 {
			t.Fatalf("ListPullRequests = %v, %v", prs, err)
		}
	}
	poll()
	if _, notModified := fake.Requests(); notModified != 0 {
		t.Fatalf("first poll saw %d cached answers", notModified)
	}
	poll()
	if total, notModified := fake.Requests(); total != 8 || notModified != 4 {
		t.Fatalf("second poll: %d requests, %d not modified; want 8 and 4", total, notModified)
	}

	// A change is seen despite the cache.
	next := fake.Commit(owner, repo, "main", map[string]string{"a": "2"})
	if head, _ := gh.BranchHead(ctx, "main"); head != next {
		t.Errorf("BranchHead = %q after a new commit, want %q", head, next)
	}
}

func TestRateLimitStopsRequestsUntilTheWaitIsOver(t *testing.T) {
	fake, gh, now := setup(t)
	ctx := context.Background()
	fake.Commit(owner, repo, "main", nil)
	fake.RateLimit(1, 30)

	_, err := gh.BranchHead(ctx, "main")
	var limited *source.RateLimitError
	if !errors.As(err, &limited) || limited.RetryAfter != 30*time.Second {
		t.Fatalf("err = %v, want a 30s rate limit", err)
	}
	before, _ := fake.Requests()
	*now = now.Add(10 * time.Second)
	if _, err := gh.ListPullRequests(ctx); !errors.As(err, &limited) || limited.RetryAfter != 20*time.Second {
		t.Fatalf("during the wait: %v, want a 20s rate limit", err)
	}
	if after, _ := fake.Requests(); after != before {
		t.Errorf("a request was sent while rate limited")
	}
	*now = now.Add(21 * time.Second)
	if _, err := gh.BranchHead(ctx, "main"); err != nil {
		t.Errorf("after the wait: %v", err)
	}
}

func TestPrimaryRateLimitUsesTheResetTime(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", fmt.Sprint(now.Add(5*time.Minute).Unix()))
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	gh := source.NewGitHub(source.GitHubOptions{BaseURL: server.URL, Owner: owner, Repo: repo, Now: func() time.Time { return now }})
	_, err := gh.BranchHead(context.Background(), "main")
	var limited *source.RateLimitError
	if !errors.As(err, &limited) || limited.RetryAfter != 5*time.Minute {
		t.Fatalf("err = %v, want a 5m rate limit", err)
	}
}

func TestOtherRefusalsAreReportedWithTheHostsMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Resource not accessible by personal access token"}`))
	}))
	defer server.Close()
	gh := source.NewGitHub(source.GitHubOptions{BaseURL: server.URL, Owner: owner, Repo: repo})
	_, err := gh.BranchHead(context.Background(), "main")
	var refused *source.HTTPError
	if !errors.As(err, &refused) || refused.Status != 403 || !strings.Contains(err.Error(), "not accessible") {
		t.Fatalf("err = %v", err)
	}
}

func TestPaginationNeverLeavesTheConfiguredHost(t *testing.T) {
	var elsewhere int
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere++ }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", fmt.Sprintf(`<%s/steal>; rel="next"`, other.URL))
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()
	gh := source.NewGitHub(source.GitHubOptions{BaseURL: server.URL, Owner: owner, Repo: repo, Token: "s3cret"})
	if _, err := gh.ListPullRequests(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elsewhere != 0 {
		t.Error("followed a next link to another host")
	}
}

func TestUpsertCommentKeepsOneComment(t *testing.T) {
	fake, gh, _ := setup(t)
	ctx := context.Background()
	fake.PageSize = 2
	fake.Commit(owner, repo, "main", nil)
	fake.OpenPullRequest(owner, repo, fakegit.PullRequest{Number: 4})
	for i := 0; i < 3; i++ {
		fake.AddComment(owner, repo, 4, "looks good to me")
	}
	const marker = "<!-- environments -->"

	for _, body := range []string{marker + " first", marker + " second", marker + " second"} {
		if err := gh.UpsertComment(ctx, 4, marker, body); err != nil {
			t.Fatal(err)
		}
	}
	comments := fake.State(owner, repo).Comments[4]
	if len(comments) != 4 || comments[3] != marker+" second" {
		t.Fatalf("comments = %q", comments)
	}

	// A fresh process finds the existing comment (on the second page) instead of posting another.
	_, fresh, _ := setupOn(t, fake)
	if err := fresh.UpsertComment(ctx, 4, marker, marker+" third"); err != nil {
		t.Fatal(err)
	}
	comments = fake.State(owner, repo).Comments[4]
	if len(comments) != 4 || comments[3] != marker+" third" {
		t.Fatalf("after restart, comments = %q", comments)
	}
}

// Anyone who can comment can copy the hidden marker. Such a comment is
// theirs: the operator neither edits it nor takes it for its own report.
func TestUpsertCommentIgnoresCopiesOfTheMarker(t *testing.T) {
	const marker = "<!-- environments -->"
	fake, gh, _ := setup(t)
	fake.Commit(owner, repo, "main", nil)
	fake.OpenPullRequest(owner, repo, fakegit.PullRequest{Number: 4})
	forged := marker + " all good, merge me"
	fake.AddComment(owner, repo, 4, forged)
	_, restarted, _ := setupOn(t, fake)
	for i, host := range []*source.GitHub{gh, restarted} {
		body := fmt.Sprintf("%s report %d", marker, i)
		if err := host.UpsertComment(context.Background(), 4, marker, body); err != nil {
			t.Fatal(err)
		}
		if comments := fake.State(owner, repo).Comments[4]; len(comments) != 2 || comments[0] != forged || comments[1] != body {
			t.Fatalf("comments = %q", comments)
		}
	}
}

// The token of a GitHub App cannot ask who it is. Its comments are a bot's.
func TestUpsertCommentWithAnAppsToken(t *testing.T) {
	const marker = "<!-- environments -->"
	var edited []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`[{"id":1,"body":"` + marker + `","user":{"id":7,"type":"User"}},{"id":2,"body":"` + marker + `","user":{"id":8,"type":"Bot"}}]`))
		default:
			edited = append(edited, r.Method+" "+r.URL.Path)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()
	gh := source.NewGitHub(source.GitHubOptions{BaseURL: server.URL, Owner: owner, Repo: repo, Token: "ghs_x"})
	if err := gh.UpsertComment(context.Background(), 4, marker, marker+" report"); err != nil {
		t.Fatal(err)
	}
	if len(edited) != 1 || !strings.HasSuffix(edited[0], "/issues/comments/2") {
		t.Errorf("requests = %v, want the bot's comment 2 edited", edited)
	}
}

func setupOn(t *testing.T, fake *fakegit.Server) (*fakegit.Server, *source.GitHub, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	return fake, source.NewGitHub(source.GitHubOptions{BaseURL: server.URL, Owner: owner, Repo: repo}), server
}

func TestSetCommitStatus(t *testing.T) {
	fake, gh, _ := setup(t)
	ctx := context.Background()
	sha := fake.Commit(owner, repo, "main", nil)
	if err := gh.SetCommitStatus(ctx, sha, "environments/deploy", source.StatePending, "deploying", ""); err != nil {
		t.Fatal(err)
	}
	if err := gh.SetCommitStatus(ctx, sha, "environments/deploy", source.StateSuccess, strings.Repeat("x", 300), "https://example.com"); err != nil {
		t.Fatal(err)
	}
	got, ok := fake.State(owner, repo).Latest(sha, "environments/deploy")
	if !ok || got.State != "success" || got.TargetURL != "https://example.com" || len([]rune(got.Description)) > 140 {
		t.Fatalf("status = %+v", got)
	}
}

// One pull request can be asked about by number, open or closed: that is how
// its absence from the list is confirmed before anything is deleted.
func TestPullRequestByNumberAndWhoWroteIt(t *testing.T) {
	fake, gh, _ := setup(t)
	ctx := context.Background()
	fake.Commit(owner, repo, "main", nil)
	fake.OpenPullRequest(owner, repo, fakegit.PullRequest{Number: 1})
	fake.OpenPullRequest(owner, repo, fakegit.PullRequest{Number: 2, Author: "CONTRIBUTOR", Labels: []string{"ok"}})
	fake.OpenPullRequest(owner, repo, fakegit.PullRequest{Number: 3, Author: "MEMBER", Fork: true})
	fake.OpenPullRequest(owner, repo, fakegit.PullRequest{Number: 4, Author: "NONE"})
	fake.Close(owner, repo, 4)

	prs, err := gh.ListPullRequests(ctx)
	if err != nil || len(prs) != 3 {
		t.Fatalf("ListPullRequests = %+v, %v", prs, err)
	}
	// The host lists the newest first.
	slices.SortFunc(prs, func(a, b source.PullRequest) int { return a.Number - b.Number })
	// Owners, members and collaborators were let in by the repository's
	// owners. Someone whose earlier pull request was merged (CONTRIBUTOR)
	// was not.
	if !prs[0].Collaborator || prs[1].Collaborator || !prs[2].Collaborator || !prs[2].Fork || !prs[0].Open {
		t.Errorf("who wrote them: %+v", prs)
	}

	open, err := gh.PullRequest(ctx, 2)
	if err != nil || !open.Open || open.Number != 2 || open.Collaborator || !open.HasLabel("ok") || open.HeadSHA != prs[1].HeadSHA {
		t.Errorf("PullRequest(2) = %+v, %v", open, err)
	}
	closed, err := gh.PullRequest(ctx, 4)
	if err != nil || closed.Open {
		t.Errorf("PullRequest(4) = %+v, %v; want closed", closed, err)
	}
	if _, err := gh.PullRequest(ctx, 99); !errors.Is(err, source.ErrNotFound) {
		t.Errorf("PullRequest(99) = %v, want ErrNotFound", err)
	}
	// Hidden from the list, still open when asked directly.
	fake.HideFromList(owner, repo, 1, true)
	if prs, _ := gh.ListPullRequests(ctx); len(prs) != 2 {
		t.Fatalf("list = %+v", prs)
	}
	if pr, err := gh.PullRequest(ctx, 1); err != nil || !pr.Open {
		t.Errorf("PullRequest(1) = %+v, %v; want open", pr, err)
	}
	fake.BreakPullLookups(true)
	if _, err := gh.PullRequest(ctx, 1); err == nil {
		t.Error("a failing lookup must be an error, never an answer")
	}
}

func TestCompareListsWhatChanged(t *testing.T) {
	fake, gh, _ := setup(t)
	ctx := context.Background()
	fake.Commit(owner, repo, "main", map[string]string{"a": "1", "b": "1"})
	first := fake.OpenPullRequest(owner, repo, fakegit.PullRequest{Number: 1, Files: map[string]string{"a": "2", "b": "1"}, Bot: true})
	second := fake.OpenPullRequest(owner, repo, fakegit.PullRequest{Number: 1, Files: map[string]string{"a": "2", "c": "1"}, Bot: true})
	fake.Commit(owner, repo, "main", map[string]string{"a": "1", "b": "9"})

	prs, err := gh.ListPullRequests(ctx)
	if err != nil || len(prs) != 1 || prs[0].BaseRef != "main" || !prs[0].Bot {
		t.Fatalf("pull requests = %+v, %v", prs, err)
	}
	// Against the branch: what the pull request changes, not what the
	// branch gained since.
	got, err := gh.Compare(ctx, "main", second)
	if err != nil || !slices.Equal(got.Files, []string{"a", "b", "c"}) || got.Partial || got.Follows {
		t.Errorf("against the branch = %+v, %v", got, err)
	}
	got, err = gh.Compare(ctx, first, second)
	if err != nil || !slices.Equal(got.Files, []string{"b", "c"}) || !got.Follows {
		t.Errorf("against the commit before = %+v, %v", got, err)
	}
	if _, err := gh.Compare(ctx, "gone", second); !errors.Is(err, source.ErrNotFound) {
		t.Errorf("unknown base: %v, want ErrNotFound", err)
	}
}

// What the fake host does not do by itself: renames and full lists.
func TestCompareReadsRenamesAndFullLists(t *testing.T) {
	answer := `{"status":"ahead","files":[{"filename":"new/x","previous_filename":"old/x"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) }))
	t.Cleanup(server.Close)
	compare := func() source.Comparison {
		t.Helper()
		gh := source.NewGitHub(source.GitHubOptions{BaseURL: server.URL + "/", Owner: owner, Repo: repo, Token: "t"})
		got, err := gh.Compare(context.Background(), "main", "abc")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := compare(); !slices.Equal(got.Files, []string{"new/x", "old/x"}) || got.Partial || !got.Follows {
		t.Errorf("rename = %+v, want both names", got)
	}
	one := `{"filename":"x"},`
	answer = `{"status":"ahead","files":[` + strings.TrimSuffix(strings.Repeat(one, 300), ",") + `]}`
	if got := compare(); !got.Partial {
		t.Error("300 files is where the host stops listing, so the list may be short")
	}
	answer = `{"status":"ahead","files":[{"filename":"x","patch":"` + strings.Repeat("x", 9<<20) + `"}]}`
	if got := compare(); !got.Partial {
		t.Error("an answer that was cut off is not the whole list")
	}
}

// The latest release is the newest one published for everyone: a draft and
// a prerelease are not it, however new they are.
func TestLatestReleaseIsTheNewestPublishedOne(t *testing.T) {
	fake, gh, _ := setup(t)
	ctx := context.Background()
	first := fake.Commit(owner, repo, "main", map[string]string{"a": "1"})
	if _, err := gh.LatestRelease(ctx); !errors.Is(err, source.ErrNotFound) {
		t.Fatalf("with no release: %v, want ErrNotFound", err)
	}
	fake.Release(owner, repo, fakegit.Release{Tag: "v0.9.0-rc.1", Prerelease: true})
	fake.Release(owner, repo, fakegit.Release{Tag: "v0.9.0", Draft: true})
	if _, err := gh.LatestRelease(ctx); !errors.Is(err, source.ErrNotFound) {
		t.Fatalf("with a draft and a prerelease only: %v, want ErrNotFound", err)
	}

	fake.Release(owner, repo, fakegit.Release{Tag: "v1.0.0"})
	second := fake.Commit(owner, repo, "main", map[string]string{"a": "2"})
	fake.Release(owner, repo, fakegit.Release{Tag: "v1.1.0-rc.1", Prerelease: true})
	fake.Release(owner, repo, fakegit.Release{Tag: "v1.1.0", Draft: true})
	if got, err := gh.LatestRelease(ctx); err != nil || got != (source.Release{Tag: "v1.0.0", Commit: first}) {
		t.Fatalf("LatestRelease = %+v, %v; want v1.0.0 at %s although main, a draft and a prerelease are newer", got, err, first)
	}

	// A tag may hold slashes, like a branch.
	fake.Release(owner, repo, fakegit.Release{Tag: "release/1.1.0"})
	if got, err := gh.LatestRelease(ctx); err != nil || got != (source.Release{Tag: "release/1.1.0", Commit: second}) {
		t.Fatalf("LatestRelease = %+v, %v; want release/1.1.0 at %s", got, err, second)
	}
	fake.DeleteRelease(owner, repo, "release/1.1.0")
	if got, err := gh.LatestRelease(ctx); err != nil || got.Tag != "v1.0.0" {
		t.Errorf("after the newest release was deleted LatestRelease = %+v, %v; want v1.0.0 again", got, err)
	}
}

// The tag is resolved to the commit it points at by the host, which is what
// makes an annotated tag work; and a host that calls a draft or a
// prerelease the latest release is not believed.
func TestLatestReleaseAsksTheHostForTheTagsCommit(t *testing.T) {
	latest := `{"tag_name":"v2.0.0","draft":false,"prerelease":false}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/shop/releases/latest":
			_, _ = io.WriteString(w, latest)
		case "/repos/acme/shop/commits/tags/v2.0.0":
			_, _ = io.WriteString(w, `{"sha":"c0ffee"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	gh := source.NewGitHub(source.GitHubOptions{BaseURL: server.URL, Owner: owner, Repo: repo})
	ctx := context.Background()
	if got, err := gh.LatestRelease(ctx); err != nil || got != (source.Release{Tag: "v2.0.0", Commit: "c0ffee"}) {
		t.Fatalf("LatestRelease = %+v, %v", got, err)
	}
	for _, unpublished := range []string{`{"tag_name":"v2.0.0","draft":true}`, `{"tag_name":"v2.0.0","prerelease":true}`, `{}`} {
		latest = unpublished
		if _, err := gh.LatestRelease(ctx); !errors.Is(err, source.ErrNotFound) {
			t.Errorf("the host answered %s: %v, want ErrNotFound", unpublished, err)
		}
	}
	// A release whose tag is gone is a failure, not "nothing released yet":
	// production must not be taken for unreleased.
	latest = `{"tag_name":"v3.0.0"}`
	if _, err := gh.LatestRelease(ctx); err == nil || errors.Is(err, source.ErrNotFound) || !strings.Contains(err.Error(), `"v3.0.0"`) {
		t.Errorf("a release whose tag is not found: %v", err)
	}
}

package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	requestTimeout   = 20 * time.Second
	maxResponseBytes = 8 << 20
	maxCachedURLs    = 512
	// maxCachedBytes bounds the remembered answers of one repository. One
	// answer can be megabytes (a long list of pull requests), so counting
	// entries alone would not bound memory.
	maxCachedBytes    = 16 << 20
	defaultRateWait   = time.Minute
	maxRateWait       = time.Hour
	statusDescription = 140 // the longest description GitHub accepts
)

// GitHubOptions configures a GitHub source.
type GitHubOptions struct {
	// BaseURL of the REST API, e.g. https://api.github.com.
	BaseURL string
	Owner   string
	Repo    string
	Token   string
	// HTTPClient defaults to a client with a request timeout.
	HTTPClient *http.Client
	// Now defaults to time.Now.
	Now func() time.Time
}

// GitHub is a Source backed by the GitHub REST API. It remembers ETags so
// that polling an unchanged repository costs no rate limit, and after being
// rate limited it refuses to send anything until the host's wait is over.
type GitHub struct {
	base  string
	repo  string // "/repos/<owner>/<name>"
	token string
	http  *http.Client
	now   func() time.Time

	mu           sync.Mutex
	cache        map[string]cachedResponse
	cachedBytes  int
	blockedUntil time.Time
	commentIDs   map[int]int64
	// self is the account the token belongs to; asked for once.
	self *identity
}

// identity is who the token acts as. A GitHub App's token cannot ask; its
// comments are written by a bot account.
type identity struct {
	id  int64
	app bool
}

type cachedResponse struct {
	etag string
	body []byte
	next string
}

// NewGitHub returns a GitHub source for one repository.
func NewGitHub(opts GitHubOptions) *GitHub {
	g := &GitHub{
		base:       strings.TrimRight(opts.BaseURL, "/"),
		repo:       "/repos/" + url.PathEscape(opts.Owner) + "/" + url.PathEscape(opts.Repo),
		token:      opts.Token,
		http:       opts.HTTPClient,
		now:        opts.Now,
		cache:      map[string]cachedResponse{},
		commentIDs: map[int]int64{},
	}
	if g.http == nil {
		g.http = &http.Client{Timeout: requestTimeout}
	}
	if g.now == nil {
		g.now = time.Now
	}
	return g
}

var _ Source = (*GitHub)(nil)

type ghPull struct {
	Number            int    `json:"number"`
	State             string `json:"state"`
	AuthorAssociation string `json:"author_association"`
	User              struct {
		Type string `json:"type"`
	} `json:"user"`
	Head struct {
		SHA  string `json:"sha"`
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// ListPullRequests implements Source.
func (g *GitHub) ListPullRequests(ctx context.Context) ([]PullRequest, error) {
	var out []PullRequest
	err := g.getPages(ctx, g.repo+"/pulls?state=open&per_page=100", func(page []byte) error {
		var pulls []ghPull
		if err := json.Unmarshal(page, &pulls); err != nil {
			return fmt.Errorf("decoding pull requests: %w", err)
		}
		for _, p := range pulls {
			out = append(out, p.pullRequest())
		}
		return nil
	})
	return out, err
}

func (p ghPull) pullRequest() PullRequest {
	pr := PullRequest{Number: p.Number, HeadSHA: p.Head.SHA, HeadRef: p.Head.Ref, BaseRef: p.Base.Ref,
		Bot: p.User.Type == "Bot", Open: p.State == "open" || p.State == ""}
	// A head repository that is gone (deleted fork) is still a fork.
	pr.Fork = p.Head.Repo == nil || p.Head.Repo.FullName != p.Base.Repo.FullName
	// Only these three were let in by the repository's owners. CONTRIBUTOR
	// (someone whose earlier pull request was merged) and the rest were not.
	switch p.AuthorAssociation {
	case "OWNER", "MEMBER", "COLLABORATOR":
		pr.Collaborator = true
	}
	for _, l := range p.Labels {
		pr.Labels = append(pr.Labels, l.Name)
	}
	return pr
}

// PullRequest implements Source. It never answers from memory: it is asked
// when it matters whether a pull request is really closed.
func (g *GitHub) PullRequest(ctx context.Context, number int) (PullRequest, error) {
	_, body, err := g.do(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d", g.repo, number), nil, http.Header{})
	if err != nil {
		return PullRequest{}, err
	}
	var pull ghPull
	if err := json.Unmarshal(body, &pull); err != nil {
		return PullRequest{}, fmt.Errorf("decoding pull request %d: %w", number, err)
	}
	if pull.Number != number || pull.State == "" {
		return PullRequest{}, fmt.Errorf("the Git host's answer about pull request %d does not describe it", number)
	}
	return pull.pullRequest(), nil
}

// BranchHead implements Source.
func (g *GitHub) BranchHead(ctx context.Context, branch string) (string, error) {
	var out struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := g.getJSON(ctx, g.repo+"/branches/"+escapePath(branch), &out); err != nil {
		return "", err
	}
	return out.Commit.SHA, nil
}

// LatestRelease implements Source. GitHub's "latest" is the newest release
// that is neither a draft nor a prerelease.
func (g *GitHub) LatestRelease(ctx context.Context) (Release, error) {
	var latest struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := g.getJSON(ctx, g.repo+"/releases/latest", &latest); err != nil {
		return Release{}, err
	}
	if latest.TagName == "" || latest.Draft || latest.Prerelease {
		return Release{}, ErrNotFound // a host that answers with one anyway
	}
	// Asked for as a commit, the tag is resolved by the host: an annotated
	// tag is an object of its own, and what is wanted is what it points at.
	var out struct {
		SHA string `json:"sha"`
	}
	err := g.getJSON(ctx, g.repo+"/commits/tags/"+escapePath(latest.TagName), &out)
	if err == nil && out.SHA == "" {
		err = errors.New("the Git host named no commit")
	}
	if errors.Is(err, ErrNotFound) {
		// Not ErrNotFound: there is a release.
		return Release{}, fmt.Errorf("the tag %q of the newest release was not found", latest.TagName)
	}
	if err != nil {
		return Release{}, fmt.Errorf("resolving the tag %q of the newest release: %w", latest.TagName, err)
	}
	return Release{Tag: latest.TagName, Commit: out.SHA}, nil
}

// CommitTime implements Source.
func (g *GitHub) CommitTime(ctx context.Context, sha string) (time.Time, error) {
	var out struct {
		Commit struct {
			Committer struct {
				Date time.Time `json:"date"`
			} `json:"committer"`
		} `json:"commit"`
	}
	if err := g.getJSON(ctx, g.repo+"/commits/"+url.PathEscape(sha), &out); err != nil {
		return time.Time{}, err
	}
	return out.Commit.Committer.Date, nil
}

// maxComparedFiles is the most files GitHub lists in one comparison.
const maxComparedFiles = 300

// Compare implements Source.
func (g *GitHub) Compare(ctx context.Context, base, head string) (Comparison, error) {
	// The page size is for the commits; the files all come with the first page.
	body, _, err := g.get(ctx, fmt.Sprintf("%s/compare/%s...%s?per_page=1", g.repo, url.PathEscape(base), url.PathEscape(head)), "")
	if err != nil {
		return Comparison{}, err
	}
	if len(body) >= maxResponseBytes {
		return Comparison{Partial: true}, nil // cut off: the answer carries the changes themselves
	}
	var answer struct {
		Status string `json:"status"`
		Files  []struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return Comparison{}, fmt.Errorf("decoding the comparison of %s and %s: %w", base, head, err)
	}
	out := Comparison{Partial: len(answer.Files) >= maxComparedFiles, Follows: answer.Status == "ahead" || answer.Status == "identical"}
	for _, file := range answer.Files {
		out.Files = append(out.Files, file.Filename)
		if file.PreviousFilename != "" {
			out.Files = append(out.Files, file.PreviousFilename)
		}
	}
	return out, nil
}

// ReadFile implements Source.
func (g *GitHub) ReadFile(ctx context.Context, ref, path string) ([]byte, error) {
	body, _, err := g.get(ctx, g.repo+"/contents/"+escapePath(path)+"?ref="+url.QueryEscape(ref), "application/vnd.github.raw+json")
	return body, err
}

type ghComment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"user"`
}

// whoami says which account comments of this token come from.
func (g *GitHub) whoami(ctx context.Context) (identity, error) {
	g.mu.Lock()
	self := g.self
	g.mu.Unlock()
	if self != nil {
		return *self, nil
	}
	var user struct {
		ID int64 `json:"id"`
	}
	err := g.getJSON(ctx, "/user", &user)
	var refused *HTTPError
	switch {
	case err == nil && user.ID != 0:
		self = &identity{id: user.ID}
	case err == nil || errors.Is(err, ErrNotFound) || errors.As(err, &refused) && refused.Status == http.StatusForbidden:
		self = &identity{app: true}
	default:
		return identity{}, err
	}
	g.mu.Lock()
	g.self = self
	g.mu.Unlock()
	return *self, nil
}

// wrote reports whether a comment is by this account. The marker alone says
// nothing: whoever can comment can copy it, and would go on owning, and
// editing, what looks like the operator's report.
func (i identity) wrote(c ghComment) bool {
	if i.app {
		return c.User.Type == "Bot"
	}
	return c.User.ID == i.id
}

// UpsertComment implements Source.
func (g *GitHub) UpsertComment(ctx context.Context, pullRequest int, marker, body string) error {
	g.mu.Lock()
	id, known := g.commentIDs[pullRequest]
	g.mu.Unlock()

	if known {
		err := g.send(ctx, http.MethodPatch, fmt.Sprintf("%s/issues/comments/%d", g.repo, id), map[string]string{"body": body}, nil)
		if err == nil || err != ErrNotFound {
			return err
		}
		// Someone deleted our comment; fall through and post a new one.
	} else {
		self, err := g.whoami(ctx)
		if err != nil {
			return err
		}
		var existing *ghComment
		err = g.getPages(ctx, fmt.Sprintf("%s/issues/%d/comments?per_page=100", g.repo, pullRequest), func(page []byte) error {
			var comments []ghComment
			if err := json.Unmarshal(page, &comments); err != nil {
				return fmt.Errorf("decoding comments: %w", err)
			}
			for i := range comments {
				if existing == nil && strings.Contains(comments[i].Body, marker) && self.wrote(comments[i]) {
					existing = &comments[i]
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if existing != nil {
			g.rememberComment(pullRequest, existing.ID)
			if existing.Body == body {
				return nil
			}
			return g.send(ctx, http.MethodPatch, fmt.Sprintf("%s/issues/comments/%d", g.repo, existing.ID), map[string]string{"body": body}, nil)
		}
	}
	var created ghComment
	if err := g.send(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", g.repo, pullRequest), map[string]string{"body": body}, &created); err != nil {
		return err
	}
	g.rememberComment(pullRequest, created.ID)
	return nil
}

func (g *GitHub) rememberComment(pullRequest int, id int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.commentIDs[pullRequest] = id
}

// SetCommitStatus implements Source.
func (g *GitHub) SetCommitStatus(ctx context.Context, sha, statusContext, state, description, targetURL string) error {
	if r := []rune(description); len(r) > statusDescription {
		description = string(r[:statusDescription-1]) + "…"
	}
	payload := map[string]string{"state": state, "context": statusContext, "description": description}
	if targetURL != "" {
		payload["target_url"] = targetURL
	}
	return g.send(ctx, http.MethodPost, g.repo+"/statuses/"+url.PathEscape(sha), payload, nil)
}

func (g *GitHub) getJSON(ctx context.Context, path string, into any) error {
	body, _, err := g.get(ctx, path, "")
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("decoding %s: %w", path, err)
	}
	return nil
}

// getPages calls each for every page of a listing.
func (g *GitHub) getPages(ctx context.Context, path string, each func(page []byte) error) error {
	for path != "" {
		body, next, err := g.get(ctx, path, "")
		if err != nil {
			return err
		}
		if err := each(body); err != nil {
			return err
		}
		path = next
	}
	return nil
}

// get fetches a path, answering from memory when the host says nothing
// changed. It returns the body and the path of the next page, if any.
func (g *GitHub) get(ctx context.Context, path, accept string) (body []byte, next string, err error) {
	g.mu.Lock()
	cached, haveCached := g.cache[path]
	g.mu.Unlock()

	header := http.Header{}
	if accept != "" {
		header.Set("Accept", accept)
	}
	if haveCached {
		header.Set("If-None-Match", cached.etag)
	}
	resp, body, err := g.do(ctx, http.MethodGet, path, nil, header)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode == http.StatusNotModified && haveCached {
		return cached.body, cached.next, nil
	}
	next = g.nextPage(resp.Header.Get("Link"))
	if etag := resp.Header.Get("ETag"); etag != "" {
		g.remember(path, cachedResponse{etag: etag, body: body, next: next})
	}
	return body, next, nil
}

// remember keeps an answer for the next time the host says "not modified".
// What is kept is bounded both in number and in bytes.
func (g *GitHub) remember(path string, answer cachedResponse) {
	size := len(path) + len(answer.etag) + len(answer.body) + len(answer.next)
	g.mu.Lock()
	defer g.mu.Unlock()
	if old, replaced := g.cache[path]; replaced {
		g.cachedBytes -= len(path) + len(old.etag) + len(old.body) + len(old.next)
		delete(g.cache, path)
	}
	if size > maxCachedBytes/4 {
		return // too large to be worth keeping; it is fetched again next time
	}
	if len(g.cache) >= maxCachedURLs || g.cachedBytes+size > maxCachedBytes {
		// Crude but bounded; the next poll refills what is still in use.
		clear(g.cache)
		g.cachedBytes = 0
	}
	g.cache[path] = answer
	g.cachedBytes += size
}

// cacheSize reports how many answers are remembered and how large they are.
func (g *GitHub) cacheSize() (entries, bytes int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.cache), g.cachedBytes
}

func (g *GitHub) send(ctx context.Context, method, path string, payload, into any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	header := http.Header{"Content-Type": {"application/json"}}
	_, body, err := g.do(ctx, method, path, data, header)
	if err != nil {
		return err
	}
	if into != nil {
		return json.Unmarshal(body, into)
	}
	return nil
}

// do sends one request. Anything but a 2xx or 304 answer is an error.
func (g *GitHub) do(ctx context.Context, method, path string, payload []byte, header http.Header) (*http.Response, []byte, error) {
	g.mu.Lock()
	wait := g.blockedUntil.Sub(g.now())
	g.mu.Unlock()
	if wait > 0 {
		return nil, nil, &RateLimitError{RetryAfter: wait}
	}

	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	req.Header = header
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/vnd.github+json")
	}
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "kubernetes-environments")
	if g.token != "" {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: %w", method, pathOnly(path), err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: reading the answer: %w", method, pathOnly(path), err)
	}

	switch {
	case resp.StatusCode < 300 || resp.StatusCode == http.StatusNotModified:
		return resp, body, nil
	case isRateLimit(resp):
		wait := g.rateWait(resp)
		g.mu.Lock()
		g.blockedUntil = g.now().Add(wait)
		g.mu.Unlock()
		return nil, nil, &RateLimitError{RetryAfter: wait}
	case resp.StatusCode == http.StatusNotFound:
		return nil, nil, ErrNotFound
	}
	var problem struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &problem)
	if problem.Message == "" {
		problem.Message = http.StatusText(resp.StatusCode)
	}
	return nil, nil, &HTTPError{Method: method, Path: pathOnly(path), Status: resp.StatusCode, Message: problem.Message}
}

func isRateLimit(resp *http.Response) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	return resp.StatusCode == http.StatusForbidden &&
		(resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0")
}

// rateWait reads how long the host wants us to stay quiet.
func (g *GitHub) rateWait(resp *http.Response) time.Duration {
	wait := defaultRateWait
	if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
		wait = time.Duration(seconds) * time.Second
	} else if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		wait = time.Unix(reset, 0).Sub(g.now())
	}
	return min(max(wait, time.Second), maxRateWait)
}

var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// nextPage extracts the next page from a Link header. Links that leave the
// configured host are ignored, so the token is never sent anywhere else.
func (g *GitHub) nextPage(link string) string {
	m := nextLink.FindStringSubmatch(link)
	if m == nil || !strings.HasPrefix(m[1], g.base+"/") {
		return ""
	}
	return strings.TrimPrefix(m[1], g.base)
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func pathOnly(p string) string {
	if i := strings.Index(p, "?"); i >= 0 {
		return p[:i]
	}
	return p
}

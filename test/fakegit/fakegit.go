// Package fakegit is a small in-memory Git host that speaks the part of the
// GitHub REST API the operator uses. Tests drive it through its Go methods
// or, when it runs as its own process, through the /_admin endpoints.
package fakegit

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"
)

// PullRequest describes a pull request to open or update.
type PullRequest struct {
	Number int `json:"number"`
	// Branch is the head branch name (informational).
	Branch string `json:"branch,omitempty"`
	// Files of the new head commit. Leave nil to keep the current head.
	Files  map[string]string `json:"files,omitempty"`
	Labels []string          `json:"labels,omitempty"`
	Fork   bool              `json:"fork,omitempty"`
	// Author is what the host says the author is to the repository:
	// OWNER (the default), MEMBER, COLLABORATOR, CONTRIBUTOR, NONE...
	Author string `json:"author,omitempty"`
	// Bot says a bot opened it.
	Bot bool `json:"bot,omitempty"`
	// Rebased puts the new head commit on top of the base branch instead of
	// on the previous head, as a force push does.
	Rebased bool `json:"rebased,omitempty"`
	// CommittedAt backdates the head commit; zero means now.
	CommittedAt time.Time `json:"committedAt,omitzero"`
}

// Release describes a release to make.
type Release struct {
	Tag string `json:"tag"`
	// Commit the tag points at. Empty: the newest commit of main.
	Commit     string `json:"commit,omitempty"`
	Draft      bool   `json:"draft,omitempty"`
	Prerelease bool   `json:"prerelease,omitempty"`
}

// Status is a commit status the operator posted.
type Status struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url,omitempty"`
}

// State is everything a test may want to look at.
type State struct {
	Branches map[string]string `json:"branches"`
	// OpenPulls maps number to head SHA.
	OpenPulls map[int]string `json:"openPulls"`
	// Comments maps pull request number to comment bodies.
	Comments map[int][]string `json:"comments"`
	// Statuses maps commit SHA to the statuses posted, oldest first.
	Statuses map[string][]Status `json:"statuses"`
}

// Latest returns the newest status with a context on a commit.
func (s State) Latest(sha, context string) (Status, bool) {
	list := s.Statuses[sha]
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].Context == context {
			return list[i], true
		}
	}
	return Status{}, false
}

type commit struct {
	files  map[string]string
	at     time.Time
	parent string
}

type pull struct {
	number int
	ref    string
	head   string
	base   string
	labels []string
	fork   bool
	bot    bool
	open   bool
	author string
	// hidden leaves an open pull request out of the list, as a list that is
	// read while it changes can.
	hidden bool
}

type comment struct {
	id   int64
	pr   int
	body string
	// user is the author's account: OperatorUser or PersonUser.
	user int64
}

// The accounts comments come from: the one the API is used as, and
// everybody else.
const (
	OperatorUser int64 = 1001
	PersonUser   int64 = 2002
)

func (c *comment) json() map[string]any {
	return map[string]any{"id": c.id, "body": c.body, "user": map[string]any{"id": c.user, "type": "User"}}
}

// release is a release and the tag it made.
type release struct {
	tag, sha          string
	draft, prerelease bool
}

type repo struct {
	branches map[string]string
	// releases are in the order they were made.
	releases []release
	commits  map[string]*commit
	pulls    map[int]*pull
	comments []*comment
	statuses map[string][]Status
}

// Server is the fake host. It is an http.Handler.
type Server struct {
	mu       sync.Mutex
	repos    map[string]*repo
	sequence int64
	// PageSize caps list pages, to exercise pagination. 0 means no cap.
	PageSize int

	brokenLookups bool
	brokenCommits map[string]bool
	rateLimited   int
	retryAfter    int
	requests      int
	notModified   int
	authorization string
	mux           *http.ServeMux
}

// New returns an empty host.
func New() *Server {
	s := &Server{repos: map[string]*repo{}}
	s.routes()
	return s
}

func (s *Server) repo(owner, name string) *repo {
	key := owner + "/" + name
	r := s.repos[key]
	if r == nil {
		r = &repo{branches: map[string]string{}, commits: map[string]*commit{}, pulls: map[int]*pull{}, statuses: map[string][]Status{}}
		s.repos[key] = r
	}
	return r
}

func (s *Server) newCommit(r *repo, parent string, files map[string]string, at time.Time) string {
	s.sequence++
	if at.IsZero() {
		at = time.Now()
	}
	data, _ := json.Marshal(files)
	sum := sha1.Sum(fmt.Appendf(data, "#%d", s.sequence))
	sha := hex.EncodeToString(sum[:])
	r.commits[sha] = &commit{files: files, at: at.UTC(), parent: parent}
	return sha
}

// Commit puts a new commit holding exactly files on a branch and returns its SHA.
func (s *Server) Commit(owner, name, branch string, files map[string]string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.repo(owner, name)
	sha := s.newCommit(r, r.branches[branch], files, time.Time{})
	r.branches[branch] = sha
	return sha
}

// SetBranch points a branch at a commit that is there already, such as the
// head of a pull request from it.
func (s *Server) SetBranch(owner, name, branch, sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repo(owner, name).branches[branch] = sha
}

// Release makes a release, tagging a commit, and returns that commit. A
// draft or a prerelease is there but is never the latest release.
func (s *Server) Release(owner, name string, rel Release) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.repo(owner, name)
	if rel.Commit == "" {
		rel.Commit = r.branches["main"]
	}
	r.releases = append(r.releases, release{tag: rel.Tag, sha: rel.Commit, draft: rel.Draft, prerelease: rel.Prerelease})
	return rel.Commit
}

// DeleteRelease deletes a release and its tag.
func (s *Server) DeleteRelease(owner, name, tag string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.repo(owner, name)
	r.releases = slices.DeleteFunc(r.releases, func(rel release) bool { return rel.tag == tag })
}

// OpenPullRequest opens a pull request against main, or updates an open one,
// and returns its head SHA.
func (s *Server) OpenPullRequest(owner, name string, pr PullRequest) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.repo(owner, name)
	p := r.pulls[pr.Number]
	if p == nil {
		p = &pull{number: pr.Number, base: "main", ref: fmt.Sprintf("pr-%d", pr.Number)}
		r.pulls[pr.Number] = p
	}
	p.open = true
	p.fork, p.bot = pr.Fork, pr.Bot
	p.labels = pr.Labels
	if pr.Author != "" {
		p.author = pr.Author
	}
	if pr.Branch != "" {
		p.ref = pr.Branch
	}
	if pr.Files != nil || p.head == "" {
		parent := p.head
		if parent == "" || pr.Rebased {
			parent = r.branches[p.base]
		}
		p.head = s.newCommit(r, parent, pr.Files, pr.CommittedAt)
	}
	return p.head
}

// compare lists the files head changes since it left base, and says whether
// head has all of base's history.
func (r *repo) compare(base, head string) (files []string, follows bool) {
	ancestors := map[string]bool{}
	for sha := base; sha != ""; sha = r.commits[sha].parent {
		ancestors[sha] = true
	}
	common := head
	for common != "" && !ancestors[common] {
		common = r.commits[common].parent
	}
	before, after := map[string]string{}, r.commits[head].files
	if common != "" {
		before = r.commits[common].files
	}
	for name, content := range after {
		if old, had := before[name]; !had || old != content {
			files = append(files, name)
		}
	}
	for name := range before {
		if _, has := after[name]; !has {
			files = append(files, name)
		}
	}
	sort.Strings(files)
	return files, common == base
}

// Merge puts the pull request's files on its base branch and closes it. It
// returns the new base commit.
func (s *Server) Merge(owner, name string, number int) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.repo(owner, name)
	p := r.pulls[number]
	if p == nil || !p.open {
		return "", fmt.Errorf("pull request %d is not open", number)
	}
	sha := s.newCommit(r, r.branches[p.base], r.commits[p.head].files, time.Time{})
	r.branches[p.base] = sha
	p.open = false
	return sha, nil
}

// Close closes a pull request without merging.
func (s *Server) Close(owner, name string, number int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.repo(owner, name).pulls[number]; p != nil {
		p.open = false
	}
}

// HideFromList leaves a pull request out of the list of open pull requests
// (or puts it back) without closing it: asking for it by number still says
// it is open.
func (s *Server) HideFromList(owner, name string, number int, hidden bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.repo(owner, name).pulls[number]; p != nil {
		p.hidden = hidden
	}
}

// BreakPullLookups makes asking for one pull request by number fail (or
// work again). The list keeps working.
func (s *Server) BreakPullLookups(broken bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.brokenLookups = broken
}

// BreakCommit makes reading files at one commit fail with a server error
// (or work again), as a Git host having trouble with one object does.
func (s *Server) BreakCommit(sha string, broken bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.brokenCommits == nil {
		s.brokenCommits = map[string]bool{}
	}
	s.brokenCommits[sha] = broken
}

// SetLabels replaces the labels of a pull request.
func (s *Server) SetLabels(owner, name string, number int, labels ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.repo(owner, name).pulls[number]; p != nil {
		p.labels = labels
	}
}

// State returns a snapshot of a repository.
func (s *Server) State(owner, name string) State {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.repo(owner, name)
	st := State{Branches: map[string]string{}, OpenPulls: map[int]string{}, Comments: map[int][]string{}, Statuses: map[string][]Status{}}
	for b, sha := range r.branches {
		st.Branches[b] = sha
	}
	for n, p := range r.pulls {
		if p.open {
			st.OpenPulls[n] = p.head
		}
	}
	for _, c := range r.comments {
		st.Comments[c.pr] = append(st.Comments[c.pr], c.body)
	}
	for sha, list := range r.statuses {
		st.Statuses[sha] = append([]Status(nil), list...)
	}
	return st
}

// AddComment posts a comment as if a person had written it.
func (s *Server) AddComment(owner, name string, number int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sequence++
	r := s.repo(owner, name)
	r.comments = append(r.comments, &comment{id: s.sequence, pr: number, body: body, user: PersonUser})
}

// RateLimit makes the next n API requests fail with a rate limit answer.
func (s *Server) RateLimit(n, retryAfterSeconds int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rateLimited, s.retryAfter = n, retryAfterSeconds
}

// Requests returns how many API requests arrived and how many of them were
// answered 304 Not Modified.
func (s *Server) Requests() (total, notModified int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests, s.notModified
}

// LastAuthorization returns the Authorization header of the last API request.
func (s *Server) LastAuthorization() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authorization
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func sortedPulls(r *repo) []*pull {
	var open []*pull
	for _, p := range r.pulls {
		if p.open && !p.hidden {
			open = append(open, p)
		}
	}
	// Newest first, as GitHub lists them.
	sort.Slice(open, func(i, j int) bool { return open[i].number > open[j].number })
	return open
}

func atoi(s string, fallback int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return fallback
}

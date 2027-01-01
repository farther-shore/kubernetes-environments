// Package source talks to the Git host a project's repository lives on.
package source

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// PullRequest is an open pull request.
type PullRequest struct {
	Number int
	// HeadSHA is the newest commit of the pull request.
	HeadSHA string
	// HeadRef is the branch the pull request comes from.
	HeadRef string
	Labels  []string
	// Fork is true when the pull request comes from another repository.
	Fork bool
	// Collaborator is true when the Git host says the author is an owner, a
	// member of its organisation or a collaborator of the repository.
	// Everyone else is a stranger to the repository.
	Collaborator bool
	// Bot is set when a bot opened the pull request.
	Bot bool
	// BaseRef is the branch it is to be merged into.
	BaseRef string
	// Open is false once the pull request was closed or merged.
	Open bool
}

// HasLabel reports whether the pull request carries a label.
func (p PullRequest) HasLabel(label string) bool {
	for _, l := range p.Labels {
		if l == label {
			return true
		}
	}
	return false
}

// Comparison is what one commit changes since it left another.
type Comparison struct {
	// Files are the changed files; a renamed one is there under both names.
	Files []string
	// Partial is set when the host did not list every changed file.
	Partial bool
	// Follows is set when head has all of base's history, so that Files is
	// the whole difference between the two.
	Follows bool
}

// Release is a published release of the repository.
type Release struct {
	// Tag is the release's tag, such as v1.2.0.
	Tag string
	// Commit is the commit the tag points at.
	Commit string
}

// Commit status states.
const (
	StatePending = "pending"
	StateSuccess = "success"
	StateFailure = "failure"
)

// Source is one repository on a Git host.
type Source interface {
	// ListPullRequests returns every open pull request.
	ListPullRequests(ctx context.Context) ([]PullRequest, error)
	// PullRequest asks about one pull request by number, open or not. It is
	// how the absence of a pull request from the list is confirmed before
	// anything is deleted for it. ErrNotFound when there is no such number.
	PullRequest(ctx context.Context, number int) (PullRequest, error)
	// BranchHead returns the newest commit of a branch.
	BranchHead(ctx context.Context, branch string) (string, error)
	// LatestRelease returns the newest published release: drafts and
	// prereleases do not count. ErrNotFound when there is none yet.
	LatestRelease(ctx context.Context) (Release, error)
	// CommitTime returns when a commit was made.
	CommitTime(ctx context.Context, sha string) (time.Time, error)
	// Compare returns what head (a commit) changes since it left base (a
	// commit or a branch). ErrNotFound when the host does not know one of them.
	Compare(ctx context.Context, base, head string) (Comparison, error)
	// ReadFile returns a file as of a commit, or ErrNotFound.
	ReadFile(ctx context.Context, ref, path string) ([]byte, error)
	// UpsertComment makes the pull request carry exactly one comment of this
	// account holding marker, with the given body (which must contain
	// marker). Comments of others are never touched, marker or not.
	UpsertComment(ctx context.Context, pullRequest int, marker, body string) error
	// SetCommitStatus reports a named check on a commit. url may be empty.
	SetCommitStatus(ctx context.Context, sha, context, state, description, url string) error
}

// ErrNotFound means the branch, commit or file does not exist.
var ErrNotFound = errors.New("not found")

// RateLimitError means the Git host asked us to slow down.
type RateLimitError struct {
	// RetryAfter is how long to wait before the next request.
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("the Git host is rate limiting requests; retrying in %s", e.RetryAfter.Round(time.Second))
}

// HTTPError is any other refusal from the Git host.
type HTTPError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Message)
}

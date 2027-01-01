package dbprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const defaultSupabaseURL = "https://api.supabase.com"

// SupabaseHealthyStatuses are the only statuses a Supabase branch may report
// and still count as usable. Supabase reports two kinds of status, and both
// must be on this list when present:
//
//   - ACTIVE_HEALTHY: the branch's own database project is up (the status in
//     the branch detail);
//   - FUNCTIONS_DEPLOYED: the branch finished its last set-up step, after its
//     migrations passed (the status in the branch list).
//
// Everything else (COMING_UP, MIGRATIONS_FAILED, INACTIVE, a status added
// later, ...) means "not ready".
var SupabaseHealthyStatuses = []string{"ACTIVE_HEALTHY", "FUNCTIONS_DEPLOYED"}

// supabaseStatusWords says in plain words what a not-healthy status means.
// The bool is true when a person probably has to step in.
var supabaseStatusWords = map[string]struct {
	words  string
	broken bool
}{
	"COMING_UP":          {"it is still starting", false},
	"CREATING_PROJECT":   {"it is still being created", false},
	"RUNNING_MIGRATIONS": {"its migrations are still running", false},
	"MIGRATIONS_PASSED":  {"its migrations passed and the last set-up step is still running", false},
	"RESTORING":          {"it is being restored", false},
	"RESTARTING":         {"it is restarting", false},
	"UPGRADING":          {"it is being upgraded", false},
	"RESIZING":           {"it is being resized", false},
	"UNKNOWN":            {"Supabase does not know its state yet", false},
	"ACTIVE_UNHEALTHY":   {"it is running but not healthy", false},
	"MIGRATIONS_FAILED":  {"its migrations failed", true},
	"FUNCTIONS_FAILED":   {"deploying its functions failed", true},
	"INIT_FAILED":        {"it failed to start", true},
	"RESTORE_FAILED":     {"restoring it failed", true},
	"PAUSE_FAILED":       {"pausing it failed", true},
	"INACTIVE":           {"it is paused", true},
	"PAUSING":            {"it is being paused", true},
	"GOING_DOWN":         {"it is shutting down", true},
	"REMOVED":            {"it was removed", true},
}

// SupabaseOptions configures a Supabase client.
type SupabaseOptions struct {
	// BaseURL of the Management API; defaults to https://api.supabase.com.
	BaseURL string
	// Token is the Supabase access token.
	Token string
	// HTTPClient defaults to a client with a request timeout.
	HTTPClient *http.Client
}

// Supabase is a client for the Supabase Management API (v1).
type Supabase struct{ client }

// NewSupabase returns a Supabase client.
func NewSupabase(opts SupabaseOptions) *Supabase {
	return &Supabase{client: newClient("Supabase", opts.BaseURL, defaultSupabaseURL, opts.Token, opts.HTTPClient)}
}

// SupabaseRequest names the branch one environment is bound to.
type SupabaseRequest struct {
	// ProjectRef is the ref of the main project the branches belong to.
	ProjectRef string
	// GitBranch finds the Supabase branch made for this Git branch.
	GitBranch string
	// PullRequest, when above zero, finds the Supabase branch made for this
	// pull request. A match on either is enough; the pull request wins.
	PullRequest int
	// Production is the Git branch production is deployed from. A branch
	// for it, or for the project's default branch, is never found by its
	// Git branch, and never created: Resolve answers ErrProduction.
	Production string
	// Asked, when set, is the Git branch the preview was opened from, where
	// GitBranch is a name derived from it (a fork's). The production check
	// is made on Asked, so a preview of a branch called like production's
	// is refused under whatever name its own branch would have.
	Asked string
	// Create makes Resolve create the branch (for GitBranch) when it is
	// missing. When false, Resolve waits for another system to create it.
	Create bool
	// Database is the database name for the connection string; defaults to
	// "postgres".
	Database string
}

type supabaseBranch struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ProjectRef string `json:"project_ref"`
	IsDefault  bool   `json:"is_default"`
	GitBranch  string `json:"git_branch"`
	PRNumber   int    `json:"pr_number"`
	Status     string `json:"status"`
}

// looseString reads a JSON string or number as text; the port has been seen
// documented as a number but is cheap to accept either way.
type looseString string

func (l *looseString) UnmarshalJSON(data []byte) error {
	text := strings.Trim(string(data), `"`)
	if text == "null" {
		text = ""
	}
	*l = looseString(text)
	return nil
}

type supabaseDetail struct {
	Ref       string      `json:"ref"`
	Status    string      `json:"status"`
	DBHost    string      `json:"db_host"`
	DBPort    looseString `json:"db_port"`
	DBUser    string      `json:"db_user"`
	DBPass    string      `json:"db_pass"`
	JWTSecret string      `json:"jwt_secret"`
}

// Resolve finds the branch made for the pull request or Git branch, creating
// it when asked to, and reads how to connect to it. A branch that is missing
// (and not ours to create) or not healthy yet is not an error: the Outcome
// says what is being waited for.
func (s *Supabase) Resolve(ctx context.Context, req SupabaseRequest) (Outcome, error) {
	switch {
	case req.ProjectRef == "":
		return Outcome{}, errors.New("a Supabase project ref is needed")
	case req.GitBranch == "" && req.PullRequest <= 0:
		return Outcome{}, errors.New("a Git branch or a pull request number is needed to find the Supabase branch")
	case req.Create && req.GitBranch == "":
		return Outcome{}, errors.New("a Git branch name is needed to create a Supabase branch")
	}
	what := fmt.Sprintf("git branch %q", req.GitBranch)
	if req.PullRequest > 0 {
		what = fmt.Sprintf("pull request #%d", req.PullRequest)
	}
	out := Outcome{}

	branch, err := s.findBranch(ctx, req)
	if err != nil {
		return out, err
	}
	if branch == nil {
		if !req.Create {
			return waiting(out, retryMissing, "waiting for Supabase branch for %s", what), nil
		}
		var created supabaseBranch
		payload := map[string]string{"branch_name": req.GitBranch, "git_branch": req.GitBranch}
		if err := s.do(ctx, http.MethodPost, "/v1/projects/"+url.PathEscape(req.ProjectRef)+"/branches", payload, &created); err != nil {
			out.Unsure = mayHaveDone(err)
			return out, err
		}
		out.Created = true
		if created.Name == "" {
			created.Name = req.GitBranch
		}
		branch = &created
	}
	out.BranchName, out.BranchID = branch.Name, branch.ID
	if branch.ID == "" {
		// Only possible right after creating, if the answer left the id out.
		return waiting(out, retrySoon, "waiting for Supabase to list the new branch for %s", what), nil
	}

	var detail supabaseDetail
	err = s.do(ctx, http.MethodGet, "/v1/branches/"+url.PathEscape(branch.ID), nil, &detail)
	if statusOf(err) == http.StatusNotFound {
		return waiting(out, retrySoon, "Supabase branch for %s is not available yet", what), nil
	}
	if err != nil {
		return out, err
	}
	// The detail carries the health of the branch's database, the list its
	// set-up progress. Both have to be healthy.
	for _, status := range []string{detail.Status, branch.Status} {
		if status == "" && detail.Status != "" {
			continue // the list may leave its status out; the detail may not
		}
		if !slices.Contains(SupabaseHealthyStatuses, status) {
			retryAfter, words := describeSupabaseStatus(status)
			return waiting(out, retryAfter, "Supabase branch for %s is not ready: %s", what, words), nil
		}
	}
	ref := detail.Ref
	if ref == "" {
		ref = branch.ProjectRef
	}
	port := string(detail.DBPort)
	if port == "" {
		port = "5432"
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil || detail.DBHost == "" || detail.DBUser == "" || detail.DBPass == "" || ref == "" {
		return waiting(out, retrySoon, "Supabase has not given out connection details for the branch for %s yet", what), nil
	}
	database := req.Database
	if database == "" {
		database = "postgres"
	}
	connection := url.URL{
		Scheme: "postgresql",
		User:   url.UserPassword(detail.DBUser, detail.DBPass),
		Host:   net.JoinHostPort(detail.DBHost, port),
		Path:   "/" + database,
	}
	out.Ready = true
	out.Values = map[string]string{
		ValueURL:         connection.String(),
		ValueSupabaseURL: "https://" + ref + ".supabase.co",
	}
	if detail.JWTSecret != "" {
		out.Values[ValueJWTSecret] = detail.JWTSecret
	}
	return out, nil
}

// DeleteBranch deletes a branch by id. A branch that is already gone counts
// as deleted.
func (s *Supabase) DeleteBranch(ctx context.Context, branchID string) error {
	if branchID == "" {
		return errors.New("a Supabase branch id is needed to delete a branch")
	}
	err := s.do(ctx, http.MethodDelete, "/v1/branches/"+url.PathEscape(branchID), nil, nil)
	if statusOf(err) == http.StatusNotFound {
		return nil
	}
	return err
}

// FindBranchID returns the id of the branch made for the pull request or
// Git branch, or "" when there is none.
func (s *Supabase) FindBranchID(ctx context.Context, req SupabaseRequest) (string, error) {
	branch, err := s.findBranch(ctx, req)
	if err != nil || branch == nil {
		return "", err
	}
	return branch.ID, nil
}

// findBranch returns the branch made for the pull request or, failing that,
// the Git branch. The project's own default branch never matches: asking
// for it is answered with ErrProduction.
func (s *Supabase) findBranch(ctx context.Context, req SupabaseRequest) (*supabaseBranch, error) {
	path := "/v1/projects/" + url.PathEscape(req.ProjectRef) + "/branches"
	var raw json.RawMessage
	if err := s.do(ctx, http.MethodGet, path, nil, &raw); err != nil {
		if statusOf(err) == http.StatusNotFound {
			return nil, &HTTPError{Method: http.MethodGet, Path: path, Status: http.StatusNotFound,
				Message: fmt.Sprintf("Supabase project %q was not found: check the project ref and that the access token may use it", req.ProjectRef)}
		}
		return nil, err
	}
	// The documented answer is a plain list; a list wrapped in an object is
	// accepted too.
	var branches []supabaseBranch
	if json.Unmarshal(raw, &branches) != nil {
		var wrapped struct {
			Branches []supabaseBranch `json:"branches"`
		}
		if json.Unmarshal(raw, &wrapped) != nil {
			return nil, fmt.Errorf("GET %s: the answer from Supabase was not the JSON we expected", path)
		}
		branches = wrapped.Branches
	}
	var byGitBranch *supabaseBranch
	asked := req.GitBranch
	if req.Asked != "" {
		asked = req.Asked
	}
	production := asked != "" && asked == req.Production
	for i := range branches {
		b := &branches[i]
		if b.IsDefault {
			production = production || asked != "" && (b.GitBranch == asked || b.Name == asked)
			continue
		}
		if req.PullRequest > 0 && b.PRNumber == req.PullRequest {
			return b, nil
		}
		// A branch that carries another pull request's number is that
		// pull request's, whatever its Git branch is called.
		if b.PRNumber > 0 && req.PullRequest > 0 && b.PRNumber != req.PullRequest {
			continue
		}
		if byGitBranch == nil && req.GitBranch != "" && b.GitBranch == req.GitBranch {
			byGitBranch = b
		}
	}
	if production {
		return nil, ErrProduction
	}
	return byGitBranch, nil
}

func describeSupabaseStatus(status string) (retryAfter time.Duration, words string) {
	if status == "" {
		return retrySoon, "Supabase did not report a status for it"
	}
	known, ok := supabaseStatusWords[status]
	if !ok {
		return retrySoon, fmt.Sprintf("its status is %s", safeWord(status))
	}
	retryAfter = retrySoon
	if known.broken {
		retryAfter = retryBroken
	}
	return retryAfter, fmt.Sprintf("%s (status %s)", known.words, status)
}

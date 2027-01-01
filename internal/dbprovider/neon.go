package dbprovider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	defaultNeonURL          = "https://console.neon.tech/api/v2"
	defaultPollInterval     = time.Second
	defaultOperationTimeout = 15 * time.Second
	maxBranchPages          = 100
)

// NeonOptions configures a Neon client.
type NeonOptions struct {
	// BaseURL of the API; defaults to https://console.neon.tech/api/v2.
	BaseURL string
	// Token is the Neon API key.
	Token string
	// HTTPClient defaults to a client with a request timeout.
	HTTPClient *http.Client
	// PollInterval is how often to ask whether Neon finished setting up a
	// branch this call created. Defaults to one second.
	PollInterval time.Duration
	// OperationTimeout is the longest one Resolve call waits for that.
	// Defaults to 15 seconds; a negative value means do not wait at all.
	// Running out of time is not an error: Resolve answers "not ready" and
	// the next call picks the branch up again.
	OperationTimeout time.Duration
}

// Neon is a client for the Neon API (v2).
type Neon struct {
	client
	pollInterval     time.Duration
	operationTimeout time.Duration
}

// NewNeon returns a Neon client.
func NewNeon(opts NeonOptions) *Neon {
	n := &Neon{
		client:           newClient("Neon", opts.BaseURL, defaultNeonURL, opts.Token, opts.HTTPClient),
		pollInterval:     opts.PollInterval,
		operationTimeout: opts.OperationTimeout,
	}
	if n.pollInterval <= 0 {
		n.pollInterval = defaultPollInterval
	}
	if n.operationTimeout == 0 {
		n.operationTimeout = defaultOperationTimeout
	}
	return n
}

// NeonRequest names the branch one environment is bound to.
type NeonRequest struct {
	ProjectID string
	// Database and Role are the database and role the connection strings
	// are for (Neon's database_name and role_name).
	Database string
	Role     string
	// Branch is the NAME of the branch to bind, e.g. "main" or
	// "preview/pr-12".
	Branch string
	// Create makes Resolve create the branch (from Parent) when it does not
	// exist. When false, Resolve waits for another system to create it.
	Create bool
	// Parent is the NAME of the branch to copy when creating; empty means
	// the project's default branch.
	Parent string
	// Pooled returns the pooled connection string as ValueURL.
	Pooled bool
	// Preview makes Resolve refuse, with ErrProduction, the project's
	// default branch.
	Preview bool
}

type neonBranch struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	CurrentState string `json:"current_state"`
	// Default marks the project's default branch; Primary is its old name.
	Default bool `json:"default"`
	Primary bool `json:"primary"`
}

type neonOperation struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	Status string `json:"status"`
}

// Resolve finds the branch, creating it when asked to, and reads its
// connection strings. A branch that is missing (and not ours to create) or
// not usable yet is not an error: the Outcome says what is being waited for.
//
// ValueDirectURL is always the direct connection string; ValueURL is the
// pooled one when req.Pooled is set, else the same direct one.
func (n *Neon) Resolve(ctx context.Context, req NeonRequest) (Outcome, error) {
	switch {
	case req.ProjectID == "":
		return Outcome{}, errors.New("a Neon project id is needed")
	case req.Branch == "":
		return Outcome{}, errors.New("a Neon branch name is needed")
	case req.Database == "" || req.Role == "":
		return Outcome{}, errors.New("a Neon database name and role name are needed")
	}
	out := Outcome{BranchName: req.Branch}

	branch, err := n.findBranch(ctx, req.ProjectID, req.Branch)
	if err != nil {
		return out, err
	}
	switch {
	case branch != nil && req.Preview && (branch.Default || branch.Primary):
		return Outcome{}, ErrProduction
	case branch == nil && !req.Create:
		return waiting(out, retryMissing, "waiting for Neon branch %q", req.Branch), nil
	case branch == nil:
		var done bool
		if out, done, err = n.createBranch(ctx, req, out); err != nil || !done {
			return out, err
		}
	default:
		out.BranchID = branch.ID
		if branch.CurrentState == "init" {
			return waiting(out, retrySoon, "Neon is still setting up branch %q", req.Branch), nil
		}
	}

	direct, ready, err := n.connectionURI(ctx, req, out.BranchID, false)
	if err != nil {
		return out, err
	}
	use := direct
	if ready && req.Pooled {
		use, ready, err = n.connectionURI(ctx, req, out.BranchID, true)
		if err != nil {
			return out, err
		}
	}
	if !ready {
		return waiting(out, retrySoon, "Neon branch %q is not ready yet: Neon has no connection string for database %q as role %q right now",
			req.Branch, req.Database, req.Role), nil
	}
	out.Ready = true
	out.Values = map[string]string{ValueURL: use, ValueDirectURL: direct}
	return out, nil
}

// DeleteBranch deletes a branch by id. A branch that is already gone counts
// as deleted.
func (n *Neon) DeleteBranch(ctx context.Context, projectID, branchID string) error {
	if projectID == "" || branchID == "" {
		return errors.New("a Neon project id and branch id are needed to delete a branch")
	}
	err := n.do(ctx, http.MethodDelete, "/projects/"+url.PathEscape(projectID)+"/branches/"+url.PathEscape(branchID), nil, nil)
	if statusOf(err) == http.StatusNotFound {
		return nil
	}
	return err
}

// FindBranchID returns the id of the branch with exactly this name, or ""
// when there is none. It is how a branch whose creation was never confirmed
// (the answer was lost) is found again to be deleted.
func (n *Neon) FindBranchID(ctx context.Context, projectID, name string) (string, error) {
	branch, err := n.findBranch(ctx, projectID, name)
	if err != nil || branch == nil {
		return "", err
	}
	return branch.ID, nil
}

// findBranch returns the branch with exactly this name, or nil. Neon's
// search also matches parts of names and ids, so every result is compared.
func (n *Neon) findBranch(ctx context.Context, projectID, name string) (*neonBranch, error) {
	base := "/projects/" + url.PathEscape(projectID) + "/branches?search=" + url.QueryEscape(name)
	cursor := ""
	for range maxBranchPages {
		path := base
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var page struct {
			Branches   []neonBranch `json:"branches"`
			Pagination struct {
				Next   string `json:"next"`
				Cursor string `json:"cursor"`
			} `json:"pagination"`
		}
		if err := n.do(ctx, http.MethodGet, path, nil, &page); err != nil {
			if statusOf(err) == http.StatusNotFound {
				return nil, &HTTPError{Method: http.MethodGet, Path: pathOnly(path), Status: http.StatusNotFound,
					Message: fmt.Sprintf("Neon project %q was not found: check the project id and that the API key may use it", projectID)}
			}
			return nil, err
		}
		for i := range page.Branches {
			if page.Branches[i].Name == name {
				return &page.Branches[i], nil
			}
		}
		next := page.Pagination.Next
		if next == "" {
			next = page.Pagination.Cursor
		}
		// Stop on the last page; an empty page or a repeated cursor also
		// means there is nothing more.
		if next == "" || next == cursor || len(page.Branches) == 0 {
			return nil, nil
		}
		cursor = next
	}
	return nil, nil
}

// createBranch creates the branch with a read-write endpoint and waits, for
// a bounded time, until Neon finished setting it up. done is false when the
// caller should stop and return out as is.
func (n *Neon) createBranch(ctx context.Context, req NeonRequest, out Outcome) (_ Outcome, done bool, err error) {
	spec := map[string]string{"name": req.Branch}
	if req.Parent != "" {
		parent, err := n.findBranch(ctx, req.ProjectID, req.Parent)
		if err != nil {
			return out, false, err
		}
		if parent == nil {
			return waiting(out, retryBroken, "cannot create Neon branch %q: its parent branch %q does not exist", req.Branch, req.Parent), false, nil
		}
		spec["parent_id"] = parent.ID
	}
	var created struct {
		Branch     neonBranch      `json:"branch"`
		Operations []neonOperation `json:"operations"`
	}
	payload := map[string]any{"branch": spec, "endpoints": []map[string]string{{"type": "read_write"}}}
	err = n.do(ctx, http.MethodPost, "/projects/"+url.PathEscape(req.ProjectID)+"/branches", payload, &created)
	switch statusOf(err) {
	case http.StatusConflict, http.StatusLocked:
		// Someone else is creating it right now, or the project is in the
		// middle of another change. The next look sorts out which.
		return waiting(out, retrySoon, "Neon is busy with another change; creating branch %q will be tried again", req.Branch), false, nil
	}
	if err != nil {
		out.Unsure = mayHaveDone(err)
		return out, false, err
	}
	out.Created = true
	out.BranchID = created.Branch.ID
	if out.BranchID == "" {
		return out, false, fmt.Errorf("Neon created branch %q but did not say what its id is", req.Branch)
	}

	finished, err := n.waitForOperations(ctx, req, created.Operations)
	if err != nil {
		return out, false, err
	}
	if !finished {
		return waiting(out, retrySoon, "waiting for Neon to finish setting up branch %q", req.Branch), false, nil
	}
	return out, true, nil
}

// waitForOperations polls until every operation finished. It returns false
// when the time allowed for one call ran out first.
func (n *Neon) waitForOperations(ctx context.Context, req NeonRequest, operations []neonOperation) (bool, error) {
	deadline := time.Now().Add(n.operationTimeout)
	for _, op := range operations {
		for {
			switch op.Status {
			case "finished", "skipped":
			case "failed", "error", "cancelling", "cancelled":
				return false, fmt.Errorf("Neon could not set up branch %q: its %q step ended as %q", req.Branch, safeWord(op.Action), safeWord(op.Status))
			default: // "scheduling", "running" or something newer: keep waiting
				if op.ID == "" || !time.Now().Add(n.pollInterval).Before(deadline) {
					return false, nil
				}
				timer := time.NewTimer(n.pollInterval)
				select {
				case <-ctx.Done():
					timer.Stop()
					return false, ctx.Err()
				case <-timer.C:
				}
				var answer struct {
					Operation neonOperation `json:"operation"`
				}
				path := "/projects/" + url.PathEscape(req.ProjectID) + "/operations/" + url.PathEscape(op.ID)
				if err := n.do(ctx, http.MethodGet, path, nil, &answer); err != nil {
					return false, err
				}
				op.Status = answer.Operation.Status
				if answer.Operation.Action != "" {
					op.Action = answer.Operation.Action
				}
				continue
			}
			break
		}
	}
	return true, nil
}

// connectionURI reads one connection string. ready is false when Neon says
// there is none to hand out yet (the endpoint is missing, starting or locked).
func (n *Neon) connectionURI(ctx context.Context, req NeonRequest, branchID string, pooled bool) (uri string, ready bool, err error) {
	query := url.Values{
		"branch_id":     {branchID},
		"database_name": {req.Database},
		"role_name":     {req.Role},
		"pooled":        {strconv.FormatBool(pooled)},
	}
	var answer struct {
		URI string `json:"uri"`
	}
	err = n.do(ctx, http.MethodGet, "/projects/"+url.PathEscape(req.ProjectID)+"/connection_uri?"+query.Encode(), nil, &answer)
	switch statusOf(err) {
	case http.StatusNotFound, http.StatusConflict, http.StatusLocked:
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return answer.URI, answer.URI != "", nil
}

// safeWord keeps a short provider-chosen word (a status, a step name) safe to
// show: letters, digits, "_" and "-" only.
func safeWord(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s) && len(out) < 40; i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return "unknown"
	}
	return string(out)
}

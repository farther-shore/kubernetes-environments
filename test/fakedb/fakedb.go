// Package fakedb is a small in-memory stand-in for the two database
// providers the operator talks to. It speaks the part of the Neon API (under
// /neon/api/v2) and of the Supabase Management API (under /supabase) that the
// operator uses. Tests drive it through its Go methods or, when it runs as
// its own process, through the /_admin endpoints.
package fakedb

import (
	"fmt"
	"net/http"
	"sort"
	"sync"
)

// Path prefixes the two APIs are served under. Point the clients at
// <server URL> + NeonPath and <server URL> + SupabasePath.
const (
	NeonPath     = "/neon/api/v2"
	SupabasePath = "/supabase"
)

// Options configures the fake.
type Options struct {
	// NeonToken and SupabaseToken are the bearer tokens each API expects.
	// Any other token is answered 401. Empty accepts every request.
	NeonToken     string `json:"neonToken"`
	SupabaseToken string `json:"supabaseToken"`
}

// NeonBranch is a branch of a Neon project.
type NeonBranch struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ParentID string `json:"parentID,omitempty"`
	Default  bool   `json:"default,omitempty"`
	// State is Neon's current_state: "ready", "init" or "archived".
	State string `json:"state"`
	// Locked makes connection strings unavailable (answered 423), as when
	// Neon is busy with the branch.
	Locked bool `json:"locked,omitempty"`
	// Password is the role password inside the branch's connection strings.
	Password string `json:"password"`
}

// SupabaseBranch is a branch of a Supabase project.
type SupabaseBranch struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	GitBranch string `json:"gitBranch,omitempty"`
	// PullRequest is 0 when the branch belongs to no pull request.
	PullRequest int  `json:"pullRequest,omitempty"`
	Default     bool `json:"default,omitempty"`
	// Ref is the project ref of the branch's own database.
	Ref    string `json:"ref"`
	Status string `json:"status"`
	// Password and JWTSecret are what the branch detail hands out.
	Password  string `json:"password"`
	JWTSecret string `json:"jwtSecret"`
}

// NeonProject is the state of one Neon project.
type NeonProject struct {
	Branches []NeonBranch `json:"branches"`
	// Created and Deleted are the ids of branches created and deleted
	// through the API (not through the Go methods or /_admin), oldest first.
	Created []string `json:"created"`
	Deleted []string `json:"deleted"`
}

// SupabaseProject is the state of one Supabase project.
type SupabaseProject struct {
	Branches []SupabaseBranch `json:"branches"`
	// Created and Deleted are the ids of branches created and deleted
	// through the API, oldest first.
	Created []string `json:"created"`
	Deleted []string `json:"deleted"`
}

// State is everything a test may want to look at.
type State struct {
	// Neon maps project id to project.
	Neon map[string]NeonProject `json:"neon"`
	// Supabase maps the main project's ref to project.
	Supabase map[string]SupabaseProject `json:"supabase"`
	// Requests counts API requests (not /_admin ones).
	Requests int `json:"requests"`
	// LastAuthorization is the Authorization header of the last API request.
	LastAuthorization string `json:"lastAuthorization"`
}

// NeonBranch returns a Neon branch by name.
func (s State) NeonBranch(project, name string) (NeonBranch, bool) {
	for _, b := range s.Neon[project].Branches {
		if b.Name == name {
			return b, true
		}
	}
	return NeonBranch{}, false
}

// SupabaseBranch returns a Supabase branch by id.
func (s State) SupabaseBranch(project, id string) (SupabaseBranch, bool) {
	for _, b := range s.Supabase[project].Branches {
		if b.ID == id {
			return b, true
		}
	}
	return SupabaseBranch{}, false
}

type neonBranch struct {
	NeonBranch
	order       int
	hasEndpoint bool
}

type neonOperation struct {
	id       string
	branchID string
	action   string
	// polls is how many more times the operation answers "running".
	polls int
	fails bool
}

type neonProject struct {
	branches   map[string]*neonBranch // by id
	operations []*neonOperation
	created    []string
	deleted    []string
}

type supabaseBranch struct {
	SupabaseBranch
	order int
	// polls is how many more detail reads answer COMING_UP before the
	// branch turns healthy on its own.
	polls int
}

type supabaseProject struct {
	branches map[string]*supabaseBranch // by id
	created  []string
	deleted  []string
}

// Server is the fake. It is an http.Handler.
type Server struct {
	mu       sync.Mutex
	options  Options
	neon     map[string]*neonProject
	supabase map[string]*supabaseProject
	sequence int

	pageSize          int
	loseCreateAnswers int
	operationPolls    int
	failOperations    bool
	supabasePolls     int

	rateLimited   int
	retryAfter    int
	requests      int
	authorization string
	mux           *http.ServeMux
}

// New returns an empty fake.
func New(options Options) *Server {
	s := &Server{options: options, neon: map[string]*neonProject{}, supabase: map[string]*supabaseProject{}}
	s.routes()
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// SetTokens changes the bearer tokens the two APIs expect.
func (s *Server) SetTokens(options Options) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.options = options
}

func (s *Server) next() int {
	s.sequence++
	return s.sequence
}

// ---- Neon ----

// AddNeonProject adds a Neon project with a default branch (named "main"
// when defaultBranch is empty) and returns that branch. Adding a project that
// exists returns its default branch unchanged.
func (s *Server) AddNeonProject(id, defaultBranch string) NeonBranch {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.neon[id]; p != nil {
		for _, b := range p.branches {
			if b.Default {
				return b.NeonBranch
			}
		}
	}
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	s.neon[id] = &neonProject{branches: map[string]*neonBranch{}}
	b := s.newNeonBranch(s.neon[id], defaultBranch, "")
	b.Default = true
	return b.NeonBranch
}

func (s *Server) newNeonBranch(p *neonProject, name, parentID string) *neonBranch {
	n := s.next()
	b := &neonBranch{order: n, hasEndpoint: true, NeonBranch: NeonBranch{
		ID: fmt.Sprintf("br-fake-%06d", n), Name: name, ParentID: parentID, State: "ready",
		Password: fmt.Sprintf("npg_FakePass%06d", n),
	}}
	p.branches[b.ID] = b
	return b
}

func (p *neonProject) byName(name string) *neonBranch {
	for _, b := range p.branches {
		if b.Name == name {
			return b
		}
	}
	return nil
}

func (p *neonProject) defaultBranch() *neonBranch {
	for _, b := range p.branches {
		if b.Default {
			return b
		}
	}
	return nil
}

// AddNeonBranch adds a branch as another system would: it is ready at once
// and is not recorded as created through the API. parent is a branch NAME;
// empty means the default branch.
func (s *Server) AddNeonBranch(project, name, parent string) (NeonBranch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.neon[project]
	if p == nil {
		return NeonBranch{}, fmt.Errorf("Neon project %q does not exist", project)
	}
	if p.byName(name) != nil {
		return NeonBranch{}, fmt.Errorf("Neon branch %q already exists", name)
	}
	parentBranch := p.defaultBranch()
	if parent != "" {
		parentBranch = p.byName(parent)
	}
	if parentBranch == nil {
		return NeonBranch{}, fmt.Errorf("Neon parent branch %q does not exist", parent)
	}
	return s.newNeonBranch(p, name, parentBranch.ID).NeonBranch, nil
}

// RemoveNeonBranch removes a branch by name as another system would: it is
// not recorded as deleted through the API.
func (s *Server) RemoveNeonBranch(project, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.neonBranch(project, name)
	if err != nil {
		return err
	}
	delete(s.neon[project].branches, b.ID)
	return nil
}

// SetNeonBranchState sets a branch's current_state ("ready", "init",
// "archived"; empty leaves it alone) and whether it is locked. A branch in
// "init" or locked hands out no connection strings.
func (s *Server) SetNeonBranchState(project, name, state string, locked bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.neonBranch(project, name)
	if err != nil {
		return err
	}
	if state != "" {
		b.State = state
	}
	b.Locked = locked
	return nil
}

func (s *Server) neonBranch(project, name string) (*neonBranch, error) {
	p := s.neon[project]
	if p == nil {
		return nil, fmt.Errorf("Neon project %q does not exist", project)
	}
	b := p.byName(name)
	if b == nil {
		return nil, fmt.Errorf("Neon branch %q does not exist", name)
	}
	return b, nil
}

// NeonSettings tunes how the fake Neon API behaves.
type NeonSettings struct {
	// OperationPolls is how many times each operation of a branch created
	// from now on answers "running" before "finished". Asking for the
	// branch's connection string while it is being set up is answered 423
	// and counts as one poll of each of its operations.
	OperationPolls int `json:"operationPolls"`
	// FailOperations makes those operations end as "failed" instead.
	FailOperations bool `json:"failOperations"`
	// PageSize caps the branch list pages, to exercise pagination. 0 means
	// everything on one page.
	PageSize int `json:"pageSize"`
	// LoseCreateAnswers makes the next so many requests to create a branch
	// create it and then answer 504: the branch exists, and whoever asked
	// for it was never told.
	LoseCreateAnswers int `json:"loseCreateAnswers"`
}

// SetNeonSettings replaces the Neon settings.
func (s *Server) SetNeonSettings(settings NeonSettings) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.operationPolls, s.failOperations, s.pageSize = settings.OperationPolls, settings.FailOperations, settings.PageSize
	s.loseCreateAnswers = settings.LoseCreateAnswers
}

// ---- Supabase ----

// AddSupabaseProject adds a Supabase project with its default branch and
// returns that branch. Adding a project that exists returns its default
// branch unchanged.
func (s *Server) AddSupabaseProject(ref string) SupabaseBranch {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.supabaseProject(ref).defaultBranch().SupabaseBranch
}

func (p *supabaseProject) defaultBranch() *supabaseBranch {
	for _, b := range p.branches {
		if b.Default {
			return b
		}
	}
	return nil
}

// supabaseProject returns a project, adding it when missing.
func (s *Server) supabaseProject(ref string) *supabaseProject {
	p := s.supabase[ref]
	if p == nil {
		p = &supabaseProject{branches: map[string]*supabaseBranch{}}
		s.supabase[ref] = p
		b := s.newSupabaseBranch(p, SupabaseBranch{Name: "main", GitBranch: "main", Ref: ref, Status: "ACTIVE_HEALTHY"})
		b.Default = true
	}
	return p
}

func (s *Server) newSupabaseBranch(p *supabaseProject, in SupabaseBranch) *supabaseBranch {
	n := s.next()
	in.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
	in.Default = false
	if in.Ref == "" {
		in.Ref = fmt.Sprintf("fakebranchref%06d", n)
	}
	if in.Name == "" {
		in.Name = in.GitBranch
	}
	if in.Status == "" {
		in.Status = "ACTIVE_HEALTHY"
	}
	if in.Password == "" {
		in.Password = fmt.Sprintf("sb Fake/Pass@%06d", n) // needs escaping in a URL, on purpose
	}
	if in.JWTSecret == "" {
		in.JWTSecret = fmt.Sprintf("fake-jwt-secret-%06d", n)
	}
	b := &supabaseBranch{SupabaseBranch: in, order: n}
	p.branches[b.ID] = b
	return b
}

// AddSupabaseBranch adds a branch as Supabase's own Git integration would:
// it is not recorded as created through the API. The project is added when
// missing. Name defaults to the Git branch, Status to ACTIVE_HEALTHY, and the
// id, ref, password and JWT secret are made up when empty.
func (s *Server) AddSupabaseBranch(project string, branch SupabaseBranch) SupabaseBranch {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newSupabaseBranch(s.supabaseProject(project), branch).SupabaseBranch
}

// SupabaseUpdate changes a Supabase branch; empty fields are left alone.
type SupabaseUpdate struct {
	Status    string `json:"status,omitempty"`
	Password  string `json:"password,omitempty"`
	JWTSecret string `json:"jwtSecret,omitempty"`
}

// UpdateSupabaseBranch changes a branch's status, password or JWT secret.
func (s *Server) UpdateSupabaseBranch(id string, update SupabaseUpdate) (SupabaseBranch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, b := s.findSupabaseBranch(id)
	if b == nil {
		return SupabaseBranch{}, fmt.Errorf("Supabase branch %q does not exist", id)
	}
	if update.Status != "" {
		b.Status = update.Status
		b.polls = 0
	}
	if update.Password != "" {
		b.Password = update.Password
	}
	if update.JWTSecret != "" {
		b.JWTSecret = update.JWTSecret
	}
	return b.SupabaseBranch, nil
}

// RemoveSupabaseBranch removes a branch by id as another system would: it is
// not recorded as deleted through the API.
func (s *Server) RemoveSupabaseBranch(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, b := s.findSupabaseBranch(id)
	if b == nil {
		return fmt.Errorf("Supabase branch %q does not exist", id)
	}
	delete(p.branches, b.ID)
	return nil
}

// findSupabaseBranch finds a branch by its id or by its own project ref.
func (s *Server) findSupabaseBranch(idOrRef string) (*supabaseProject, *supabaseBranch) {
	for _, p := range s.supabase {
		for _, b := range p.branches {
			if b.ID == idOrRef || b.Ref == idOrRef {
				return p, b
			}
		}
	}
	return nil, nil
}

// SupabaseSettings tunes how the fake Supabase API behaves.
type SupabaseSettings struct {
	// PollsUntilHealthy is how many times the detail of a branch created
	// through the API from now on answers COMING_UP before it turns
	// ACTIVE_HEALTHY on its own. 0 means healthy at once.
	PollsUntilHealthy int `json:"pollsUntilHealthy"`
}

// SetSupabaseSettings replaces the Supabase settings.
func (s *Server) SetSupabaseSettings(settings SupabaseSettings) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.supabasePolls = settings.PollsUntilHealthy
}

// ---- Controls ----

// RateLimit makes the next n API requests (to either provider) fail with
// 429 and a Retry-After header.
func (s *Server) RateLimit(n, retryAfterSeconds int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rateLimited, s.retryAfter = n, retryAfterSeconds
}

// Requests returns how many API requests arrived.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// LastAuthorization returns the Authorization header of the last API request.
func (s *Server) LastAuthorization() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authorization
}

// State returns a snapshot of everything.
func (s *Server) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := State{Neon: map[string]NeonProject{}, Supabase: map[string]SupabaseProject{},
		Requests: s.requests, LastAuthorization: s.authorization}
	for id, p := range s.neon {
		out := NeonProject{Branches: []NeonBranch{}, Created: append([]string{}, p.created...), Deleted: append([]string{}, p.deleted...)}
		for _, b := range sortedNeon(p) {
			out.Branches = append(out.Branches, b.NeonBranch)
		}
		st.Neon[id] = out
	}
	for ref, p := range s.supabase {
		out := SupabaseProject{Branches: []SupabaseBranch{}, Created: append([]string{}, p.created...), Deleted: append([]string{}, p.deleted...)}
		for _, b := range sortedSupabase(p) {
			out.Branches = append(out.Branches, b.SupabaseBranch)
		}
		st.Supabase[ref] = out
	}
	return st
}

func sortedNeon(p *neonProject) []*neonBranch {
	list := make([]*neonBranch, 0, len(p.branches))
	for _, b := range p.branches {
		list = append(list, b)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].order < list[j].order })
	return list
}

func sortedSupabase(p *supabaseProject) []*supabaseBranch {
	list := make([]*supabaseBranch, 0, len(p.branches))
	for _, b := range p.branches {
		list = append(list, b)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].order < list[j].order })
	return list
}

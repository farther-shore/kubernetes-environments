package fakedb

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (s *Server) routes() {
	s.mux = http.NewServeMux()
	// api registers a provider endpoint: it counts the request, applies the
	// rate limit control and checks the bearer token before answering.
	api := func(prefix string, token func() string, pattern string, h func(req *http.Request) (int, any)) {
		method, path, _ := strings.Cut(pattern, " ")
		s.mux.HandleFunc(method+" "+prefix+path, func(w http.ResponseWriter, req *http.Request) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.requests++
			s.authorization = req.Header.Get("Authorization")
			if s.rateLimited > 0 {
				s.rateLimited--
				w.Header().Set("Retry-After", strconv.Itoa(s.retryAfter))
				writeJSON(w, http.StatusTooManyRequests, map[string]string{"message": "Too many requests, slow down."})
				return
			}
			if want := token(); want != "" && s.authorization != "Bearer "+want {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "The token is not valid."})
				return
			}
			status, body := h(req)
			writeJSON(w, status, body)
		})
	}
	neon := func(pattern string, h func(p *neonProject, req *http.Request) (int, any)) {
		api(NeonPath, func() string { return s.options.NeonToken }, pattern, func(req *http.Request) (int, any) {
			p := s.neon[req.PathValue("project")]
			if p == nil {
				return notFound("project not found")
			}
			return h(p, req)
		})
	}
	supabase := func(pattern string, h func(req *http.Request) (int, any)) {
		api(SupabasePath, func() string { return s.options.SupabaseToken }, pattern, h)
	}

	neon("GET /projects/{project}/branches", func(p *neonProject, req *http.Request) (int, any) {
		q := req.URL.Query()
		search := q.Get("search")
		matches := []any{}
		for _, b := range sortedNeon(p) {
			if search == "" || strings.Contains(b.Name, search) || strings.Contains(b.ID, search) {
				matches = append(matches, neonBranchJSON(req.PathValue("project"), b))
			}
		}
		size := atoi(q.Get("limit"), len(matches))
		if s.pageSize > 0 && (size > s.pageSize || q.Get("limit") == "") {
			size = s.pageSize
		}
		start := min(atoi(q.Get("cursor"), 0), len(matches))
		end := min(start+max(size, 1), len(matches))
		out := map[string]any{"branches": matches[start:end]}
		if end < len(matches) {
			out["pagination"] = map[string]string{"next": strconv.Itoa(end)}
		}
		return http.StatusOK, out
	})
	neon("POST /projects/{project}/branches", func(p *neonProject, req *http.Request) (int, any) {
		var in struct {
			Branch struct {
				Name     string `json:"name"`
				ParentID string `json:"parent_id"`
			} `json:"branch"`
			Endpoints []struct {
				Type string `json:"type"`
			} `json:"endpoints"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			return http.StatusBadRequest, map[string]string{"code": "", "message": err.Error()}
		}
		if in.Branch.Name == "" {
			in.Branch.Name = fmt.Sprintf("br-unnamed-%d", s.sequence+1)
		}
		if p.byName(in.Branch.Name) != nil {
			return http.StatusConflict, map[string]string{"code": "BRANCH_ALREADY_EXISTS", "message": "branch with the provided name already exists"}
		}
		parent := p.defaultBranch()
		if in.Branch.ParentID != "" {
			parent = p.branches[in.Branch.ParentID]
		}
		if parent == nil {
			return notFound("parent branch not found")
		}
		b := s.newNeonBranch(p, in.Branch.Name, parent.ID)
		b.hasEndpoint = false
		p.created = append(p.created, b.ID)
		actions := []string{"create_branch"}
		endpoints := []any{}
		for _, e := range in.Endpoints {
			if e.Type == "read_write" && !b.hasEndpoint {
				b.hasEndpoint = true
				actions = append(actions, "start_compute")
				endpoints = append(endpoints, map[string]any{"id": "ep-" + b.ID, "type": "read_write", "branch_id": b.ID, "host": neonHost(b, false)})
			}
		}
		operations := []any{}
		for _, action := range actions {
			op := &neonOperation{id: fmt.Sprintf("op-fake-%06d", s.next()), branchID: b.ID, action: action, polls: s.operationPolls, fails: s.failOperations}
			p.operations = append(p.operations, op)
			operations = append(operations, neonOperationJSON(req.PathValue("project"), op))
		}
		branch := neonBranchJSON(req.PathValue("project"), b)
		// Like the real API, a branch that was only just asked for says "init".
		branch["current_state"], branch["pending_state"] = "init", "ready"
		if s.loseCreateAnswers > 0 {
			s.loseCreateAnswers--
			return http.StatusGatewayTimeout, map[string]string{"code": "", "message": "the request took too long"}
		}
		return http.StatusCreated, map[string]any{"branch": branch, "endpoints": endpoints, "operations": operations}
	})
	neon("DELETE /projects/{project}/branches/{branch}", func(p *neonProject, req *http.Request) (int, any) {
		b := p.branches[req.PathValue("branch")]
		if b == nil {
			return notFound("branch not found")
		}
		if b.Default {
			return http.StatusUnprocessableEntity, map[string]string{"code": "", "message": "cannot delete the default branch"}
		}
		delete(p.branches, b.ID)
		p.deleted = append(p.deleted, b.ID)
		return http.StatusOK, map[string]any{"branch": neonBranchJSON(req.PathValue("project"), b), "operations": []any{}}
	})
	neon("GET /projects/{project}/operations/{operation}", func(p *neonProject, req *http.Request) (int, any) {
		for _, op := range p.operations {
			if op.id == req.PathValue("operation") {
				out := neonOperationJSON(req.PathValue("project"), op)
				if op.polls > 0 {
					op.polls--
				}
				return http.StatusOK, map[string]any{"operation": out}
			}
		}
		return notFound("operation not found")
	})
	neon("GET /projects/{project}/connection_uri", func(p *neonProject, req *http.Request) (int, any) {
		q := req.URL.Query()
		if q.Get("database_name") == "" || q.Get("role_name") == "" {
			return http.StatusBadRequest, map[string]string{"code": "", "message": "database_name and role_name are required"}
		}
		b := p.defaultBranch()
		if id := q.Get("branch_id"); id != "" {
			b = p.branches[id]
		}
		if b == nil {
			return notFound("branch not found")
		}
		if !b.hasEndpoint {
			return notFound("read-write endpoint not found")
		}
		busy := b.Locked || b.State == "init"
		for _, op := range p.operations {
			if op.branchID == b.ID && op.polls > 0 {
				op.polls--
				busy = true
			}
		}
		if busy {
			return http.StatusLocked, map[string]string{"code": "", "message": "project already has running conflicting operations, scheduling of new ones is prohibited"}
		}
		uri := url.URL{
			Scheme:   "postgresql",
			User:     url.UserPassword(q.Get("role_name"), b.Password),
			Host:     neonHost(b, q.Get("pooled") == "true"),
			Path:     "/" + q.Get("database_name"),
			RawQuery: "sslmode=require",
		}
		return http.StatusOK, map[string]string{"uri": uri.String()}
	})

	supabase("GET /v1/projects/{ref}/branches", func(req *http.Request) (int, any) {
		p := s.supabase[req.PathValue("ref")]
		if p == nil {
			return notFound("Project not found")
		}
		list := []any{}
		for _, b := range sortedSupabase(p) {
			list = append(list, supabaseBranchJSON(req.PathValue("ref"), b))
		}
		return http.StatusOK, list
	})
	supabase("POST /v1/projects/{ref}/branches", func(req *http.Request) (int, any) {
		p := s.supabase[req.PathValue("ref")]
		if p == nil {
			return notFound("Project not found")
		}
		var in struct {
			BranchName string `json:"branch_name"`
			GitBranch  string `json:"git_branch"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			return http.StatusBadRequest, map[string]string{"message": err.Error()}
		}
		if in.BranchName == "" {
			return http.StatusBadRequest, map[string]string{"message": "branch_name is required"}
		}
		for _, b := range p.branches {
			if b.Name == in.BranchName {
				return http.StatusBadRequest, map[string]string{"message": "A branch with this name already exists"}
			}
		}
		b := s.newSupabaseBranch(p, SupabaseBranch{Name: in.BranchName, GitBranch: in.GitBranch})
		if s.supabasePolls > 0 {
			b.Status, b.polls = "COMING_UP", s.supabasePolls
		}
		p.created = append(p.created, b.ID)
		return http.StatusCreated, supabaseBranchJSON(req.PathValue("ref"), b)
	})
	supabase("GET /v1/branches/{branch}", func(req *http.Request) (int, any) {
		_, b := s.findSupabaseBranch(req.PathValue("branch"))
		if b == nil {
			return notFound("Branch not found")
		}
		out := map[string]any{
			"ref":              b.Ref,
			"postgres_version": "17.4.1.074",
			"postgres_engine":  "17",
			"release_channel":  "ga",
			"status":           b.Status,
			"db_host":          "db." + b.Ref + ".supabase.co",
			"db_port":          5432,
			"db_user":          "postgres",
			"db_pass":          b.Password,
			"jwt_secret":       b.JWTSecret,
		}
		if b.polls > 0 {
			if b.polls--; b.polls == 0 {
				b.Status = "ACTIVE_HEALTHY"
			}
		}
		return http.StatusOK, out
	})
	supabase("DELETE /v1/branches/{branch}", func(req *http.Request) (int, any) {
		p, b := s.findSupabaseBranch(req.PathValue("branch"))
		if b == nil {
			return notFound("Branch not found")
		}
		if b.Default {
			return http.StatusBadRequest, map[string]string{"message": "The default branch cannot be deleted"}
		}
		delete(p.branches, b.ID)
		p.deleted = append(p.deleted, b.ID)
		return http.StatusOK, map[string]string{"message": "ok"}
	})

	s.adminRoutes()
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
}

// adminRoutes registers the test controls, used when the fake runs as its
// own process. Each mirrors one Go method.
func (s *Server) adminRoutes() {
	admin := func(pattern string, h func(req *http.Request) (any, error)) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, req *http.Request) {
			out, err := h(req)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, out)
		})
	}
	read := func(req *http.Request, into any) error {
		if req.ContentLength == 0 {
			return nil
		}
		return json.NewDecoder(req.Body).Decode(into)
	}
	done := map[string]string{}

	admin("GET /_admin/state", func(*http.Request) (any, error) { return s.State(), nil })
	admin("POST /_admin/tokens", func(req *http.Request) (any, error) {
		var in Options
		if err := read(req, &in); err != nil {
			return nil, err
		}
		s.SetTokens(in)
		return done, nil
	})
	admin("POST /_admin/rate-limit", func(req *http.Request) (any, error) {
		var in struct {
			Requests          int `json:"requests"`
			RetryAfterSeconds int `json:"retryAfterSeconds"`
		}
		if err := read(req, &in); err != nil {
			return nil, err
		}
		s.RateLimit(in.Requests, in.RetryAfterSeconds)
		return done, nil
	})

	admin("POST /_admin/neon/settings", func(req *http.Request) (any, error) {
		var in NeonSettings
		if err := read(req, &in); err != nil {
			return nil, err
		}
		s.SetNeonSettings(in)
		return done, nil
	})
	admin("POST /_admin/neon/projects", func(req *http.Request) (any, error) {
		var in struct {
			ID            string `json:"id"`
			DefaultBranch string `json:"defaultBranch"`
		}
		if err := read(req, &in); err != nil {
			return nil, err
		}
		if in.ID == "" {
			return nil, fmt.Errorf("id is needed")
		}
		return s.AddNeonProject(in.ID, in.DefaultBranch), nil
	})
	// Branch names may hold "/", so they travel in the body, not the path.
	type neonBranchInput struct {
		Name   string `json:"name"`
		Parent string `json:"parent"`
		State  string `json:"state"`
		Locked bool   `json:"locked"`
	}
	admin("POST /_admin/neon/projects/{project}/branches", func(req *http.Request) (any, error) {
		var in neonBranchInput
		if err := read(req, &in); err != nil {
			return nil, err
		}
		return s.AddNeonBranch(req.PathValue("project"), in.Name, in.Parent)
	})
	admin("POST /_admin/neon/projects/{project}/branches/remove", func(req *http.Request) (any, error) {
		var in neonBranchInput
		if err := read(req, &in); err != nil {
			return nil, err
		}
		return done, s.RemoveNeonBranch(req.PathValue("project"), in.Name)
	})
	admin("POST /_admin/neon/projects/{project}/branches/state", func(req *http.Request) (any, error) {
		var in neonBranchInput
		if err := read(req, &in); err != nil {
			return nil, err
		}
		return done, s.SetNeonBranchState(req.PathValue("project"), in.Name, in.State, in.Locked)
	})

	admin("POST /_admin/supabase/settings", func(req *http.Request) (any, error) {
		var in SupabaseSettings
		if err := read(req, &in); err != nil {
			return nil, err
		}
		s.SetSupabaseSettings(in)
		return done, nil
	})
	admin("POST /_admin/supabase/projects", func(req *http.Request) (any, error) {
		var in struct {
			Ref string `json:"ref"`
		}
		if err := read(req, &in); err != nil {
			return nil, err
		}
		if in.Ref == "" {
			return nil, fmt.Errorf("ref is needed")
		}
		return s.AddSupabaseProject(in.Ref), nil
	})
	admin("POST /_admin/supabase/projects/{ref}/branches", func(req *http.Request) (any, error) {
		var in SupabaseBranch
		if err := read(req, &in); err != nil {
			return nil, err
		}
		return s.AddSupabaseBranch(req.PathValue("ref"), in), nil
	})
	admin("POST /_admin/supabase/branches/{id}", func(req *http.Request) (any, error) {
		var in SupabaseUpdate
		if err := read(req, &in); err != nil {
			return nil, err
		}
		return s.UpdateSupabaseBranch(req.PathValue("id"), in)
	})
	admin("DELETE /_admin/supabase/branches/{id}", func(req *http.Request) (any, error) {
		return done, s.RemoveSupabaseBranch(req.PathValue("id"))
	})
}

var started = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func neonBranchJSON(project string, b *neonBranch) map[string]any {
	out := map[string]any{
		"id":            b.ID,
		"project_id":    project,
		"name":          b.Name,
		"current_state": b.State,
		"default":       b.Default,
		"primary":       b.Default,
		"protected":     false,
		"created_at":    started,
		"updated_at":    started,
	}
	if b.ParentID != "" {
		out["parent_id"] = b.ParentID
	}
	return out
}

func neonOperationJSON(project string, op *neonOperation) map[string]any {
	status := "finished"
	switch {
	case op.polls > 0:
		status = "running"
	case op.fails:
		status = "failed"
	}
	return map[string]any{"id": op.id, "project_id": project, "branch_id": op.branchID, "action": op.action, "status": status}
}

// neonHost embeds the branch id so a test can tell which branch a connection
// string belongs to. The pooled host has "-pooler" in it, as at Neon.
func neonHost(b *neonBranch, pooled bool) string {
	host := "ep-" + b.ID
	if pooled {
		host += "-pooler"
	}
	return host + ".fake.neon.test"
}

func supabaseBranchJSON(parentRef string, b *supabaseBranch) map[string]any {
	out := map[string]any{
		"id":                 b.ID,
		"name":               b.Name,
		"project_ref":        b.Ref,
		"parent_project_ref": parentRef,
		"is_default":         b.Default,
		"persistent":         b.Default,
		"status":             b.Status,
		"created_at":         started,
		"updated_at":         started,
	}
	if b.GitBranch != "" {
		out["git_branch"] = b.GitBranch
	}
	if b.PullRequest > 0 {
		out["pr_number"] = b.PullRequest
	}
	return out
}

func notFound(message string) (int, any) {
	return http.StatusNotFound, map[string]string{"code": "", "message": message}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func atoi(s string, fallback int) int {
	if n, err := strconv.Atoi(s); err == nil && n >= 0 {
		return n
	}
	return fallback
}

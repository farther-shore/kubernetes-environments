package fakegit

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

func (s *Server) routes() {
	s.mux = http.NewServeMux()
	api := func(pattern string, h func(r *repo, req *http.Request) (int, any)) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, req *http.Request) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.requests++
			s.authorization = req.Header.Get("Authorization")
			if s.rateLimited > 0 {
				s.rateLimited--
				w.Header().Set("Retry-After", strconv.Itoa(s.retryAfter))
				writeJSON(w, http.StatusForbidden, map[string]string{"message": "You have exceeded a secondary rate limit."})
				return
			}
			status, body := h(s.repo(req.PathValue("owner"), req.PathValue("repo")), req)
			if page, ok := body.(page); ok {
				if page.next != "" {
					w.Header().Set("Link", fmt.Sprintf(`<http://%s%s>; rel="next"`, req.Host, page.next))
				}
				body = page.items
			}
			if status != http.StatusOK || req.Method != http.MethodGet {
				writeJSON(w, status, body)
				return
			}
			data := encode(body)
			sum := sha1.Sum(append(data, w.Header().Get("Link")...))
			etag := `"` + hex.EncodeToString(sum[:8]) + `"`
			w.Header().Set("ETag", etag)
			if req.Header.Get("If-None-Match") == etag {
				s.notModified++
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(data)
		})
	}

	pullJSON := func(p *pull, req *http.Request) map[string]any {
		headRepo := req.PathValue("owner") + "/" + req.PathValue("repo")
		if p.fork {
			headRepo = "someone-else/" + req.PathValue("repo")
		}
		labels := []map[string]string{}
		for _, l := range p.labels {
			labels = append(labels, map[string]string{"name": l})
		}
		state, author, user := "closed", p.author, "User"
		if p.bot {
			user = "Bot"
		}
		if p.open {
			state = "open"
		}
		if author == "" {
			author = "OWNER"
		}
		return map[string]any{
			"number": p.number, "state": state, "author_association": author, "user": map[string]string{"type": user},
			"head":   map[string]any{"sha": p.head, "ref": p.ref, "repo": map[string]string{"full_name": headRepo}},
			"base":   map[string]any{"ref": p.base, "repo": map[string]string{"full_name": req.PathValue("owner") + "/" + req.PathValue("repo")}},
			"labels": labels,
		}
	}
	api("GET /repos/{owner}/{repo}/pulls", func(r *repo, req *http.Request) (int, any) {
		var items []any
		for _, p := range sortedPulls(r) {
			items = append(items, pullJSON(p, req))
		}
		return http.StatusOK, s.paginate(req, items)
	})
	api("GET /repos/{owner}/{repo}/pulls/{number}", func(r *repo, req *http.Request) (int, any) {
		if s.brokenLookups {
			return http.StatusBadGateway, map[string]string{"message": "Server Error"}
		}
		p := r.pulls[atoi(req.PathValue("number"), 0)]
		if p == nil {
			return notFound()
		}
		return http.StatusOK, pullJSON(p, req)
	})
	api("GET /repos/{owner}/{repo}/branches/{branch...}", func(r *repo, req *http.Request) (int, any) {
		sha, ok := r.branches[req.PathValue("branch")]
		if !ok {
			return notFound()
		}
		return http.StatusOK, map[string]any{"name": req.PathValue("branch"), "commit": map[string]string{"sha": sha}}
	})
	api("GET /repos/{owner}/{repo}/commits/{sha}", func(r *repo, req *http.Request) (int, any) {
		c, ok := r.commits[req.PathValue("sha")]
		if !ok {
			return notFound()
		}
		return http.StatusOK, map[string]any{"sha": req.PathValue("sha"),
			"commit": map[string]any{"committer": map[string]any{"date": c.at}}}
	})
	// Like GitHub: the newest release that is neither a draft nor a prerelease.
	api("GET /repos/{owner}/{repo}/releases/latest", func(r *repo, _ *http.Request) (int, any) {
		for i := len(r.releases) - 1; i >= 0; i-- {
			if rel := r.releases[i]; !rel.draft && !rel.prerelease {
				return http.StatusOK, map[string]any{"tag_name": rel.tag, "draft": false, "prerelease": false}
			}
		}
		return notFound()
	})
	api("GET /repos/{owner}/{repo}/commits/tags/{tag...}", func(r *repo, req *http.Request) (int, any) {
		for i := len(r.releases) - 1; i >= 0; i-- {
			if rel := r.releases[i]; rel.tag == req.PathValue("tag") && r.commits[rel.sha] != nil {
				return http.StatusOK, map[string]any{"sha": rel.sha,
					"commit": map[string]any{"committer": map[string]any{"date": r.commits[rel.sha].at}}}
			}
		}
		return notFound()
	})
	api("GET /repos/{owner}/{repo}/compare/{range...}", func(r *repo, req *http.Request) (int, any) {
		base, head, _ := strings.Cut(req.PathValue("range"), "...")
		if sha := r.branches[base]; sha != "" {
			base = sha
		}
		if r.commits[base] == nil || r.commits[head] == nil {
			return notFound()
		}
		names, follows := r.compare(base, head)
		status := "diverged"
		if follows {
			status = "ahead"
		}
		// Like GitHub: 300 files and no hint that there are more.
		files := []map[string]string{}
		for _, name := range names[:min(len(names), 300)] {
			files = append(files, map[string]string{"filename": name})
		}
		return http.StatusOK, map[string]any{"status": status, "files": files}
	})
	api("GET /repos/{owner}/{repo}/contents/{path...}", func(r *repo, req *http.Request) (int, any) {
		ref := req.URL.Query().Get("ref")
		if sha := r.branches[ref]; sha != "" {
			ref = sha // a branch is read at its newest commit
		}
		if s.brokenCommits[ref] {
			return http.StatusBadGateway, map[string]string{"message": "Server Error"}
		}
		c, ok := r.commits[ref]
		if !ok {
			return notFound()
		}
		content, ok := c.files[req.PathValue("path")]
		if !ok {
			return notFound()
		}
		return http.StatusOK, raw(content)
	})
	s.mux.HandleFunc("GET /user", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"id": OperatorUser, "login": "operator"})
	})
	api("GET /repos/{owner}/{repo}/issues/{number}/comments", func(r *repo, req *http.Request) (int, any) {
		number := atoi(req.PathValue("number"), 0)
		var items []any
		for _, c := range r.comments {
			if c.pr == number {
				items = append(items, c.json())
			}
		}
		return http.StatusOK, s.paginate(req, items)
	})
	api("POST /repos/{owner}/{repo}/issues/{number}/comments", func(r *repo, req *http.Request) (int, any) {
		var in struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			return http.StatusBadRequest, map[string]string{"message": err.Error()}
		}
		s.sequence++
		c := &comment{id: s.sequence, pr: atoi(req.PathValue("number"), 0), body: in.Body, user: OperatorUser}
		r.comments = append(r.comments, c)
		return http.StatusCreated, c.json()
	})
	api("PATCH /repos/{owner}/{repo}/issues/comments/{id}", func(r *repo, req *http.Request) (int, any) {
		var in struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			return http.StatusBadRequest, map[string]string{"message": err.Error()}
		}
		for _, c := range r.comments {
			if strconv.FormatInt(c.id, 10) == req.PathValue("id") {
				c.body = in.Body
				return http.StatusOK, c.json()
			}
		}
		return notFound()
	})
	api("POST /repos/{owner}/{repo}/statuses/{sha}", func(r *repo, req *http.Request) (int, any) {
		var in Status
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			return http.StatusBadRequest, map[string]string{"message": err.Error()}
		}
		if _, ok := r.commits[req.PathValue("sha")]; !ok {
			return http.StatusUnprocessableEntity, map[string]string{"message": "No commit found for SHA"}
		}
		r.statuses[req.PathValue("sha")] = append(r.statuses[req.PathValue("sha")], in)
		return http.StatusCreated, in
	})

	// Test controls, used when the fake runs as its own process.
	admin := func(pattern string, h func(owner, name string, req *http.Request) (any, error)) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, req *http.Request) {
			out, err := h(req.PathValue("owner"), req.PathValue("repo"), req)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, out)
		})
	}
	admin("POST /_admin/repos/{owner}/{repo}/commit", func(owner, name string, req *http.Request) (any, error) {
		var in struct {
			Branch string            `json:"branch"`
			Files  map[string]string `json:"files"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			return nil, err
		}
		return map[string]string{"sha": s.Commit(owner, name, in.Branch, in.Files)}, nil
	})
	admin("POST /_admin/repos/{owner}/{repo}/releases", func(owner, name string, req *http.Request) (any, error) {
		var in Release
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			return nil, err
		}
		return map[string]string{"sha": s.Release(owner, name, in)}, nil
	})
	admin("POST /_admin/repos/{owner}/{repo}/pulls", func(owner, name string, req *http.Request) (any, error) {
		var in PullRequest
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			return nil, err
		}
		return map[string]string{"sha": s.OpenPullRequest(owner, name, in)}, nil
	})
	admin("POST /_admin/repos/{owner}/{repo}/pulls/{number}/merge", func(owner, name string, req *http.Request) (any, error) {
		sha, err := s.Merge(owner, name, atoi(req.PathValue("number"), 0))
		return map[string]string{"sha": sha}, err
	})
	admin("POST /_admin/repos/{owner}/{repo}/pulls/{number}/close", func(owner, name string, req *http.Request) (any, error) {
		s.Close(owner, name, atoi(req.PathValue("number"), 0))
		return map[string]string{}, nil
	})
	admin("POST /_admin/repos/{owner}/{repo}/pulls/{number}/hide", func(owner, name string, req *http.Request) (any, error) {
		s.HideFromList(owner, name, atoi(req.PathValue("number"), 0), req.URL.Query().Get("hidden") != "false")
		return map[string]string{}, nil
	})
	admin("GET /_admin/repos/{owner}/{repo}/state", func(owner, name string, _ *http.Request) (any, error) {
		return s.State(owner, name), nil
	})
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
}

type page struct {
	items []any
	next  string
}

// raw is a body sent as is instead of as JSON.
type raw string

func (s *Server) paginate(req *http.Request, items []any) page {
	q := req.URL.Query()
	size := atoi(q.Get("per_page"), 30)
	if s.PageSize > 0 && size > s.PageSize {
		size = s.PageSize
	}
	number := atoi(q.Get("page"), 1)
	start := min((number-1)*size, len(items))
	end := min(start+size, len(items))
	p := page{items: items[start:end]}
	if p.items == nil {
		p.items = []any{}
	}
	if end < len(items) {
		q.Set("page", strconv.Itoa(number+1))
		p.next = req.URL.Path + "?" + q.Encode()
	}
	return p
}

func notFound() (int, any) { return http.StatusNotFound, map[string]string{"message": "Not Found"} }

func encode(body any) []byte {
	if r, ok := body.(raw); ok {
		return []byte(r)
	}
	data, _ := json.Marshal(body)
	return data
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(encode(body))
}

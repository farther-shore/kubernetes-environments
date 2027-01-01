package fakedb_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/farther-shore/kubernetes-environments/test/fakedb"
)

type remote struct {
	t   *testing.T
	url string
}

// call sends one request and decodes the JSON answer into `into`.
func (r remote) call(method, path, token string, body, into any) int {
	r.t.Helper()
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			r.t.Fatal(err)
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, r.url+path, payload)
	if err != nil {
		r.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if into != nil {
		if err := json.Unmarshal(data, into); err != nil {
			r.t.Fatalf("%s %s: answer %q: %v", method, path, data, err)
		}
	}
	return resp.StatusCode
}

func (r remote) admin(method, path string, body, into any) {
	r.t.Helper()
	if status := r.call(method, path, "", body, into); status != http.StatusOK {
		r.t.Fatalf("%s %s: HTTP %d", method, path, status)
	}
}

// The fake can be driven entirely over HTTP, as when it runs in a cluster.
func TestAdminEndpointsDriveTheFake(t *testing.T) {
	server := httptest.NewServer(fakedb.New(fakedb.Options{}))
	t.Cleanup(server.Close)
	r := remote{t: t, url: server.URL}

	if status := r.call("GET", "/healthz", "", nil, nil); status != http.StatusOK {
		t.Fatalf("healthz: HTTP %d", status)
	}
	r.admin("POST", "/_admin/tokens", fakedb.Options{NeonToken: "n-token", SupabaseToken: "s-token"}, nil)

	// Neon.
	var main, preview fakedb.NeonBranch
	r.admin("POST", "/_admin/neon/projects", map[string]string{"id": "shop", "defaultBranch": "main"}, &main)
	r.admin("POST", "/_admin/neon/projects/shop/branches", map[string]string{"name": "preview/pr-12"}, &preview)
	if !main.Default || preview.ParentID != main.ID || !strings.HasPrefix(preview.ID, "br-") {
		t.Errorf("main = %+v, preview = %+v", main, preview)
	}
	uriPath := fakedb.NeonPath + "/projects/shop/connection_uri?database_name=d&role_name=r&pooled=true&branch_id=" + preview.ID
	if status := r.call("GET", uriPath, "wrong", nil, nil); status != http.StatusUnauthorized {
		t.Errorf("wrong token: HTTP %d, want 401", status)
	}
	if status := r.call("GET", fakedb.SupabasePath+"/v1/projects/ref/branches", "n-token", nil, nil); status != http.StatusUnauthorized {
		t.Errorf("the Neon token on the Supabase API: HTTP %d, want 401", status)
	}
	var uri struct{ URI string }
	if status := r.call("GET", uriPath, "n-token", nil, &uri); status != http.StatusOK || !strings.Contains(uri.URI, preview.ID+"-pooler") {
		t.Errorf("connection_uri: HTTP %d", status)
	}
	r.admin("POST", "/_admin/neon/projects/shop/branches/state", map[string]any{"name": "preview/pr-12", "locked": true}, nil)
	if status := r.call("GET", uriPath, "n-token", nil, nil); status != http.StatusLocked {
		t.Errorf("locked branch: HTTP %d, want 423", status)
	}

	// A branch made through the API is recorded, and is busy for a while.
	r.admin("POST", "/_admin/neon/settings", fakedb.NeonSettings{OperationPolls: 1}, nil)
	var created struct {
		Branch     struct{ ID string }
		Operations []struct{ ID, Status string }
	}
	body := map[string]any{"branch": map[string]string{"name": "preview/pr-13"}, "endpoints": []map[string]string{{"type": "read_write"}}}
	if status := r.call("POST", fakedb.NeonPath+"/projects/shop/branches", "n-token", body, &created); status != http.StatusCreated {
		t.Fatalf("create: HTTP %d", status)
	}
	if len(created.Operations) != 2 || created.Operations[0].Status != "running" {
		t.Fatalf("operations = %+v", created.Operations)
	}
	var polled struct{ Operation struct{ Status string } }
	for _, want := range []string{"running", "finished"} {
		r.call("GET", fakedb.NeonPath+"/projects/shop/operations/"+created.Operations[0].ID, "n-token", nil, &polled)
		if polled.Operation.Status != want {
			t.Errorf("operation status = %q, want %q", polled.Operation.Status, want)
		}
	}
	if status := r.call("DELETE", fakedb.NeonPath+"/projects/shop/branches/"+created.Branch.ID, "n-token", nil, nil); status != http.StatusOK {
		t.Errorf("delete: HTTP %d", status)
	}
	r.admin("POST", "/_admin/neon/projects/shop/branches/remove", map[string]string{"name": "preview/pr-12"}, nil)

	// Supabase.
	var branch fakedb.SupabaseBranch
	r.admin("POST", "/_admin/supabase/projects", map[string]string{"ref": "shopref"}, nil)
	r.admin("POST", "/_admin/supabase/projects/shopref/branches",
		fakedb.SupabaseBranch{GitBranch: "feature/cart", PullRequest: 12, Status: "COMING_UP"}, &branch)
	r.admin("POST", "/_admin/supabase/branches/"+branch.ID, fakedb.SupabaseUpdate{Status: "ACTIVE_HEALTHY", Password: "rotated"}, &branch)
	var detail struct {
		Status string `json:"status"`
		DBPass string `json:"db_pass"`
		DBPort int    `json:"db_port"`
	}
	if status := r.call("GET", fakedb.SupabasePath+"/v1/branches/"+branch.ID, "s-token", nil, &detail); status != http.StatusOK ||
		detail.Status != "ACTIVE_HEALTHY" || detail.DBPass != "rotated" || detail.DBPort != 5432 {
		t.Errorf("detail: HTTP %d, %+v", status, detail)
	}

	// Controls and the snapshot.
	r.admin("POST", "/_admin/rate-limit", map[string]int{"requests": 1, "retryAfterSeconds": 9}, nil)
	if status := r.call("GET", fakedb.SupabasePath+"/v1/projects/shopref/branches", "s-token", nil, nil); status != http.StatusTooManyRequests {
		t.Errorf("rate limited request: HTTP %d, want 429", status)
	}
	var list []map[string]any
	if status := r.call("GET", fakedb.SupabasePath+"/v1/projects/shopref/branches", "s-token", nil, &list); status != http.StatusOK || len(list) != 2 {
		t.Errorf("list: HTTP %d, %d branches, want the default one and feature/cart", status, len(list))
	}
	r.admin("DELETE", "/_admin/supabase/branches/"+branch.ID, nil, nil)

	var state fakedb.State
	r.admin("GET", "/_admin/state", nil, &state)
	shop := state.Neon["shop"]
	if len(shop.Branches) != 1 || len(shop.Created) != 1 || len(shop.Deleted) != 1 || shop.Created[0] != created.Branch.ID || shop.Deleted[0] != created.Branch.ID {
		t.Errorf("Neon state = %+v", shop)
	}
	if ref := state.Supabase["shopref"]; len(ref.Branches) != 1 || len(ref.Created) != 0 || len(ref.Deleted) != 0 {
		t.Errorf("Supabase state = %+v", ref)
	}
	if state.LastAuthorization != "Bearer s-token" || state.Requests == 0 {
		t.Errorf("state: %d requests, last Authorization %q", state.Requests, state.LastAuthorization)
	}

	// A mistake in an admin call is reported, not swallowed.
	if status := r.call("POST", "/_admin/neon/projects/nope/branches", "", map[string]string{"name": "x"}, nil); status != http.StatusBadRequest {
		t.Errorf("adding a branch to a missing project: HTTP %d, want 400", status)
	}
}

package dbprovider_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/farther-shore/kubernetes-environments/internal/dbprovider"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
)

const (
	neonToken     = "neon-fake-secret"
	supabaseToken = "sbp_fake-secret"
	project       = "shop-project"
	projectRef    = "shopprojectref"
)

// harness wires both clients to one fake and remembers every message and
// error the tests saw, so that none of them can leak a secret unnoticed.
type harness struct {
	t        *testing.T
	fake     *fakedb.Server
	url      string
	neon     *dbprovider.Neon
	supabase *dbprovider.Supabase

	said    []string
	secrets []string
}

func setup(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, fake: fakedb.New(fakedb.Options{NeonToken: neonToken, SupabaseToken: supabaseToken})}
	server := httptest.NewServer(h.fake)
	t.Cleanup(server.Close)
	h.url = server.URL
	h.secrets = []string{neonToken, supabaseToken}
	h.neon = h.newNeon(dbprovider.NeonOptions{PollInterval: 2 * time.Millisecond, OperationTimeout: 5 * time.Second})
	h.supabase = dbprovider.NewSupabase(dbprovider.SupabaseOptions{BaseURL: h.url + fakedb.SupabasePath + "/", Token: supabaseToken})
	h.fake.AddNeonProject(project, "main")
	h.fake.AddSupabaseProject(projectRef)
	t.Cleanup(h.assertNoSecrets)
	return h
}

func (h *harness) newNeon(opts dbprovider.NeonOptions) *dbprovider.Neon {
	opts.BaseURL = h.url + fakedb.NeonPath
	if opts.Token == "" {
		opts.Token = neonToken
	}
	return dbprovider.NewNeon(opts)
}

// heard records an outcome's message and an error's text for the secret check.
func (h *harness) heard(out dbprovider.Outcome, err error) {
	h.rememberSecrets()
	if out.Message != "" {
		h.said = append(h.said, out.Message)
	}
	if err != nil {
		h.said = append(h.said, err.Error())
	}
}

// rememberSecrets collects every password and JWT secret the fake holds now.
func (h *harness) rememberSecrets() {
	if h.fake == nil {
		return
	}
	state := h.fake.State()
	for _, p := range state.Neon {
		for _, b := range p.Branches {
			h.secrets = append(h.secrets, b.Password)
		}
	}
	for _, p := range state.Supabase {
		for _, b := range p.Branches {
			h.secrets = append(h.secrets, b.Password, b.JWTSecret)
		}
	}
}

func (h *harness) assertNoSecrets() {
	h.rememberSecrets()
	for _, text := range h.said {
		for _, secret := range h.secrets {
			if secret != "" && strings.Contains(text, secret) {
				h.t.Errorf("a message or error contains the secret %q: %s", secret, text)
			}
		}
		if strings.Contains(text, "postgresql://") || strings.Contains(text, "postgres://") {
			h.t.Errorf("a message or error contains a connection string: %s", text)
		}
	}
}

func (h *harness) resolveNeon(n *dbprovider.Neon, req dbprovider.NeonRequest) (dbprovider.Outcome, error) {
	return h.resolveNeonCtx(context.Background(), n, req)
}

func (h *harness) resolveNeonCtx(ctx context.Context, n *dbprovider.Neon, req dbprovider.NeonRequest) (dbprovider.Outcome, error) {
	if req.ProjectID == "" {
		req.ProjectID = project
	}
	if req.Database == "" {
		req.Database = "shop"
	}
	if req.Role == "" {
		req.Role = "shop_owner"
	}
	out, err := n.Resolve(ctx, req)
	h.heard(out, err)
	h.checkShape(out)
	return out, err
}

func (h *harness) resolveSupabase(req dbprovider.SupabaseRequest) (dbprovider.Outcome, error) {
	if req.ProjectRef == "" {
		req.ProjectRef = projectRef
	}
	out, err := h.supabase.Resolve(context.Background(), req)
	h.heard(out, err)
	h.checkShape(out)
	return out, err
}

// checkShape holds every outcome to the rules of the Outcome type.
func (h *harness) checkShape(out dbprovider.Outcome) {
	h.t.Helper()
	if out.Ready {
		if out.Values[dbprovider.ValueURL] == "" || out.Message != "" {
			h.t.Errorf("a ready outcome needs a URL and no message: %+v", redact(out))
		}
		return
	}
	if len(out.Values) != 0 {
		h.t.Errorf("an outcome that is not ready carries values")
	}
}

// redact keeps secret values out of test failure output.
func redact(out dbprovider.Outcome) dbprovider.Outcome {
	out.Values = map[string]string{"(values)": "hidden"}
	return out
}

func (h *harness) noError(err error) {
	h.t.Helper()
	h.heard(dbprovider.Outcome{}, err)
	if err != nil {
		h.t.Fatal(err)
	}
}

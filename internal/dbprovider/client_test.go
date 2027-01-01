package dbprovider_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/farther-shore/kubernetes-environments/internal/dbprovider"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
)

// handMade wires both clients straight to a hand-written API, for answers
// the fake never gives.
func handMade(t *testing.T, api http.Handler) *harness {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	h := &harness{t: t, url: server.URL, secrets: []string{neonToken, supabaseToken}}
	h.neon = dbprovider.NewNeon(dbprovider.NeonOptions{BaseURL: server.URL, Token: neonToken, PollInterval: 2 * time.Millisecond})
	h.supabase = dbprovider.NewSupabase(dbprovider.SupabaseOptions{BaseURL: server.URL, Token: supabaseToken})
	t.Cleanup(h.assertNoSecrets)
	return h
}

func TestRateLimitAnswersCarryTheWait(t *testing.T) {
	h := setup(t)
	_, err := h.fake.AddNeonBranch(project, "preview/pr-12", "")
	h.noError(err)
	h.fake.AddSupabaseBranch(projectRef, fakedb.SupabaseBranch{GitBranch: "feature/cart", PullRequest: 12})

	h.fake.RateLimit(3, 7)
	var limited *dbprovider.RateLimitError
	out, err := h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12"})
	if !errors.As(err, &limited) || limited.RetryAfter != 7*time.Second || out.Ready {
		t.Errorf("Neon Resolve = %+v, %v; want a RateLimitError of 7s", out, err)
	}
	limited = nil
	out, err = h.resolveSupabase(dbprovider.SupabaseRequest{PullRequest: 12})
	if !errors.As(err, &limited) || limited.RetryAfter != 7*time.Second || out.Ready {
		t.Errorf("Supabase Resolve = %+v, %v; want a RateLimitError of 7s", out, err)
	}
	limited = nil
	err = h.neon.DeleteBranch(context.Background(), project, "br-anything")
	h.heard(dbprovider.Outcome{}, err)
	if !errors.As(err, &limited) {
		t.Errorf("DeleteBranch = %v; want a RateLimitError", err)
	}

	// Once the provider lets requests through again, so do the clients.
	if out, err = h.resolveNeon(h.neon, dbprovider.NeonRequest{Branch: "preview/pr-12"}); err != nil || !out.Ready {
		t.Errorf("Neon Resolve after the limit = %+v, %v", redact(out), err)
	}
	if out, err = h.resolveSupabase(dbprovider.SupabaseRequest{PullRequest: 12}); err != nil || !out.Ready {
		t.Errorf("Supabase Resolve after the limit = %+v, %v", redact(out), err)
	}
}

func TestRateLimitWaitHasADefaultAndACap(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		retryAfter string
		want       time.Duration
	}{
		{"seconds", http.StatusTooManyRequests, "42", 42 * time.Second},
		{"no header", http.StatusTooManyRequests, "", time.Minute},
		{"nonsense", http.StatusTooManyRequests, "soon", time.Minute},
		{"zero", http.StatusTooManyRequests, "0", time.Second},
		{"far too long", http.StatusTooManyRequests, "999999", time.Hour},
		{"a date in the past", http.StatusTooManyRequests, "Wed, 21 Oct 2015 07:28:00 GMT", time.Second},
		{"503 that says when to come back", http.StatusServiceUnavailable, "30", 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := handMade(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
			}))
			err := h.supabase.DeleteBranch(context.Background(), "b1")
			h.heard(dbprovider.Outcome{}, err)
			var limited *dbprovider.RateLimitError
			if !errors.As(err, &limited) || limited.RetryAfter != tc.want {
				t.Errorf("error = %v; want a RateLimitError of %s", err, tc.want)
			}
		})
	}

	// A 503 without Retry-After is an ordinary refusal.
	h := handMade(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	err := h.supabase.DeleteBranch(context.Background(), "b1")
	h.heard(dbprovider.Outcome{}, err)
	var refusal *dbprovider.HTTPError
	if !errors.As(err, &refusal) || refusal.Status != http.StatusServiceUnavailable {
		t.Errorf("error = %v; want a 503 HTTPError", err)
	}
}

func TestRefusedTokenIsSaidPlainly(t *testing.T) {
	h := setup(t)
	const wrong = "wrong-t0ken-value"
	h.secrets = append(h.secrets, wrong)
	neon := h.newNeon(dbprovider.NeonOptions{Token: wrong})
	supabase := dbprovider.NewSupabase(dbprovider.SupabaseOptions{BaseURL: h.url + fakedb.SupabasePath, Token: wrong})

	out, err := h.resolveNeon(neon, dbprovider.NeonRequest{Branch: "main"})
	var refusal *dbprovider.HTTPError
	if !errors.As(err, &refusal) || refusal.Status != http.StatusUnauthorized || out.Ready {
		t.Fatalf("Neon Resolve = %+v, %v; want a 401 HTTPError", out, err)
	}
	if want := "GET /projects/shop-project/branches: HTTP 401: Neon refused the API token: check that it is valid, not expired, and allowed to use this project"; err.Error() != want {
		t.Errorf("error = %q\n want   %q", err, want)
	}

	out, err = supabase.Resolve(context.Background(), dbprovider.SupabaseRequest{ProjectRef: projectRef, GitBranch: "feature/cart"})
	h.heard(out, err)
	refusal = nil
	if !errors.As(err, &refusal) || refusal.Status != http.StatusUnauthorized || !strings.Contains(err.Error(), "Supabase refused the API token") {
		t.Errorf("Supabase Resolve = %+v, %v; want a 401 HTTPError", out, err)
	}
	err = supabase.DeleteBranch(context.Background(), "b1")
	h.heard(dbprovider.Outcome{}, err)
	if !errors.As(err, &refusal) || refusal.Status != http.StatusUnauthorized {
		t.Errorf("Supabase DeleteBranch = %v; want a 401 HTTPError", err)
	}
}

func TestErrorAnswersNeverLeakSecrets(t *testing.T) {
	const password = "hunter-very-secret"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string // the whole HTTPError message; empty = not an HTTPError
	}{
		{"connection string in the message", 500,
			`{"message":"could not reach postgresql://owner:` + password + `@ep-x.neon.tech/db?sslmode=require right now"}`,
			"could not reach [connection string hidden] right now"},
		{"short scheme in the error field", 400,
			`{"error":"bad uri POSTGRES://owner:` + password + `@h/db"}`,
			"bad uri [connection string hidden]"},
		{"token echoed back", 400,
			`{"message":"token ` + supabaseToken + ` may not do this"}`,
			"token [token hidden] may not do this"},
		{"secrets in other fields are withheld", 422,
			`{"message":"branch is busy","db_pass":"` + password + `","detail":{"uri":"postgresql://o:` + password + `@h/db"}}`,
			"branch is busy"},
		{"a body that is not JSON is withheld", 502,
			`<html>upstream said password=` + password + `</html>`,
			"Bad Gateway"},
		{"a message that is not text is withheld", 400,
			`{"message":{"password":"` + password + `"}}`,
			"Bad Request"},
		{"the token is refused: the body is not passed on at all", 403,
			`{"message":"key ` + password + ` is revoked"}`,
			"Supabase refused the API token: check that it is valid, not expired, and allowed to use this project"},
		{"a 2xx answer that does not decode", 200,
			`{"ref": ["` + password + `"], "db_pass": 5`,
			""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := handMade(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/branches") {
					_, _ = w.Write([]byte(`[{"id":"b1","name":"cart","git_branch":"feature/cart","status":"FUNCTIONS_DEPLOYED"}]`))
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			h.secrets = append(h.secrets, password)
			out, err := h.supabase.Resolve(context.Background(), dbprovider.SupabaseRequest{ProjectRef: "ref", GitBranch: "feature/cart"})
			h.heard(out, err)
			if err == nil || out.Ready {
				t.Fatalf("Resolve = %+v, %v; want an error", redact(out), err)
			}
			var refusal *dbprovider.HTTPError
			if tc.want == "" {
				if errors.As(err, &refusal) {
					t.Errorf("error = %v; want a decoding error", err)
				}
				return
			}
			if !errors.As(err, &refusal) || refusal.Status != tc.status || refusal.Message != tc.want || refusal.Path != "/v1/branches/b1" {
				t.Errorf("error = %v; want HTTP %d with message %q", err, tc.status, tc.want)
			}
		})
	}
}

func TestLongErrorMessagesAreCutShort(t *testing.T) {
	h := handMade(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"` + strings.Repeat("né ", 5000) + `"}`))
	}))
	err := h.neon.DeleteBranch(context.Background(), "p", "br-1")
	h.heard(dbprovider.Outcome{}, err)
	var refusal *dbprovider.HTTPError
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v", err)
	}
	if n := utf8.RuneCountInString(refusal.Message); n > 200 || !utf8.ValidString(refusal.Message) || !strings.HasSuffix(refusal.Message, "…") {
		t.Errorf("message is %d characters long: %q", n, refusal.Message)
	}
}

func TestRequestsCarryTheExpectedHeaders(t *testing.T) {
	var seen http.Header
	h := handMade(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		_, _ = w.Write([]byte(`{}`))
	}))
	h.noError(h.neon.DeleteBranch(context.Background(), "p", "br-1"))
	if seen.Get("Authorization") != "Bearer "+neonToken || seen.Get("Accept") != "application/json" || seen.Get("User-Agent") != "kubernetes-environments" {
		t.Errorf("headers: Accept %q, User-Agent %q, and the bearer token", seen.Get("Accept"), seen.Get("User-Agent"))
	}
}

func TestContextIsRespected(t *testing.T) {
	t.Run("already cancelled", func(t *testing.T) {
		h := setup(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		out, err := h.resolveNeonCtx(ctx, h.neon, dbprovider.NeonRequest{Branch: "main"})
		if !errors.Is(err, context.Canceled) || out.Ready {
			t.Errorf("Neon Resolve = %+v, %v; want context.Canceled", out, err)
		}
		out, err = h.supabase.Resolve(ctx, dbprovider.SupabaseRequest{ProjectRef: projectRef, GitBranch: "x"})
		h.heard(out, err)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Supabase Resolve = %+v, %v; want context.Canceled", out, err)
		}
		err = h.supabase.DeleteBranch(ctx, "b1")
		h.heard(dbprovider.Outcome{}, err)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("DeleteBranch = %v; want context.Canceled", err)
		}
	})

	t.Run("deadline passes while waiting for operations", func(t *testing.T) {
		h := setup(t)
		h.fake.SetNeonSettings(fakedb.NeonSettings{OperationPolls: 1_000_000})
		neon := h.newNeon(dbprovider.NeonOptions{PollInterval: 20 * time.Millisecond, OperationTimeout: time.Minute})
		ctx, cancel := context.WithTimeout(context.Background(), 70*time.Millisecond)
		defer cancel()

		start := time.Now()
		out, err := h.resolveNeonCtx(ctx, neon, dbprovider.NeonRequest{Branch: "preview/pr-12", Create: true})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Resolve = %+v, %v; want context.DeadlineExceeded", out, err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("Resolve kept going for %s after its deadline", took)
		}
		if !out.Created || out.BranchID == "" {
			t.Errorf("Resolve = %+v; want Created and the branch id next to the error", out)
		}
	})

	t.Run("deadline passes while the provider does not answer", func(t *testing.T) {
		release := make(chan struct{})
		h := handMade(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer close(release)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		start := time.Now()
		out, err := h.neon.Resolve(ctx, dbprovider.NeonRequest{ProjectID: "p", Database: "d", Role: "r", Branch: "main"})
		h.heard(out, err)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Resolve = %+v, %v; want context.DeadlineExceeded", out, err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("Resolve kept waiting for %s after its deadline", took)
		}
	})
}

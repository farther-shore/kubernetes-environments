// Package dbprovider talks to the Postgres providers that can give every
// environment its own copy ("branch") of a database: Neon and Supabase.
//
// Resolve finds (or creates) the branch for one environment and returns the
// values services need to connect to it. Nothing here logs, and no error or
// message ever carries a token, password or connection string.
package dbprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Logical names of the values a provider can return. The caller maps them to
// Secret keys.
const (
	// ValueURL is the connection string services should use (the pooled one
	// when it was asked for and the provider has one).
	ValueURL = "url"
	// ValueDirectURL is the direct (unpooled) connection string, when the
	// provider has both.
	ValueDirectURL = "directURL"
	// ValueSupabaseURL is https://<branch ref>.supabase.co.
	ValueSupabaseURL = "supabaseURL"
	// ValueJWTSecret is the JWT secret of a Supabase branch.
	ValueJWTSecret = "jwtSecret"
)

// Outcome is what resolving one environment's database produced.
type Outcome struct {
	// Ready is true when Values are complete and the branch is usable.
	Ready bool
	// Message says in plain words why the branch is not ready. It never
	// contains secrets.
	Message string
	// RetryAfter is how soon to look again when not ready.
	RetryAfter time.Duration
	// Values maps a logical name (ValueURL, ...) to its secret value. Only
	// set when Ready.
	Values map[string]string
	// BranchName is the provider branch this environment is bound to.
	BranchName string
	// BranchID is the provider's id for the branch, when known. It is what
	// DeleteBranch takes.
	BranchID string
	// Created is true when this call created the branch. It is also set on
	// an Outcome returned together with an error, so the caller can still
	// record that the branch is its own.
	Created bool
	// Unsure is true when the provider was asked to create the branch and
	// nobody can tell whether it did: the answer was lost, or was a failure
	// on the provider's side. Neither Created nor Unsure means that this
	// call did not create it, for certain.
	Unsure bool
}

// ErrProduction means the branch asked for a preview is production's: the
// project's default branch, or one named in the request.
var ErrProduction = errors.New("the branch is production's")

const (
	requestTimeout   = 20 * time.Second
	maxResponseBytes = 4 << 20
	defaultRateWait  = time.Minute
	maxRateWait      = time.Hour
	maxMessageRunes  = 200

	// How soon to look again, by how long the wait usually is.
	retrySoon    = 5 * time.Second  // the provider is busy setting something up
	retryMissing = 30 * time.Second // another system has yet to create the branch
	retryBroken  = 2 * time.Minute  // a person probably has to fix something
)

// RateLimitError means the provider asked us to slow down.
type RateLimitError struct {
	// RetryAfter is how long to wait before the next request.
	RetryAfter time.Duration
	// Status is the HTTP status it was said with.
	Status int
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("the database provider is rate limiting requests; retrying in %s", e.RetryAfter.Round(time.Second))
}

// HTTPError is any other refusal from the provider. Its text never includes
// the token or secrets from the answer.
type HTTPError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Message)
}

// waiting fills in a not-ready outcome.
func waiting(out Outcome, retryAfter time.Duration, format string, args ...any) Outcome {
	out.Ready = false
	out.Values = nil
	out.Message = fmt.Sprintf(format, args...)
	out.RetryAfter = retryAfter
	return out
}

// client sends requests to one provider's API.
type client struct {
	provider string // "Neon" or "Supabase", for messages
	base     string
	token    string
	http     *http.Client
}

func newClient(provider, baseURL, fallbackURL, token string, httpClient *http.Client) client {
	if baseURL == "" {
		baseURL = fallbackURL
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: requestTimeout}
	}
	return client{provider: provider, base: strings.TrimRight(baseURL, "/"), token: token, http: httpClient}
}

// do sends one request and decodes a 2xx answer into `into` (when not nil).
// Anything else is a *RateLimitError or an *HTTPError.
func (c *client) do(ctx context.Context, method, path string, payload, into any) error {
	var data []byte
	if payload != nil {
		var err error
		if data, err = json.Marshal(payload); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%s %s: the request could not be built", method, pathOnly(path))
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "kubernetes-environments")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, pathOnly(path), err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("%s %s: reading the answer: %w", method, pathOnly(path), err)
	}

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		if into == nil || len(bytes.TrimSpace(body)) == 0 {
			return nil
		}
		if json.Unmarshal(body, into) != nil {
			// The decoder's own error is left out: the answer may hold secrets.
			return fmt.Errorf("%s %s: the answer from %s was not the JSON we expected", method, pathOnly(path), c.provider)
		}
		return nil
	case resp.StatusCode == http.StatusTooManyRequests,
		resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("Retry-After") != "":
		return &RateLimitError{RetryAfter: rateWait(resp.Header), Status: resp.StatusCode}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return &HTTPError{Method: method, Path: pathOnly(path), Status: resp.StatusCode,
			Message: fmt.Sprintf("%s refused the API token: check that it is valid, not expired, and allowed to use this project", c.provider)}
	}
	return &HTTPError{Method: method, Path: pathOnly(path), Status: resp.StatusCode,
		Message: c.safeMessage(body, resp.StatusCode)}
}

// rateWait reads how long the provider wants us to stay quiet: a number of
// seconds or a date.
func rateWait(header http.Header) time.Duration {
	wait := defaultRateWait
	value := strings.TrimSpace(header.Get("Retry-After"))
	if seconds, err := strconv.Atoi(value); err == nil {
		wait = time.Duration(seconds) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		wait = time.Until(at)
	}
	return min(max(wait, time.Second), maxRateWait)
}

var (
	connectionString = regexp.MustCompile(`(?i)postgres(ql)?://\S*`)
	whitespace       = regexp.MustCompile(`\s+`)
)

// safeMessage picks the short explanation out of an error answer. Only the
// "message" or "error" field is passed on, shortened, with anything that
// looks like a connection string (and the token itself) taken out. The rest
// of the body is withheld because it may hold secrets.
func (c *client) safeMessage(body []byte, status int) string {
	var problem struct {
		Message any `json:"message"`
		Error   any `json:"error"`
	}
	_ = json.Unmarshal(body, &problem)
	message, _ := problem.Message.(string)
	if message == "" {
		message, _ = problem.Error.(string)
	}
	message = connectionString.ReplaceAllString(message, "[connection string hidden]")
	if c.token != "" {
		message = strings.ReplaceAll(message, c.token, "[token hidden]")
	}
	message = strings.TrimSpace(whitespace.ReplaceAllString(message, " "))
	if r := []rune(message); len(r) > maxMessageRunes {
		message = string(r[:maxMessageRunes-1]) + "…"
	}
	if message == "" {
		message = http.StatusText(status)
	}
	return message
}

// mayHaveDone reports whether a request that ended with err may have been
// carried out all the same. A 4xx answer says that it was not, except 408.
func mayHaveDone(err error) bool {
	status := statusOf(err)
	var limited *RateLimitError
	if errors.As(err, &limited) {
		status = limited.Status
	}
	return err != nil && (status < 400 || status >= 500 || status == http.StatusRequestTimeout)
}

// statusOf returns the HTTP status of a refusal, or 0 for any other error.
func statusOf(err error) int {
	var refusal *HTTPError
	if errors.As(err, &refusal) {
		return refusal.Status
	}
	return 0
}

func pathOnly(p string) string {
	if i := strings.Index(p, "?"); i >= 0 {
		return p[:i]
	}
	return p
}

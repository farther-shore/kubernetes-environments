package safetemplate

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type data struct {
	Name        string
	PullRequest int
	Services    map[string]struct{ URL string }
}

var sample = data{Name: "shop", PullRequest: 7, Services: map[string]struct{ URL string }{"my-api": {URL: "http://my-api:8080"}}}

func TestWhatATemplateCanDo(t *testing.T) {
	for text, want := range map[string]string{
		"plain":                                   "plain",
		"pr-{{.PullRequest}}":                     "pr-7",
		`{{ (index .Services "my-api").URL }}`:    "http://my-api:8080",
		`{{if eq .Name "shop"}}a{{else}}b{{end}}`: "a",
		`{{with .Name}}{{.}}{{end}}`:              "shop",
		`{{if and (gt .PullRequest 1) (not (eq .Name ""))}}yes{{end}}`: "yes",
	} {
		got, err := Execute(text, sample)
		if err != nil || got != want {
			t.Errorf("Execute(%q) = %q, %v; want %q", text, got, err, want)
		}
	}
	if _, err := Execute("{{.Nope}}", sample); err == nil || !strings.Contains(err.Error(), "Nope") {
		t.Errorf("a missing value must be an error naming it, got %v", err)
	}
}

// Every one of these would, unchecked, take minutes of CPU or gigabytes of
// memory to fill in.
func TestBombsAreRefusedQuickly(t *testing.T) {
	bombs := map[string]string{
		`{{printf "%1000000000d" 1}}`:                           `the function "printf" cannot be used`,
		`{{range 1000000000000}}{{end}}`:                        "templates cannot loop",
		`{{range $i := 100000000}}aaaaaaaaaaaaaaaa{{end}}`:      "templates cannot loop",
		`{{define "a"}}{{template "a"}}{{end}}{{template "a"}}`: "cannot define other templates",
		`{{template "x"}}`:                                      "cannot call other templates",
		`{{print .Name | printf "%999999999s"}}`:                "cannot be used here",
		`{{.Name | html}}`:                                      `the function "html" cannot be used`,
		`{{call .Name}}`:                                        `the function "call" cannot be used`,
		`{{slice .Name 0 1}}`:                                   `the function "slice" cannot be used`,
	}
	for text, want := range bombs {
		start := time.Now()
		_, err := Execute(text, sample)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Execute(%q) = %v; want an error containing %q", text, err, want)
		}
		if took := time.Since(start); took > time.Second {
			t.Errorf("Execute(%q) took %s", text, took)
		}
	}
}

func TestLengthLimits(t *testing.T) {
	if _, err := Execute("{{.Name}}"+strings.Repeat("x", MaxTemplateBytes), sample); !errors.Is(err, ErrTooLong) {
		t.Errorf("an over-long template: %v", err)
	}
	if _, err := Execute(strings.Repeat("x", MaxOutputBytes+1), sample); !errors.Is(err, ErrTooLong) {
		t.Errorf("an over-long plain value: %v", err)
	}
	// Short template, long result: the value is repeated until it is over.
	long := data{Name: strings.Repeat("y", MaxOutputBytes/2)}
	if _, err := Execute("{{.Name}}{{.Name}}{{.Name}}", long); !errors.Is(err, ErrTooLong) {
		t.Errorf("an over-long result: %v", err)
	}
	if got, err := Execute("{{.Name}}", long); err != nil || len(got) != MaxOutputBytes/2 {
		t.Errorf("a result under the limit: %d bytes, %v", len(got), err)
	}
}

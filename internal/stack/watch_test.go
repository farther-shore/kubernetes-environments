package stack

import (
	"testing"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

// What a pattern means is what it means in a .gitignore file.
func TestWatchPathsMatchLikeGitignore(t *testing.T) {
	cases := []struct {
		patterns []string
		file     string
		want     bool
	}{
		{nil, "README.md", true},
		{[]string{"apps/api/**"}, "apps/api/main.go", true},
		{[]string{"apps/api/**"}, "apps/api/a/b/c.go", true},
		{[]string{"apps/api/**"}, "apps/api2/main.go", false},
		{[]string{"apps/api"}, "apps/api/main.go", true},
		{[]string{"/apps/api/"}, "apps/api/main.go", true},
		{[]string{"apps/api/"}, "apps/api", false},
		{[]string{"apps/api"}, "old/apps/api/main.go", false},
		{[]string{"*.go"}, "main.go", true},
		{[]string{"*.go"}, "apps/api/main.go", true},
		{[]string{"/*.go"}, "main.go", true},
		{[]string{"/*.go"}, "apps/main.go", false},
		{[]string{"apps/*.go"}, "apps/api/main.go", false},
		{[]string{"apps/*/main.go"}, "apps/api/main.go", true},
		{[]string{"node_modules/"}, "web/node_modules/x/y.js", true},
		{[]string{"**/Dockerfile"}, "Dockerfile", true},
		{[]string{"**/Dockerfile"}, "a/b/Dockerfile", true},
		{[]string{"apps/**/go.mod"}, "apps/go.mod", true},
		{[]string{"apps/**/go.mod"}, "apps/a/b/go.mod", true},
		{[]string{"apps/**/go.mod"}, "apps/a/b/xgo.mod", false},
		{[]string{"**"}, "anything/at/all", true},
		{[]string{"file?.txt"}, "file1.txt", true},
		{[]string{"file?.txt"}, "file10.txt", false},
		{[]string{"file[0-9].txt"}, "file7.txt", true},
		{[]string{"file[!0-9].txt"}, "file7.txt", false},
		{[]string{"file[!0-9].txt"}, "filex.txt", true},
		{[]string{"a+b.txt"}, "a+b.txt", true},
		{[]string{"a+b.txt"}, "aab.txt", false},
		{[]string{`\!important`}, "!important", true},
		{[]string{`a\*b`}, "axb", false},
		// The last pattern that matches decides.
		{[]string{"apps/**", "!apps/**/*.md"}, "apps/api/README.md", false},
		{[]string{"apps/**", "!apps/**/*.md"}, "apps/api/main.go", true},
		{[]string{"!apps/**/*.md", "apps/**"}, "apps/api/README.md", true},
		{[]string{"!docs/**"}, "main.go", false},
	}
	for _, c := range cases {
		if got := Affected(v1alpha1.Service{WatchPaths: c.patterns}, []string{c.file}); got != c.want {
			t.Errorf("%q with %q = %v, want %v", c.patterns, c.file, got, c.want)
		}
	}
	if Affected(v1alpha1.Service{WatchPaths: []string{"apps/**"}}, nil) {
		t.Error("no change affects a service with watch paths")
	}
	if !Affected(v1alpha1.Service{WatchPaths: []string{"apps/**"}}, []string{"README.md", "apps/x"}) {
		t.Error("one matching file is enough")
	}
}

func TestWatchPathsThatMeanNothingAreRefused(t *testing.T) {
	for _, pattern := range []string{"", " ", "/", "!", "!/", "[a", `a\`, "[z-a]"} {
		if checkWatchPath(pattern) == nil {
			t.Errorf("%q was accepted", pattern)
		}
	}
}

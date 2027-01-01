package controller_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/controller"
	"github.com/farther-shore/kubernetes-environments/test/fakegit"
)

// with returns the repository's files with one more, or one changed.
func with(files map[string]string, name, content string) map[string]string {
	out := maps.Clone(files)
	out[name] = content
	return out
}

func skips(want ...string) func(*v1alpha1.Environment) error {
	return func(env *v1alpha1.Environment) error {
		if !slices.Equal(env.Spec.SkippedServices, want) {
			return fmt.Errorf("skipped = %v, want %v", env.Spec.SkippedServices, want)
		}
		return nil
	}
}

func image(t *testing.T, namespace, service string) string {
	t.Helper()
	d := deployments(t, namespace)[service]
	if d == nil {
		return ""
	}
	return d.Spec.Template.Spec.Containers[0].Image
}

func shopStack() map[string]string {
	files := stackYAML(
		web("web", "    watchPaths: [\"apps/web/**\"]\n    env:\n      API: \"{{ .Services.api.URL }}\"\n"),
		web("api", "    watchPaths: [\"apps/api/**\"]\n"),
		web("docs", "    watchPaths: [\"docs/**\"]\n"),
	)
	return with(with(with(files, "apps/web/main.js", "1"), "apps/api/main.go", "1"), "docs/index.md", "1")
}

// A focused preview runs the services the pull request affects and the ones
// those refer to, says which it skipped, and takes a label for one of those.
func TestFocusedPreviewsDeployOnlyWhatThePullRequestAffects(t *testing.T) {
	main := shopStack()
	p := newProject(t, operatorNamespace, "focus", main, func(spec *v1alpha1.ProjectSpec) { spec.Previews.Focused = true })
	p.sync()
	waitUntilReady(t, "focus-production")
	if got := deployments(t, "focus-production"); len(got) != 3 {
		t.Fatalf("production runs %d services, want every one", len(got))
	}

	p.pr(1, with(main, "apps/web/main.js", "2"))
	p.pr(2, with(main, "README.md", "hello"))
	p.sync()
	waitForEnvironment(t, "focus-pr-1", skips("docs"))
	env := waitUntilReady(t, "focus-pr-1")
	if got := deployments(t, "focus-pr-1"); len(got) != 2 || got["web"] == nil || got["api"] == nil {
		t.Errorf("deployed %v, want web and the api it calls", slices.Collect(maps.Keys(got)))
	}
	if len(env.Status.Services) != 2 {
		t.Errorf("status lists %+v", env.Status.Services)
	}
	p.waitForComment(1, "**Skipped**, because this pull request does not affect them: `docs`", "add the label `deploy/<service>`, such as `deploy/docs`")

	// Nothing to run is a result too, and not a failure.
	nothing := waitUntilReady(t, "focus-pr-2")
	if len(nothing.Spec.SkippedServices) != 3 || len(deployments(t, "focus-pr-2")) != 0 {
		t.Errorf("skipped %v", nothing.Spec.SkippedServices)
	}
	p.waitForStatus(nothing.Spec.Commit, controller.StatusDeploy, "success", "none is deployed")

	// Asking for one service deploys it; taking the label off removes it.
	git.SetLabels(owner, p.repo, 1, "deploy/docs")
	p.sync()
	waitForEnvironment(t, "focus-pr-1", skips())
	waitForDeployments(t, "focus-pr-1", "web", "api", "docs")
	git.SetLabels(owner, p.repo, 1)
	p.sync()
	waitForEnvironment(t, "focus-pr-1", skips("docs"))
	waitForDeployments(t, "focus-pr-1", "web", "api")

	// The host lists at most 300 files. Beyond that nobody knows what
	// changed, so everything runs.
	many := maps.Clone(main)
	for i := range 301 {
		many[fmt.Sprintf("assets/%03d", i)] = "x"
	}
	p.pr(3, many)
	p.sync()
	waitForDeployments(t, "focus-pr-3", "web", "api", "docs")
}

// A push redeploys the services whose files it changes. The others stay on
// the commit they run, as long as they run and the history is unbroken.
func TestAPushLeavesServicesItDoesNotTouchRunning(t *testing.T) {
	main := shopStack()
	p := newProject(t, operatorNamespace, "still", main, nil)
	first := p.pr(1, main)
	p.sync()
	waitUntilReady(t, "still-pr-1")
	if got := deployments(t, "still-pr-1"); len(got) != 3 {
		t.Fatalf("without previews.focused every service runs, not %d", len(got))
	}

	second := p.pr(1, with(main, "apps/web/main.js", "2"))
	p.sync()
	waitForEnvironment(t, "still-pr-1", atCommit(second))
	env := waitUntilReady(t, "still-pr-1")
	if got := env.Spec.ServiceCommits; len(got) != 2 || got["api"] != first || got["docs"] != first {
		t.Fatalf("service commits = %v, want api and docs on %.7s", got, first)
	}
	for service, sha := range map[string]string{"web": second, "api": first, "docs": first} {
		if got := image(t, "still-pr-1", service); !strings.HasSuffix(got, ":"+sha[:7]) {
			t.Errorf("%s runs %s, want commit %.7s", service, got, sha)
		}
	}
	p.waitForComment(1, "| `api` | ✅ on `"+first[:7]+"`: nothing it watches changed since |")

	// The next push touches the api only: docs is still on the first
	// commit, web on the second.
	third := p.pr(1, with(with(main, "apps/web/main.js", "2"), "apps/api/main.go", "3"))
	p.sync()
	waitForEnvironment(t, "still-pr-1", atCommit(third))
	env = waitUntilReady(t, "still-pr-1")
	if got := env.Spec.ServiceCommits; len(got) != 2 || got["web"] != second || got["docs"] != first {
		t.Errorf("service commits = %v", got)
	}
	// Polling again changes nothing.
	p.sync()
	consistently(t, "a poll without news to change nothing", func() error {
		if got := mustEnv(t, "still-pr-1"); got.Generation != env.Generation {
			return fmt.Errorf("service commits = %v", got.Spec.ServiceCommits)
		}
		return nil
	})

	// Another image in the stack file, which no service watches: it need not
	// exist for the commit before, so that service moves. The others stay.
	moved := maps.Clone(main)
	for name, content := range moved {
		moved[name] = strings.Replace(content, "/docs:", "/docs-next:", 1)
	}
	other := p.pr(1, with(with(moved, "apps/web/main.js", "2"), "apps/api/main.go", "3"))
	p.sync()
	waitForEnvironment(t, "still-pr-1", atCommit(other))
	env = waitUntilReady(t, "still-pr-1")
	if got := image(t, "still-pr-1", "docs"); !strings.HasSuffix(got, "/docs-next:"+other[:7]) {
		t.Errorf("docs runs %s, want its new image at %.7s", got, other)
	}
	if got := env.Spec.ServiceCommits; len(got) != 2 || got["web"] != second || got["api"] != third {
		t.Errorf("service commits = %v, want web and api to stay", got)
	}
	main = moved

	// The api of the fourth commit does not come up. The fifth changes the
	// docs only, and the api moves with it all the same: whatever is wrong,
	// the newest commit may be what repairs it.
	files := with(with(main, "apps/web/main.js", "2"), "apps/api/main.go", "4")
	fourth := p.pr(1, files)
	p.sync()
	waitForEnvironment(t, "still-pr-1", func(env *v1alpha1.Environment) error {
		for _, svc := range env.Status.Services {
			if svc.Name == "api" && !svc.Ready && env.Status.ObservedCommit == fourth {
				return nil
			}
		}
		return fmt.Errorf("observed %.7s, services %+v", env.Status.ObservedCommit, env.Status.Services)
	})
	fifth := p.pr(1, with(files, "docs/index.md", "5"))
	p.sync()
	waitForEnvironment(t, "still-pr-1", atCommit(fifth))
	env = waitUntilReady(t, "still-pr-1")
	if got := env.Spec.ServiceCommits; len(got) != 1 || got["web"] != second {
		t.Errorf("service commits = %v, want only web to stay on %.7s", got, second)
	}

	// A force push has another history: nothing is known to be the same.
	rebased := git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 1, Files: main, Rebased: true})
	p.sync()
	env = waitForEnvironment(t, "still-pr-1", atCommit(rebased))
	if len(env.Spec.ServiceCommits) != 0 {
		t.Errorf("after a force push services stay on %v", env.Spec.ServiceCommits)
	}
}

// Bots are nobody's collaborator; whether they get a preview is a switch.
func TestPullRequestsOfBots(t *testing.T) {
	p := newProject(t, operatorNamespace, "robots", stackYAML(web("web")), nil)
	head := git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 1, Files: stackYAML(web("web")), Author: "NONE", Bot: true})
	// GitHub calls a bot with write access a collaborator or a contributor.
	git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 2, Files: stackYAML(web("web")), Author: "COLLABORATOR", Bot: true})
	p.sync()
	p.waitForComment(1, "a bot opened it and the project's previews.bots is off", "add the label `safe-to-preview` to approve commit `"+head[:7]+"`")
	p.waitForComment(2, "a bot opened it")
	for _, name := range []string{"robots-pr-1", "robots-pr-2"} {
		if _, err := getEnvironment(name); !apierrors.IsNotFound(err) {
			t.Errorf("%s exists although bots are off (%v)", name, err)
		}
	}
	eventually(t, "the commit that awaits approval to be on record", func() error {
		if got := awaiting(t, p); got[1] != head {
			return fmt.Errorf("awaiting approval = %v", got)
		}
		return nil
	})
	git.SetLabels(owner, p.repo, 1, "safe-to-preview")
	p.sync()
	waitForEnvironment(t, "robots-pr-1", atCommit(head))

	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Previews.Bots, spec.Previews.AllowForks = true, true })
	git.OpenPullRequest(owner, p.repo, fakegit.PullRequest{Number: 3, Files: stackYAML(web("web")), Author: "NONE", Bot: true, Fork: true})
	p.sync()
	waitForEnvironment(t, "robots-pr-2", func(*v1alpha1.Environment) error { return nil })
	p.waitForComment(3, "has no preview environment")
	if _, err := getEnvironment("robots-pr-3"); !apierrors.IsNotFound(err) {
		t.Errorf("a bot's fork got an environment without approval (%v)", err)
	}
}

// The environments block of the stack file reaches the pods of a preview and
// never those of production.
func TestStackOverridesReachPreviewsOnly(t *testing.T) {
	files := stackYAML(web("web", "    replicas: 3\n    env: {MODE: full}\n"))
	files[stackFile] += "environments:\n  pr:\n    services:\n      - name: web\n        replicas: 2\n        env: {MODE: preview}\n" +
		"  tuned-pr-2:\n    services:\n      - name: web\n        env: {MODE: debug}\n"
	p := newProject(t, operatorNamespace, "tuned", files, nil)
	p.pr(1, files)
	p.pr(2, files)
	p.sync()
	for namespace, want := range map[string]struct {
		replicas int32
		mode     string
	}{"tuned-production": {3, "full"}, "tuned-pr-1": {2, "preview"}, "tuned-pr-2": {2, "debug"}} {
		d := waitForDeployments(t, namespace, "web")["web"]
		if got := *d.Spec.Replicas; got != want.replicas {
			t.Errorf("%s: %d replicas, want %d", namespace, got, want.replicas)
		}
		if env := d.Spec.Template.Spec.Containers[0].Env; len(env) != 1 || env[0].Value != want.mode {
			t.Errorf("%s: env = %+v, want MODE=%s", namespace, env, want.mode)
		}
	}
	waitUntilReady(t, "tuned-pr-1")
	env := mustEnv(t, "tuned-pr-1")
	p.waitForStatus(env.Spec.Commit, controller.StatusPromotion, "success", "the next release does not change production's services")
}

// A service can be told the outside address of another one, or its own, in
// whichever environment it runs.
func TestPublicURLIsTheAddressOfTheSameEnvironment(t *testing.T) {
	files := stackYAML(web("web", "    public: true\n    env: {SELF: \"{{ .Services.web.PublicURL }}\", API: \"{{ .Services.api.PublicURL }}\"}\n"), web("api"))
	p := newProject(t, operatorNamespace, "address", files, func(spec *v1alpha1.ProjectSpec) {
		spec.Exposure = v1alpha1.ExposureSpec{Mode: v1alpha1.ExposureGateway, Gateway: &v1alpha1.GatewayExposure{
			ParentRef:                  v1alpha1.GatewayParentRef{Name: "public", Namespace: "gateways"},
			HostnameTemplate:           "{{.Service}}-{{.Environment}}.preview.example.com",
			ProductionHostnameTemplate: "{{.Service}}.example.com",
		}}
	})
	p.pr(1, files)
	p.sync()
	for namespace, want := range map[string]string{"address-production": "https://web.example.com", "address-pr-1": "https://web-address-pr-1.preview.example.com"} {
		eventually(t, "the address in "+namespace, func() error {
			d := deployments(t, namespace)["web"]
			if d == nil {
				return fmt.Errorf("not deployed")
			}
			got := map[string]string{}
			for _, v := range d.Spec.Template.Spec.Containers[0].Env {
				got[v.Name] = v.Value
			}
			if got["SELF"] != want || got["API"] != "" {
				return fmt.Errorf("env = %v, want SELF=%s and an empty API", got, want)
			}
			return nil
		})
	}
}

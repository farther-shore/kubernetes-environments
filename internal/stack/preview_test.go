package stack

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

const overridden = header + `
  - name: web
    image: registry.example.com/web:1
    port: 8080
    replicas: 3
    healthPath: /healthz
    env: {MODE: full, SHARED: "yes"}
  - name: api
    image: registry.example.com/api:1
    port: 9000
    resources: {requests: {cpu: 250m}}
    autoscaling: {min: 2, max: 5, targetCPU: 60}
  - name: nightly
    type: cron
    image: registry.example.com/jobs:1
    schedule: "0 3 * * *"
environments:
  pr:
    services:
      - name: web
        replicas: 2
        env: {MODE: preview}
      - name: nightly
        schedule: "0 4 * * *"
  shop-pr-12:
    services:
      - name: web
        image: registry.example.com/web:debug
        env: {MODE: debug}
`

// The preview's own block wins over "pr", which wins over the project's
// overrides, which win over the service as written.
func TestOverridesApplyInOrder(t *testing.T) {
	parsed := mustParse(t, overridden)
	before := parsed.DeepCopy()
	project := v1alpha1.PreviewOverrides{Replicas: ptr.To[int32](1), Resources: &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}}}

	other := ForPreview(parsed, "shop-pr-7", project).Services
	own := ForPreview(parsed, "shop-pr-12", project).Services

	if web := other[0]; web.Image != "registry.example.com/web:1" || web.Env["MODE"] != "preview" || web.Env["SHARED"] != "yes" ||
		*web.Replicas != 2 || web.HealthPath != "/healthz" || web.Resources.Requests.Cpu().String() != "50m" {
		t.Errorf("web in another preview = %+v", web)
	}
	if web := own[0]; web.Image != "registry.example.com/web:debug" || web.Env["MODE"] != "debug" || web.Env["SHARED"] != "yes" || *web.Replicas != 2 {
		t.Errorf("web in shop-pr-12 = %+v", web)
	}
	if api := other[1]; api.Autoscaling != nil || *api.Replicas != 1 {
		t.Errorf("api = %+v, want one replica and no autoscaling", api)
	}
	if cron := other[2]; cron.Schedule != "0 4 * * *" || cron.Replicas != nil {
		t.Errorf("nightly = %+v", cron)
	}
	if changes := Diff(before, parsed); len(changes) != 0 || before.Services[0].Env["MODE"] != parsed.Services[0].Env["MODE"] {
		t.Errorf("the stack itself was changed: %+v", changes)
	}
	plain := parsed.DeepCopy()
	plain.Environments = nil
	if changes := Diff(plain, parsed); len(changes) != 0 {
		t.Errorf("a block for previews shows as a change of production: %+v", changes)
	}
}

func TestOverrideMistakesAreExplained(t *testing.T) {
	const web = "  - {name: web, image: img:1, port: 80}\n"
	for name, c := range map[string]struct{ text, want string }{
		"production": {"environments:\n  production:\n    services: [{name: web, replicas: 1}]\n",
			`environments.production: "production" is neither "pr" (every preview) nor the name of a preview`},
		"unknown service": {"environments:\n  pr:\n    services:\n      - name: wbe\n        replicas: 1\n",
			`line 8: environments.pr.services[0].name: there is no service "wbe" in this stack`},
		"twice": {"environments:\n  pr:\n    services: [{name: web, replicas: 1}, {name: web, replicas: 2}]\n",
			`service "web" is listed twice`},
		"invalid value": {"environments:\n  pr:\n    services:\n      - name: web\n        schedule: \"0 3 * * *\"\n",
			"environments.pr.services[0].schedule"},
		"not overridable": {"environments:\n  pr:\n    services:\n      - name: web\n        port: 81\n", "port: unknown field"},
	} {
		_, err := Parse([]byte(header + web + c.text))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v\nwant %q", name, err, c.want)
		}
	}
	_, err := Parse([]byte(header + "  - name: web\n    image: img:1\n    port: 80\n    watchPaths: [\"apps/**\", \"\"]\n"))
	if err == nil || !strings.Contains(err.Error(), "services[0].watchPaths[1]: a watch path must name something") {
		t.Errorf("empty watch path: %v", err)
	}
}

const focused = header + `
  - name: web
    image: registry.example.com/web:{{ .ShortCommit }}
    port: 8080
    watchPaths: ["apps/web/**"]
    env: {API: "{{ .Services.api.URL }}/v1"}
  - name: api
    image: registry.example.com/api:{{ .ShortCommit }}
    port: 9000
    watchPaths: ["apps/api/**"]
    env: {CACHE: "{{ if .Services.cache.URL }}{{ .Services.cache.URL }}{{ end }}"}
  - name: cache
    image: registry.example.com/cache:1
    port: 6379
    watchPaths: ["apps/cache/**"]
  - name: mail
    type: worker
    image: registry.example.com/mail:1
    watchPaths: ["apps/mail/**"]
    env: {LINK: "{{ .Services.web.PublicURL }}"}
`

func TestFocusedPreviewsRunWhatIsAffectedAndWhatItNeeds(t *testing.T) {
	nobody := func(string) bool { return false }
	changedEntry := strings.Replace(focused, "cache:1", "cache:2", 1)
	for name, c := range map[string]struct {
		text  string
		files []string
		asked string
		want  []string
	}{
		"nothing":                   {focused, []string{"README.md"}, "", []string{"api", "cache", "mail", "web"}},
		"a leaf":                    {focused, []string{"apps/cache/x"}, "", []string{"api", "mail", "web"}},
		"what it needs, in a chain": {focused, []string{"apps/web/x"}, "", []string{"mail"}},
		"a public address counts":   {focused, []string{"apps/mail/x"}, "", nil},
		"its entry in the file":     {changedEntry, []string{"deploy/stack.yaml"}, "", []string{"api", "mail", "web"}},
		"asked for":                 {focused, []string{"README.md"}, "api", []string{"mail", "web"}},
		"no watch paths":            {strings.Replace(focused, "    watchPaths: [\"apps/cache/**\"]\n", "", 1), []string{"README.md"}, "", []string{"api", "mail", "web"}},
	} {
		asked := nobody
		if c.asked != "" {
			asked = func(service string) bool { return service == c.asked }
		}
		preview := mustParse(t, c.text)
		production := mustParse(t, focused)
		if name == "no watch paths" {
			production = preview
		}
		got := Skipped(production, preview, Data{Commit: "0123456789abcdef", ShortCommit: "0123456"}, c.files, asked)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: skipped %v, want %v", name, got, c.want)
		}
	}
	// A service production does not have yet is new, whatever files changed.
	if got := Skipped(&v1alpha1.Stack{}, mustParse(t, focused), Data{}, nil, nobody); len(got) != 0 {
		t.Errorf("new services were skipped: %v", got)
	}
}

func TestRenderUsesEachServicesOwnCommitAndPublicAddress(t *testing.T) {
	env := &v1alpha1.Environment{}
	env.Name, env.Spec.Kind = "shop-pr-1", v1alpha1.KindPreview
	env.Spec.Commit = "bbbbbbbbbbbb"
	env.Spec.ServiceCommits = map[string]string{"api": "aaaaaaaaaaaa"}
	data := DataFor(env).WithPublicURLs(map[string]string{"web": "https://web.example.com"})
	out, err := Render(mustParse(t, focused), data)
	if err != nil {
		t.Fatal(err)
	}
	if got := out.Services[0].Image; got != "registry.example.com/web:bbbbbbb" {
		t.Errorf("web image = %s", got)
	}
	if got := out.Services[1].Image; got != "registry.example.com/api:aaaaaaa" {
		t.Errorf("api image = %s, want the commit it stays on", got)
	}
	if got := out.Services[3].Env["LINK"]; got != "https://web.example.com" {
		t.Errorf("LINK = %q", got)
	}
	if out, _ = Render(mustParse(t, focused), DataFor(env)); out.Services[3].Env["LINK"] != "" {
		t.Errorf("a service with no public address has %q", out.Services[3].Env["LINK"])
	}
}

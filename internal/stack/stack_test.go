package stack

import (
	"strings"
	"testing"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

const valid = `apiVersion: environments.farthershore.com/v1alpha1
kind: Stack
services:
  - name: web
    image: "registry.example.com/shop/web:{{ .Commit }}"
    port: 8080
    public: true
    healthPath: /healthz
    env:
      API_URL: "{{ .Services.api.URL }}"
      RELEASE: "{{ .Kind }}-{{ .ShortCommit }}-{{ .PullRequest }}-{{ .Environment }}"
    secretEnv: [SESSION_KEY]
    replicas: 3
    resources:
      requests: {cpu: 100m, memory: 64Mi}
    autoscaling: {min: 2, max: 6}
  - name: api
    image: registry.example.com/shop/api:1
    port: 9000
  - name: mailer
    type: worker
    image: registry.example.com/shop/mailer:1
    command: [/mailer]
    args: [--verbose]
  - name: nightly
    type: cron
    image: registry.example.com/shop/jobs:1
    schedule: "0 3 * * *"
`

func mustParse(t *testing.T, text string) *v1alpha1.Stack {
	t.Helper()
	s, err := Parse([]byte(text))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return s
}

func TestParseValidStackAppliesDefaults(t *testing.T) {
	s := mustParse(t, valid)
	if len(s.Services) != 4 {
		t.Fatalf("got %d services", len(s.Services))
	}
	web := s.Services[0]
	if web.Type != v1alpha1.ServiceWeb {
		t.Errorf("type defaulted to %q, want web", web.Type)
	}
	if web.Autoscaling.TargetCPU != 80 {
		t.Errorf("targetCPU defaulted to %d, want 80", web.Autoscaling.TargetCPU)
	}
	if got := web.Resources.Requests.Cpu().String(); got != "100m" {
		t.Errorf("cpu request = %s", got)
	}
	if s.Services[3].Type != v1alpha1.ServiceCron || s.Services[3].Schedule != "0 3 * * *" {
		t.Errorf("cron service parsed as %+v", s.Services[3])
	}
}

func TestParseReportsProblemsWithLines(t *testing.T) {
	cases := []struct {
		name, text, want string
	}{
		{"unknown field", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: web\n    imge: x\n    image: img:1\n    port: 80\n",
			"line 5: services[0].imge: unknown field"},
		{"unknown top-level field", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservces: []\nservices:\n  - {name: web, image: img:1, port: 80}\n",
			"line 3: servces: unknown field"},
		{"duplicate key", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: web\n    image: x\n    image: img:1\n    port: 80\n",
			"line 6: "},
		{"wrong type", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: web\n    image: img:1\n    port: eighty\n",
			"line 6: services.port: expected int32, found a string"},
		{"yaml 1.1 boolean", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: web\n    image: yes\n    port: 80\n",
			"line 5: services.image: expected string, found a bool"},
		{"broken yaml", "apiVersion: [\n", "line "},
		{"empty", "", "empty"},
		{"wrong version", "apiVersion: v2\nkind: Stack\nservices:\n  - {name: web, image: img:1, port: 80}\n",
			`line 1: apiVersion: must be "environments.farthershore.com/v1alpha1"`},
		{"wrong kind", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Deployment\nservices:\n  - {name: web, image: img:1, port: 80}\n",
			`line 2: kind: must be "Stack"`},
		{"no services", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\n", "at least one service"},
		{"web without port", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: web\n    image: img:1\n",
			"line 4: services[0].port: a web service needs a port"},
		{"bad name", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: Web_1\n    image: img:1\n    port: 1\n",
			"line 4: services[0].name:"},
		{"duplicate service", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - {name: a, image: img:1, port: 1}\n  - {name: a, image: img:1, port: 1}\n",
			`line 5: services[1].name: service "a" is defined twice`},
		{"cron without schedule", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: job\n    type: cron\n    image: img:1\n",
			"services[0].schedule: a cron service needs a schedule"},
		{"worker with port", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: w\n    type: worker\n    image: img:1\n    port: 80\n",
			"line 7: services[0].port: only web services have a port"},
		{"unknown type", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: w\n    type: daemon\n    image: img:1\n",
			`line 5: services[0].type: "daemon" is not one of web, worker, cron`},
		{"bad autoscaling", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: w\n    image: img:1\n    port: 1\n    resources: {requests: {cpu: 1}}\n    autoscaling: {min: 3, max: 2}\n",
			"line 8: services[0].autoscaling: needs 1 <= min <= max"},
		{"autoscaling without cpu request", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: w\n    image: img:1\n    port: 1\n    autoscaling: {min: 1, max: 2}\n",
			"needs resources.requests.cpu"},
		{"secret also in env", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: w\n    image: img:1\n    port: 1\n    env: {KEY: v}\n    secretEnv: [KEY]\n",
			`"KEY" is also set in env`},
		{"bad env name", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: w\n    image: img:1\n    port: 1\n    env:\n      \"MY KEY\": v\n",
			"line 8: services[0].env.MY KEY: not a valid environment variable name"},
		{"bad template", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: w\n    image: \"img:{{ .Commit\"\n    port: 1\n",
			"line 5: services[0].image: invalid template"},
		{"unknown template value", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: w\n    image: \"img:{{ .Branch }}\"\n    port: 1\n",
			"line 5: services[0].image: template cannot be filled in"},
		{"unknown service in template", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: w\n    image: img:1\n    port: 1\n    env:\n      PEER: \"{{ .Services.nope.URL }}\"\n",
			"line 8: services[0].env.PEER: template cannot be filled in"},
		{"services in image template", "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: w\n    image: \"{{ .Services.w.URL }}\"\n    port: 1\n",
			"line 5: services[0].image: template cannot be filled in"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.text))
			if err == nil {
				t.Fatal("expected an error")
			}
			if _, ok := err.(Problems); !ok {
				t.Fatalf("error is %T, want Problems", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestParseReportsEveryProblemAtOnce(t *testing.T) {
	_, err := Parse([]byte("apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n  - name: a\n    image: img:1\n  - name: b\n    type: cron\n    image: img:1\n"))
	if problems, _ := err.(Problems); len(problems) != 2 {
		t.Fatalf("got %v, want two problems", err)
	}
}

func TestRender(t *testing.T) {
	s := mustParse(t, valid)
	env := &v1alpha1.Environment{}
	env.Name = "shop-pr-12"
	env.Spec = v1alpha1.EnvironmentSpec{Kind: v1alpha1.KindPreview, PullRequest: 12, Commit: "0123456789abcdef0123456789abcdef01234567"}
	out, err := Render(s, DataFor(env))
	if err != nil {
		t.Fatal(err)
	}
	web := out.Services[0]
	if web.Image != "registry.example.com/shop/web:0123456789abcdef0123456789abcdef01234567" {
		t.Errorf("image = %q", web.Image)
	}
	if web.Env["API_URL"] != "http://api:9000" {
		t.Errorf("API_URL = %q", web.Env["API_URL"])
	}
	if web.Env["RELEASE"] != "Preview-0123456-12-shop-pr-12" {
		t.Errorf("RELEASE = %q", web.Env["RELEASE"])
	}
	if strings.Contains(s.Services[0].Image, "0123456") {
		t.Error("Render changed its input")
	}
}

func TestDiff(t *testing.T) {
	from := mustParse(t, valid)
	to := from.DeepCopy()
	to.Services = to.Services[:3] // nightly removed
	to.Services[0].Env["NEW"] = "1"
	delete(to.Services[0].Env, "RELEASE")
	to.Services[0].Port = 8081
	to.Services[1].Image = "registry.example.com/shop/api:2"
	two := int32(2)
	to.Services[2].Replicas = &two
	to.Services = append(to.Services, v1alpha1.Service{Name: "cache", Type: v1alpha1.ServiceWeb, Image: "cache:1", Port: 6379})

	changes := Diff(from, to)
	got := map[string]Change{}
	var order []string
	for _, c := range changes {
		got[c.Service] = c
		order = append(order, c.Service)
	}
	if strings.Join(order, ",") != "api,cache,mailer,nightly,web" {
		t.Fatalf("changes for %v", order)
	}
	if got["cache"].Type != Added || got["nightly"].Type != Removed {
		t.Errorf("added/removed wrong: %+v", changes)
	}
	if f := got["api"].Fields; len(f) != 1 || f[0] != (FieldChange{Field: "image", From: "registry.example.com/shop/api:1", To: "registry.example.com/shop/api:2"}) {
		t.Errorf("api fields = %+v", f)
	}
	if f := got["mailer"].Fields; len(f) != 1 || f[0] != (FieldChange{Field: "replicas", From: "", To: "2"}) {
		t.Errorf("mailer fields = %+v", f)
	}
	var webFields []string
	for _, f := range got["web"].Fields {
		webFields = append(webFields, f.Field)
	}
	if strings.Join(webFields, ",") != "port,env.NEW,env.RELEASE" {
		t.Errorf("web fields = %v", webFields)
	}
	if len(Diff(from, from.DeepCopy())) != 0 {
		t.Error("a stack differs from its copy")
	}
	if c := Diff(nil, from); len(c) != 4 || c[0].Type != Added {
		t.Errorf("diff from nothing = %+v", c)
	}
}

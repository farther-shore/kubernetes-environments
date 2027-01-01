//go:build e2e

// Package e2e runs the operator for real: installed from its Helm chart into
// a cluster, following a repository on a fake Git host that runs in the same
// cluster. hack/e2e.sh prepares the cluster and the fake and then runs this.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/controller"
	"github.com/farther-shore/kubernetes-environments/test/fakegit"
)

const (
	operatorNamespace = "environments-system"
	owner, repo       = "acme", "shop"
	stackFile         = "deploy/stack.yaml"
)

var (
	ctx        = context.Background()
	k8s        client.Client
	adminURL   = os.Getenv("E2E_FAKEGIT_ADMIN_URL")
	serviceImg = os.Getenv("E2E_SERVICE_IMAGE")
)

func TestEndToEnd(t *testing.T) {
	for _, name := range []string{"E2E_FAKEGIT_ADMIN_URL", "E2E_FAKEGIT_CLUSTER_URL", "E2E_IMAGE", "E2E_SERVICE_IMAGE", "E2E_CHART",
		"E2E_FAKES_ADMIN_URL", "E2E_FAKES_CLUSTER_URL", "E2E_CONNECTOR_IMAGE", "E2E_TOOL_IMAGE"} {
		if os.Getenv(name) == "" {
			t.Skipf("%s is not set; run this test through hack/e2e.sh", name)
		}
	}
	var err error
	if k8s, err = client.New(ctrl.GetConfigOrDie(), client.Options{Scheme: controller.Scheme()}); err != nil {
		t.Fatal(err)
	}

	// A repository with main and two pull requests whose stack files differ:
	// #1 adds a service, #2 changes one.
	web := service("web", 8080, "")
	mailer := worker("mailer")
	mainSHA := admin(t, "commit", map[string]any{"branch": "main", "files": stack(web, mailer)})
	release(t, repo) // production runs the newest release
	pr1SHA := admin(t, "pulls", fakegit.PullRequest{Number: 1, Files: stack(web, mailer, service("cache", 8081, ""))})
	pr2SHA := admin(t, "pulls", fakegit.PullRequest{Number: 2, Files: stack(service("web", 8080, "      GREETING: hello\n"), mailer)})

	// Setting up the operator and the first project is one helm install.
	image := os.Getenv("E2E_IMAGE")
	tag := image[strings.LastIndex(image, ":")+1:]
	run(t, "helm", "install", "kubernetes-environments", os.Getenv("E2E_CHART"),
		"--namespace", operatorNamespace, "--create-namespace", "--wait", "--timeout", "3m",
		"--set", "image.repository="+strings.TrimSuffix(image, ":"+tag), "--set", "image.tag="+tag,
		"--set", "project.create=true",
		"--set", "project.repository.owner="+owner, "--set", "project.repository.name="+repo,
		"--set", "project.repository.apiURL="+os.Getenv("E2E_FAKEGIT_CLUSTER_URL"),
		"--set", "project.token=e2e-token",
		"--set", "project.spec.pollInterval=10s",
		// For the phases (phases_test.go): the stand-in connector, the fake
		// Farther Shore API, and leave for the operator's own pods to reach
		// the two fakes, which live inside this cluster.
		"--set", "connection.image="+os.Getenv("E2E_CONNECTOR_IMAGE"),
		"--set", "connection.apiURL="+os.Getenv("E2E_FAKES_CLUSTER_URL")+"/platform",
		"--set-json", `networkPolicy.extraEgress=[{"namespace":"fakes","ports":[8080]},{"namespace":"fakegit","ports":[8080]}]`,
		// The fake Git host and providers live inside this cluster and
		// speak plain http. A real installation needs none of the three:
		// the operator refuses such addresses unless it is told otherwise.
		"--set", "apiURLs.allowInsecure=true",
		"--set-json", `apiURLs.allowedHosts=["fakegit.fakegit.svc","fakes.fakes.svc"]`,
		"--set-json", `networkPolicy.operator.extraEgress=[{"namespace":"fakes","ports":[8080]},{"namespace":"fakegit","ports":[8080]}]`)

	t.Run("production and each pull request get their own environment", func(t *testing.T) {
		production := waitReady(t, "shop-production", mainSHA, 2)
		if production.Spec.Kind != v1alpha1.KindProduction {
			t.Errorf("kind = %s", production.Spec.Kind)
		}
		waitReady(t, "shop-pr-1", pr1SHA, 3)
		waitReady(t, "shop-pr-2", pr2SHA, 2)

		for namespace, want := range map[string][]string{
			"shop-production": {"mailer", "web"}, "shop-pr-1": {"cache", "mailer", "web"}, "shop-pr-2": {"mailer", "web"},
		} {
			if got := deploymentNames(t, namespace); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Errorf("deployments in %s = %v, want %v", namespace, got, want)
			}
		}
		// The service a pull request adds exists in that pull request's environment only.
		var all appsv1.DeploymentList
		if err := k8s.List(ctx, &all, client.MatchingLabels{v1alpha1.LabelService: "cache"}); err != nil {
			t.Fatal(err)
		}
		if len(all.Items) != 1 || all.Items[0].Namespace != "shop-pr-1" {
			t.Errorf("the added service runs in %d places, want only shop-pr-1", len(all.Items))
		}
		// Each environment runs its own branch's configuration, with templates filled in.
		if got := kubectl(t, "-n", "shop-pr-2", "exec", "deploy/web", "--", "/agnhost", "connect", "web:8080", "--timeout=5s"); got != "" {
			t.Errorf("a service cannot reach its own environment: %s", got)
		}
		env := containerEnv(t, "shop-pr-2", "web")
		if env["GREETING"] != "hello" || env["COMMIT"] != pr2SHA[:7] || env["PEER_URL"] != "http://web:8080" {
			t.Errorf("pull request 2 web env = %v", env)
		}
		if env := containerEnv(t, "shop-production", "web"); env["GREETING"] != "" || env["COMMIT"] != mainSHA[:7] {
			t.Errorf("production web env = %v", env)
		}
	})

	t.Run("environments cannot reach each other", func(t *testing.T) {
		var policy networkingv1.NetworkPolicy
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "shop-pr-1", Name: "environment-isolation"}, &policy); err != nil {
			t.Fatalf("no NetworkPolicy in the environment namespace: %v", err)
		}
		if !networkPoliciesEnforced(t) {
			t.Skip("this cluster's network plugin does not enforce NetworkPolicy; the policy exists but traffic cannot be tested")
		}
		connect := func(from, to string) string {
			out, _ := exec.Command("kubectl", "-n", from, "exec", "deploy/web", "--", "/agnhost", "connect", to, "--timeout=3s").CombinedOutput()
			return strings.TrimSpace(string(out))
		}
		eventually(t, time.Minute, "same-namespace traffic to work", func() error {
			if out := connect("shop-pr-1", "cache:8081"); out != "" {
				return fmt.Errorf("pr-1 web -> pr-1 cache: %s", out)
			}
			return nil
		})
		for _, pair := range [][2]string{
			{"shop-pr-2", "web.shop-pr-1.svc.cluster.local:8080"},
			{"shop-pr-1", "web.shop-production.svc.cluster.local:8080"},
			{"shop-production", "cache.shop-pr-1.svc.cluster.local:8081"},
			{"shop-pr-1", "fakegit.fakegit.svc.cluster.local:8080"},
		} {
			if out := connect(pair[0], pair[1]); !strings.Contains(out, "TIMEOUT") {
				t.Errorf("%s reached %s (%q); cross-namespace traffic must be denied", pair[0], pair[1], out)
			}
		}
	})

	t.Run("pull requests carry a comment and commit statuses", func(t *testing.T) {
		eventually(t, time.Minute, "reports on the fake Git host", func() error {
			st := state(t)
			for sha, contexts := range map[string][]string{
				pr1SHA: {controller.StatusDeploy, controller.StatusPromotion}, pr2SHA: {controller.StatusDeploy, controller.StatusPromotion}, mainSHA: {controller.StatusDeploy},
			} {
				for _, statusContext := range contexts {
					if got, _ := st.Latest(sha, statusContext); got.State != "success" {
						return fmt.Errorf("%s on %.7s is %q (%s)", statusContext, sha, got.State, got.Description)
					}
				}
			}
			for number, fragments := range map[int][]string{
				1: {"Preview environment `shop-pr-1`", "**Ready**", "| `cache` | ✅ |", "`cache` is added"},
				2: {"Preview environment `shop-pr-2`", "`web` changes", "`env.GREETING`: _unset_ → `hello`"},
			} {
				if len(st.Comments[number]) != 1 {
					return fmt.Errorf("pull request %d has %d comments, want 1", number, len(st.Comments[number]))
				}
				for _, fragment := range fragments {
					if !strings.Contains(st.Comments[number][0], fragment) {
						return fmt.Errorf("comment on pull request %d lacks %q:\n%s", number, fragment, st.Comments[number][0])
					}
				}
			}
			return nil
		})
		st := state(t)
		if first, _ := firstStatus(st, pr1SHA, controller.StatusDeploy); first.State != "pending" {
			t.Errorf("the first deploy status was %q, want pending before success", first.State)
		}
		t.Logf("comment on pull request 1:\n%s", st.Comments[1][0])
	})

	var mergedSHA string
	t.Run("merging deletes the preview, and the next release brings the stack to production", func(t *testing.T) {
		mergedSHA = admin(t, "pulls/1/merge", nil)
		syncNow(t)
		waitGone(t, "shop-pr-1")
		if production, err := getEnvironment("shop-production"); err != nil || production.Spec.Commit != mainSHA {
			t.Errorf("after the merge production = %+v, %v; want it to stay at commit %.7s", production, err, mainSHA)
		}
		release(t, repo)
		syncNow(t)
		waitReady(t, "shop-production", mergedSHA, 3)
		if got := deploymentNames(t, "shop-production"); strings.Join(got, ",") != "cache,mailer,web" {
			t.Errorf("production deployments = %v", got)
		}
		waitGone(t, "shop-pr-1")
		if _, err := getEnvironment("shop-pr-2"); err != nil {
			t.Errorf("the other pull request's environment must stay: %v", err)
		}
	})

	t.Run("a service removed from main is kept in production, labelled orphaned", func(t *testing.T) {
		trimmed := admin(t, "commit", map[string]any{"branch": "main", "files": stack(web, service("cache", 8081, ""))})
		release(t, repo)
		syncNow(t)
		eventually(t, 2*time.Minute, "mailer to be orphaned", func() error {
			env, err := getEnvironment("shop-production")
			if err != nil {
				return err
			}
			if env.Spec.Commit != trimmed || strings.Join(env.Status.OrphanedServices, ",") != "mailer" || len(env.Status.Services) != 2 {
				return fmt.Errorf("commit %.7s, orphaned %v, services %d", env.Spec.Commit, env.Status.OrphanedServices, len(env.Status.Services))
			}
			return nil
		})
		var mailer appsv1.Deployment
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "shop-production", Name: "mailer"}, &mailer); err != nil {
			t.Fatalf("the removed service was deleted: %v", err)
		}
		if mailer.Labels[v1alpha1.LabelOrphaned] != "true" || mailer.Status.AvailableReplicas != 1 {
			t.Errorf("orphan: label=%q available=%d", mailer.Labels[v1alpha1.LabelOrphaned], mailer.Status.AvailableReplicas)
		}
		waitReady(t, "shop-production", trimmed, 2)
	})

	t.Run("closing a pull request deletes its environment", func(t *testing.T) {
		admin(t, "pulls/2/close", nil)
		syncNow(t)
		waitGone(t, "shop-pr-2")
		var envs v1alpha1.EnvironmentList
		if err := k8s.List(ctx, &envs); err != nil {
			t.Fatal(err)
		}
		if len(envs.Items) != 1 || envs.Items[0].Name != "shop-production" {
			t.Errorf("%d environments remain, want only production", len(envs.Items))
		}
	})

	t.Run("a focused preview runs what the pull request affects, and a push restarts only what it changes", func(t *testing.T) {
		watched := func(name string, port int) string {
			return service(name, port, fmt.Sprintf("    watchPaths: [\"apps/%s/**\"]\n", name))
		}
		files := func(web, cache string) map[string]string {
			out := stack(watched("web", 8080), watched("cache", 8081), watched("docs", 8082))
			out["apps/web/main"], out["apps/cache/main"], out["apps/docs/main"] = web, cache, "1"
			return out
		}
		kubectl(t, "-n", operatorNamespace, "patch", "project", repo, "--type=merge", "-p", `{"spec":{"previews":{"focused":true}}}`)
		main := admin(t, "commit", map[string]any{"branch": "main", "files": files("1", "1")})
		release(t, repo)
		syncNow(t)
		waitReady(t, "shop-production", main, 3)

		first := admin(t, "pulls", fakegit.PullRequest{Number: 5, Files: files("1", "2")})
		syncNow(t)
		waitReady(t, "shop-pr-5", first, 2)
		// The cache is changed, it refers to web, and nothing needs docs.
		if got := deploymentNames(t, "shop-pr-5"); strings.Join(got, ",") != "cache,web" {
			t.Fatalf("deployments = %v, want cache and web", got)
		}
		podOf := func(name string) string {
			return kubectl(t, "-n", "shop-pr-5", "get", "pods", "-l", v1alpha1.LabelService+"="+name,
				"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.uid}")
		}
		cachePod := podOf("cache")

		second := admin(t, "pulls", fakegit.PullRequest{Number: 5, Files: files("2", "2")})
		syncNow(t)
		waitReady(t, "shop-pr-5", second, 2)
		if web, cache := containerEnv(t, "shop-pr-5", "web")["COMMIT"], containerEnv(t, "shop-pr-5", "cache")["COMMIT"]; web != second[:7] || cache != first[:7] {
			t.Errorf("web runs %s and cache %s, want %.7s and %.7s", web, cache, second, first)
		}
		if got := podOf("cache"); cachePod == "" || got != cachePod {
			t.Errorf("the push does not touch the cache, and its pod was replaced: %q, then %q", cachePod, got)
		}
		eventually(t, time.Minute, "the comment to say so", func() error {
			comments := state(t).Comments[5]
			for _, fragment := range []string{"does not affect them: `docs`", "✅ on `" + first[:7] + "`: nothing it watches changed since"} {
				if len(comments) != 1 || !strings.Contains(comments[0], fragment) {
					return fmt.Errorf("no %q in %q", fragment, comments)
				}
			}
			return nil
		})
		admin(t, "pulls/5/close", nil)
		syncNow(t)
		waitGone(t, "shop-pr-5")
		kubectl(t, "-n", operatorNamespace, "patch", "project", repo, "--type=merge", "-p", `{"spec":{"previews":{"focused":null}}}`)
	})

	t.Run("only the operator creates environments or changes what they deploy", func(t *testing.T) {
		// By hand, an Environment could name any Project and so receive its
		// secrets. The chart's admission policy refuses that.
		forged := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "forged"},
			Spec: v1alpha1.EnvironmentSpec{
				ProjectRef: v1alpha1.ProjectReference{Namespace: operatorNamespace, Name: repo},
				Kind:       v1alpha1.KindPreview, PullRequest: 99, Commit: mainSHA,
				Stack: v1alpha1.Stack{Services: []v1alpha1.Service{{Name: "grab", Image: os.Getenv("E2E_SERVICE_IMAGE"), Type: v1alpha1.ServiceWorker}}},
			},
		}
		if err := k8s.Create(ctx, forged); err == nil || !strings.Contains(err.Error(), "Environments are created by the environments operator") {
			_ = k8s.Delete(ctx, forged)
			t.Errorf("creating an Environment by hand: %v, want it refused", err)
		}
		env, err := getEnvironment("shop-production")
		if err != nil {
			t.Fatal(err)
		}
		changed := env.DeepCopy()
		changed.Spec.Stack.Services[0].Image = "registry.example.com/other:1"
		if err := k8s.Patch(ctx, changed, client.MergeFrom(env)); err == nil || !strings.Contains(err.Error(), "written by the environments operator") {
			t.Errorf("changing an Environment's spec by hand: %v, want it refused", err)
		}
		// What people are meant to do still works: pause it, resume it.
		kubectl(t, "annotate", "environment", "shop-production", v1alpha1.AnnotationSuspend+"=true")
		kubectl(t, "annotate", "environment", "shop-production", v1alpha1.AnnotationSuspend+"-")
	})

	t.Run("staging follows its own branch and lends previews its values", func(t *testing.T) {
		asks := service("web", 8080, "    secretEnv: [STRIPE_KEY]\n")
		head := admin(t, "commit", map[string]any{"branch": "staging", "files": stack(asks)})
		kubectl(t, "-n", operatorNamespace, "patch", "project", repo, "--type=merge", "-p",
			`{"spec":{"environments":[{"name":"staging","branch":"staging"}],"previews":{"reference":"staging"}}}`)
		admin(t, "pulls", fakegit.PullRequest{Number: 6, Files: stack(asks)})
		syncNow(t)
		// Both wait for the value, and both say to put it into staging.
		for _, name := range []string{"shop-staging", "shop-pr-6"} {
			eventually(t, 2*time.Minute, name+" to ask for the value", func() error {
				env, err := getEnvironment(name)
				if err != nil {
					return err
				}
				for _, c := range env.Status.Conditions {
					if c.Type == v1alpha1.ConditionSecretsMissing && strings.Contains(c.Message, `needs STRIPE_KEY: add them to a Secret named "web" in namespace "shop-staging"`) {
						return nil
					}
				}
				return fmt.Errorf("conditions: %+v", env.Status.Conditions)
			})
		}
		// One Secret, once, serves staging and every preview.
		kubectl(t, "-n", "shop-staging", "create", "secret", "generic", "web", "--from-literal=STRIPE_KEY=sk_test", "--from-literal=UNASKED=x")
		waitReady(t, "shop-staging", head, 1)
		eventually(t, 2*time.Minute, "the value in both environments", func() error {
			for _, name := range []string{"shop-staging", "shop-pr-6"} {
				if got := podEnv(t, name, "STRIPE_KEY"); got != "sk_test" {
					return fmt.Errorf("STRIPE_KEY in %s = %q", name, got)
				}
			}
			return nil
		})
		if keys := kubectl(t, "-n", "shop-pr-6", "get", "secret", "reference-web", "-o", "jsonpath={.data}"); strings.Contains(keys, "UNASKED") {
			t.Errorf("the preview was given more than it asks for: %s", keys)
		}
		eventually(t, time.Minute, "staging's own status", func() error {
			if got, _ := state(t).Latest(head, controller.StatusDeploy+"/staging"); got.State != "success" {
				return fmt.Errorf("%+v", got)
			}
			return nil
		})

		admin(t, "pulls/6/close", nil)
		kubectl(t, "-n", operatorNamespace, "patch", "project", repo, "--type=merge", "-p", `{"spec":{"environments":null,"previews":{"reference":null}}}`)
		syncNow(t)
		waitGone(t, "shop-pr-6")
		waitGone(t, "shop-staging")
		if _, err := getEnvironment("shop-production"); err != nil {
			t.Errorf("production: %v", err)
		}
	})

	t.Run("the operator runs locked down", func(t *testing.T) {
		var pods corev1.PodList
		if err := k8s.List(ctx, &pods, client.InNamespace(operatorNamespace), client.MatchingLabels{"app.kubernetes.io/name": "kubernetes-environments"}); err != nil || len(pods.Items) == 0 {
			t.Fatalf("operator pod: %v", err)
		}
		pod := pods.Items[0]
		sc := pod.Spec.Containers[0].SecurityContext
		if sc == nil || !*sc.ReadOnlyRootFilesystem || *sc.AllowPrivilegeEscalation || len(sc.Capabilities.Drop) != 1 || !*pod.Spec.SecurityContext.RunAsNonRoot {
			t.Errorf("operator security context = %+v", sc)
		}
		if restarts := pod.Status.ContainerStatuses[0].RestartCount; restarts != 0 {
			t.Errorf("the operator restarted %d times", restarts)
		}
		if logs := kubectl(t, "-n", operatorNamespace, "logs", "deploy/kubernetes-environments"); strings.Contains(logs, "forbidden") {
			t.Errorf("the operator was denied something its role should allow:\n%s", grep(logs, "forbidden"))
		}
	})
}

// ---- the repository ----

func stack(services ...string) map[string]string {
	return map[string]string{stackFile: "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n" + strings.Join(services, "")}
}

func service(name string, port int, extraEnv string) string {
	return fmt.Sprintf(`  - name: %s
    image: %s
    args: [netexec, --http-port=%d]
    port: %d
    healthPath: /healthz
    env:
      COMMIT: "{{ .ShortCommit }}"
      PEER_URL: "{{ .Services.web.URL }}"
%s`, name, serviceImg, port, port, extraEnv)
}

func worker(name string) string {
	return fmt.Sprintf("  - name: %s\n    type: worker\n    image: %s\n    args: [pause]\n", name, serviceImg)
}

// admin calls one of the fake Git host's test controls and returns the
// commit SHA it answers with.
func admin(t *testing.T, action string, body any) string {
	t.Helper()
	return adminOf(t, repo, action, body)
}

// release publishes a release of the newest commit of a repository's main branch.
func release(t *testing.T, repo string) {
	t.Helper()
	released++
	adminOf(t, repo, "releases", fakegit.Release{Tag: fmt.Sprintf("v%d", released)})
}

// released numbers the releases.
var released int

func adminOf(t *testing.T, repo, action string, body any) string {
	t.Helper()
	data, _ := json.Marshal(body)
	resp, err := http.Post(fmt.Sprintf("%s/_admin/repos/%s/%s/%s", adminURL, owner, repo, action), "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fake Git host: %s: %s", action, answer)
	}
	var out struct {
		SHA string `json:"sha"`
	}
	_ = json.Unmarshal(answer, &out)
	return out.SHA
}

func state(t *testing.T) fakegit.State {
	t.Helper()
	return stateOf(t, repo)
}

func stateOf(t *testing.T, repo string) fakegit.State {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("%s/_admin/repos/%s/%s/state", adminURL, owner, repo))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var st fakegit.State
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

func firstStatus(st fakegit.State, sha, statusContext string) (fakegit.Status, bool) {
	for _, s := range st.Statuses[sha] {
		if s.Context == statusContext {
			return s, true
		}
	}
	return fakegit.Status{}, false
}

// ---- the cluster ----

func eventually(t *testing.T, timeout time.Duration, what string, check func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var err error
	for time.Now().Before(deadline) {
		if err = check(); err == nil {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("timed out waiting for %s: %v", what, err)
}

func getEnvironment(name string) (*v1alpha1.Environment, error) {
	env := &v1alpha1.Environment{}
	return env, k8s.Get(ctx, client.ObjectKey{Name: name}, env)
}

// waitReady waits until an environment runs a commit with all its services up.
func waitReady(t *testing.T, name, sha string, services int) *v1alpha1.Environment {
	t.Helper()
	var env *v1alpha1.Environment
	eventually(t, 4*time.Minute, name+" to be Ready at "+sha[:7], func() error {
		var err error
		if env, err = getEnvironment(name); err != nil {
			return err
		}
		if env.Spec.Commit != sha || env.Status.ObservedCommit != sha || env.Status.Phase != v1alpha1.PhaseReady || len(env.Status.Services) != services {
			conditions, _ := json.Marshal(env.Status.Conditions)
			return fmt.Errorf("commit %.7s (observed %.7s), phase %s, %d services; %s",
				env.Spec.Commit, env.Status.ObservedCommit, env.Status.Phase, len(env.Status.Services), conditions)
		}
		if env.Status.Namespace != name {
			return fmt.Errorf("namespace = %q", env.Status.Namespace)
		}
		return nil
	})
	return env
}

func waitGone(t *testing.T, name string) {
	t.Helper()
	eventually(t, 3*time.Minute, name+" and its namespace to be deleted", func() error {
		if _, err := getEnvironment(name); !apierrors.IsNotFound(err) {
			return fmt.Errorf("environment still there (%v)", err)
		}
		if err := k8s.Get(ctx, client.ObjectKey{Name: name}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
			return fmt.Errorf("namespace still there (%v)", err)
		}
		return nil
	})
}

// syncNow asks the operator to poll the Git host without waiting for the interval.
func syncNow(t *testing.T) {
	t.Helper()
	kubectl(t, "-n", operatorNamespace, "annotate", "project", repo, "--overwrite",
		v1alpha1.AnnotationSyncRequested+"="+fmt.Sprint(time.Now().UnixNano()))
}

func deploymentNames(t *testing.T, namespace string) []string {
	t.Helper()
	var list appsv1.DeploymentList
	if err := k8s.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range list.Items { // the API lists by name
		names = append(names, d.Name)
	}
	return names
}

func containerEnv(t *testing.T, namespace, deployment string) map[string]string {
	t.Helper()
	var d appsv1.Deployment
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: deployment}, &d); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, e := range d.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	return env
}

// networkPoliciesEnforced finds out whether the cluster's network plugin
// enforces NetworkPolicy at all, with a canary: a pod behind a deny-all
// policy that nothing should be able to reach.
func networkPoliciesEnforced(t *testing.T) bool {
	t.Helper()
	const namespace = "netpol-canary"
	if err := k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = k8s.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}) }()
	for _, name := range []string{"target", "probe"} {
		kubectl(t, "-n", namespace, "run", name, "--image="+serviceImg, "--labels=role="+name, "--", "netexec", "--http-port=8080")
	}
	kubectl(t, "-n", namespace, "wait", "--for=condition=Ready", "pod/target", "pod/probe", "--timeout=120s")
	ip := kubectl(t, "-n", namespace, "get", "pod", "target", "-o", "jsonpath={.status.podIP}")
	reach := func() bool {
		return exec.Command("kubectl", "-n", namespace, "exec", "probe", "--", "/agnhost", "connect", ip+":8080", "--timeout=2s").Run() == nil
	}
	if !reach() {
		t.Fatal("canary pods cannot talk even without a policy; the cluster network is broken")
	}
	deny := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "deny-all"},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"role": "target"}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		},
	}
	if err := k8s.Create(ctx, deny); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 15; i++ { // give the plugin a moment to program the policy
		if !reach() {
			return true
		}
		time.Sleep(2 * time.Second)
	}
	return false
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func kubectl(t *testing.T, args ...string) string {
	t.Helper()
	return run(t, "kubectl", args...)
}

func grep(text, fragment string) string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, fragment) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

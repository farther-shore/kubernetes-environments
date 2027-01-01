//go:build e2e

package e2e

import (
	"bytes"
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
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/naming"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
	"github.com/farther-shore/kubernetes-environments/test/fakeplatform"
)

// TestPhases runs after TestEndToEnd, on the operator it installed. A second
// Project, in a namespace of its own and with a business of its own, uses
// two phases together:
//
//   - database: the fake Neon API;
//   - connection: the stand-in connector against the fake Farther Shore API,
//     as a relay in the preview and on a shared network in production.
const (
	team        = "team-api"
	apiRepo     = "api"
	businessKey = "fsk_e2e_api"
	connectors  = "environments-connectors"
)

var (
	fakesAdminURL   = os.Getenv("E2E_FAKES_ADMIN_URL")
	fakesClusterURL = os.Getenv("E2E_FAKES_CLUSTER_URL")
)

func TestPhases(t *testing.T) {
	if fakesAdminURL == "" || k8s == nil {
		t.Skip("run this test through hack/e2e.sh, after TestEndToEnd")
	}
	production := naming.EnvironmentName(operatorNamespace, team, apiRepo, v1alpha1.KindProduction, 0)
	preview := naming.EnvironmentName(operatorNamespace, team, apiRepo, v1alpha1.KindPreview, 1)

	// What exists outside the cluster: the business, its preview
	// environment, a private network, and a database with a main branch.
	fakes(t, "POST", "/platform/_admin/businesses", map[string]string{"slug": "api", "key": businessKey}, nil)
	fakes(t, "POST", "/platform/_admin/environments", map[string]string{"business": "api", "name": "pr-1"}, nil)
	fakes(t, "POST", "/platform/_admin/networks", map[string]string{"id": "net_e2e", "name": "e2e"}, nil)
	fakes(t, "POST", "/db/_admin/neon/projects", map[string]string{"id": "orders", "defaultBranch": "main"}, nil)

	files := stack(service("web", 8080, ""))
	mainSHA := adminOf(t, apiRepo, "commit", map[string]any{"branch": "main", "files": files})
	release(t, apiRepo)
	prSHA := adminOf(t, apiRepo, "pulls", map[string]any{"number": 1, "files": files})

	apply(t, fmt.Sprintf(`
apiVersion: v1
kind: Namespace
metadata: {name: %[1]s}
---
apiVersion: v1
kind: Secret
metadata: {namespace: %[1]s, name: git}
stringData: {token: e2e-token}
---
apiVersion: v1
kind: Secret
metadata: {namespace: %[1]s, name: farthershore}
stringData: {FS_SECRET_KEY: %[2]s}
---
apiVersion: v1
kind: Secret
metadata: {namespace: %[1]s, name: farthershore-previews}
stringData: {FS_SECRET_KEY: %[2]s}
---
apiVersion: v1
kind: Secret
metadata: {namespace: %[1]s, name: neon}
stringData: {token: neon-token}
---
apiVersion: environments.farthershore.com/v1alpha1
kind: DatabaseBinding
metadata: {namespace: %[1]s, name: orders}
spec:
  provider: neon
  apiURL: %[3]s/db/neon/api/v2
  credentialsSecretRef: {name: neon}
  neon: {projectID: orders, database: app, role: app}
  previews: {create: true}
---
apiVersion: environments.farthershore.com/v1alpha1
kind: Project
metadata: {namespace: %[1]s, name: %[4]s}
spec:
  repository:
    owner: %[5]s
    name: %[4]s
    apiURL: %[6]s
    credentialsSecretRef: {name: git}
  stackFile: %[7]s
  pollInterval: 10s
  production: {removalPolicy: Delete}
  business:
    slug: api
    secretKeyRef: {name: farthershore}
    # Previews run pull request code: they get a key only when one is
    # named for them. (The fake has one key per business.)
    previewSecretKeyRef: {name: farthershore-previews}
  phases:
    database:
      bindingRef: {name: orders}
    connection:
      backends:
        - {backend: api, service: web}
      network:
        name: e2e
        id: net_e2e
        enrollmentTokenSecretRef: {name: e2e-enrollment}
`, team, businessKey, fakesClusterURL, apiRepo, owner, os.Getenv("E2E_FAKEGIT_CLUSTER_URL"), stackFile))

	var previewBranch fakedb.NeonBranch
	t.Run("a preview gets its own database branch and a relay", func(t *testing.T) {
		waitReady(t, preview, prSHA, 1)

		// Database: a branch was created for the pull request, and the pods
		// have that branch's connection string.
		var db fakedb.State
		fakes(t, "GET", "/db/_admin/state", nil, &db)
		var found bool
		if previewBranch, found = db.NeonBranch("orders", "preview/"+preview); !found {
			t.Fatalf("no Neon branch for the preview: %+v", db.Neon["orders"])
		}
		if url := podEnv(t, preview, "DATABASE_URL"); !strings.Contains(url, previewBranch.ID) || !strings.Contains(url, "-pooler") {
			t.Errorf("the preview's pods do not have their branch's pooled URL (branch %s)", previewBranch.ID)
		}

		// Connection: one relay per mapped backend, connected for this environment.
		eventually(t, time.Minute, "the fake platform to see the relay", func() error {
			for _, relay := range platformState(t).Relays {
				if relay.Business == "api" && relay.Backend == "api" && relay.Environment == "pr-1" && relay.Connected && relay.Target == "http://web:8080" {
					return nil
				}
			}
			return fmt.Errorf("relays = %+v", platformState(t).Relays)
		})
		pods := podsOf(t, preview, "connector")
		if len(pods) != 1 || !ready(pods[0]) {
			t.Errorf("relay pods = %d, want one that is Ready", len(pods))
		}
		// The business key reached this environment only as a copy from the
		// Project's own namespace.
		copied := &corev1.Secret{}
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: preview, Name: v1alpha1.BusinessSecretName}, copied); err != nil || string(copied.Data["FS_SECRET_KEY"]) != businessKey {
			t.Errorf("business key copy: %v", err)
		}
	})

	var sharedName string
	t.Run("production waits for its connector to be enrolled, then registers its rule", func(t *testing.T) {
		// The connector made a key and the operator says how to enroll it.
		var public string
		eventually(t, 3*time.Minute, "the connector's public key", func() error {
			var list corev1.ConfigMapList
			if err := k8s.List(ctx, &list, client.InNamespace(connectors)); err != nil {
				return err
			}
			for _, cm := range list.Items {
				if cm.Data["network"] == "e2e" && cm.Data["tenant"] == team && cm.Data["machine.pub"] != "" {
					public, sharedName = cm.Data["machine.pub"], strings.TrimSuffix(cm.Name, "-key")
					return nil
				}
			}
			return fmt.Errorf("no public key among %d ConfigMaps", len(list.Items))
		})
		eventually(t, time.Minute, "the instructions", func() error {
			env, err := getEnvironment(production)
			if err != nil {
				return err
			}
			for _, c := range env.Status.Conditions {
				if c.Type == v1alpha1.ConditionPhasesReady && strings.Contains(c.Message, "farthershore networks enrollments create --network net_e2e --machine-public-key machine.pub") &&
					strings.Contains(c.Message, "kubectl -n "+team+" create secret generic e2e-enrollment") {
					return nil
				}
			}
			conditions, _ := json.Marshal(env.Status.Conditions)
			return fmt.Errorf("conditions: %s", conditions)
		})
		// Nothing of production is deployed before its connection is ready.
		if names := deploymentNames(t, production); len(names) != 0 {
			t.Errorf("production deployed %v before its phases were ready", names)
		}

		// What a person does: create an enrollment for that key and store it.
		fakes(t, "POST", "/platform/_admin/enrollments", map[string]any{"network": "net_e2e", "token": "enroll-e2e", "machinePublicKey": public, "ttlSeconds": 600}, nil)
		kubectl(t, "-n", team, "create", "secret", "generic", "e2e-enrollment", `--from-literal=enrollment={"enrollmentToken":"enroll-e2e"}`)

		waitReady(t, production, mainSHA, 1)

		// One shared connector, two replicas, each with the saved credential.
		shared := &appsv1.Deployment{}
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: connectors, Name: sharedName}, shared); err != nil {
			t.Fatal(err)
		}
		eventually(t, 2*time.Minute, "both replicas of the shared connector", func() error {
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(shared), shared); err != nil {
				return err
			}
			if shared.Status.AvailableReplicas != 2 {
				return fmt.Errorf("%d replicas available", shared.Status.AvailableReplicas)
			}
			for _, connector := range platformState(t).Connectors {
				if connector.Network == "net_e2e" && connector.Replicas >= 2 {
					return nil
				}
			}
			return fmt.Errorf("the platform sees %+v", platformState(t).Connectors)
		})

		// The rule sends the backend's production traffic to the Service, by
		// its full in-cluster name.
		want := fmt.Sprintf("http://web.%s.svc.cluster.local:8080", production)
		rules := platformState(t).Rules
		if len(rules) != 1 || rules[0].Business != "api" || rules[0].Environment != "production" || rules[0].Network != "net_e2e" || rules[0].Target != want {
			t.Errorf("rules = %+v, want one to %s", rules, want)
		}
		// Only the connector may reach that Service from outside the namespace.
		allow := &networkingv1.NetworkPolicy{}
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: production, Name: "allow-connector-web"}, allow); err != nil {
			t.Errorf("no policy admitting the connector: %v", err)
		}
		// Production has its own database branch.
		if url := podEnv(t, production, "DATABASE_URL"); url == "" || strings.Contains(url, previewBranch.ID) {
			t.Errorf("production does not have its own database URL")
		}
		// The enrollment and the connector's state never reach an environment.
		for _, namespace := range []string{production, preview} {
			var secrets corev1.SecretList
			if err := k8s.List(ctx, &secrets, client.InNamespace(namespace)); err != nil {
				t.Fatal(err)
			}
			for _, secret := range secrets.Items {
				for key := range secret.Data {
					if strings.Contains(key, "credential") || strings.Contains(key, "machine-key") || key == "enrollment" {
						t.Errorf("Secret %s/%s holds connector state (%s)", namespace, secret.Name, key)
					}
				}
			}
		}
	})

	t.Run("pull requests say what the phases did, without secrets", func(t *testing.T) {
		eventually(t, time.Minute, "the comment", func() error {
			comments := stateOf(t, apiRepo).Comments[1]
			if len(comments) != 1 || !strings.Contains(comments[0], "**Ready**") {
				return fmt.Errorf("comments: %v", comments)
			}
			return nil
		})
		logs := kubectl(t, "-n", operatorNamespace, "logs", "deploy/kubernetes-environments")
		text := stateOf(t, apiRepo).Comments[1][0] + logs
		for _, secret := range []string{businessKey, "neon-token", "correct-horse-battery", "enroll-e2e", previewBranch.Password} {
			if secret != "" && strings.Contains(text, secret) {
				t.Errorf("a secret value (%.4s…) appears in the comment or the operator's log", secret)
			}
		}
	})

	t.Run("merging removes the preview: relay and database branch", func(t *testing.T) {
		merged := adminOf(t, apiRepo, "pulls/1/merge", nil)
		release(t, apiRepo)
		kubectl(t, "-n", team, "annotate", "project", apiRepo, "--overwrite", v1alpha1.AnnotationSyncRequested+"="+fmt.Sprint(time.Now().UnixNano()))
		waitGone(t, preview)
		waitReady(t, production, merged, 1)

		eventually(t, time.Minute, "the relay to disconnect", func() error {
			for _, relay := range platformState(t).Relays {
				if relay.Environment == "pr-1" && relay.Connected {
					return fmt.Errorf("still connected: %+v", relay)
				}
			}
			return nil
		})
		var db fakedb.State
		fakes(t, "GET", "/db/_admin/state", nil, &db)
		if deleted := db.Neon["orders"].Deleted; len(deleted) != 1 || deleted[0] != previewBranch.ID {
			t.Errorf("deleted branches = %v, want only the preview's (%s)", deleted, previewBranch.ID)
		}
		if _, kept := db.NeonBranch("orders", "main"); !kept {
			t.Error("the production branch was deleted")
		}
		// The shared connector and production's rule are untouched.
		if rules := platformState(t).Rules; len(rules) != 1 {
			t.Errorf("rules after the merge = %+v", rules)
		}
	})

	t.Run("the last user of a network takes the shared connector with it", func(t *testing.T) {
		kubectl(t, "-n", team, "delete", "project", apiRepo, "--wait=false")
		waitGone(t, production)
		state := platformState(t)
		if len(state.Rules) != 0 || len(state.Removed) != 1 || state.Refused != 0 {
			t.Errorf("after the project went: rules %+v, removed %v, refused %d", state.Rules, state.Removed, state.Refused)
		}
		eventually(t, 2*time.Minute, "the shared connector to be removed", func() error {
			if err := k8s.Get(ctx, client.ObjectKey{Namespace: connectors, Name: sharedName}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
				return fmt.Errorf("Deployment still there (%v)", err)
			}
			if err := k8s.Get(ctx, client.ObjectKey{Namespace: connectors, Name: sharedName + "-state"}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
				return fmt.Errorf("state Secret still there (%v)", err)
			}
			if pods := podsOf(t, connectors, "network-connector"); len(pods) != 0 {
				return fmt.Errorf("%d connector pods still there", len(pods))
			}
			return nil
		})
		if logs := kubectl(t, "-n", operatorNamespace, "logs", "deploy/kubernetes-environments"); strings.Contains(logs, "forbidden") {
			t.Errorf("the operator was denied something its role should allow:\n%s", grep(logs, "forbidden"))
		}
	})
}

// ---- helpers ----

// fakes calls the fakes' test controls.
func fakes(t *testing.T, method, path string, body, into any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	}
	req, _ := http.NewRequest(method, fakesAdminURL+path, reader)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		t.Fatalf("fakes: %s %s: %s", method, path, answer)
	}
	if into != nil {
		if err := json.Unmarshal(answer, into); err != nil {
			t.Fatalf("fakes: %s %s: %v\n%s", method, path, err, answer)
		}
	}
}

func platformState(t *testing.T) fakeplatform.State {
	t.Helper()
	var state fakeplatform.State
	fakes(t, "GET", "/platform/_admin/state", nil, &state)
	return state
}

func apply(t *testing.T, manifests string) {
	t.Helper()
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifests)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
}

// podEnv reads a variable inside the running web container.
func podEnv(t *testing.T, namespace, name string) string {
	t.Helper()
	out, err := exec.Command("kubectl", "-n", namespace, "exec", "deploy/web", "--", "printenv", name).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func podsOf(t *testing.T, namespace, component string) []corev1.Pod {
	t.Helper()
	var pods corev1.PodList
	if err := k8s.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{v1alpha1.LabelComponent: component}); err != nil {
		t.Fatal(err)
	}
	return pods.Items
}

func ready(pod corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

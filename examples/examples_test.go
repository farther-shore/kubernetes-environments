// Package examples_test keeps the example files honest: every one of them
// must be accepted, field for field, by the types the operator reads them
// into.
package examples_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/phase"
	"github.com/farther-shore/kubernetes-environments/phase/connection"
	"github.com/farther-shore/kubernetes-environments/phase/database"
)

func TestExamplesAreValid(t *testing.T) {
	files, err := filepath.Glob("*.yaml")
	if err != nil || len(files) < 6 {
		t.Fatalf("examples found: %v (%v)", files, err)
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		projects := 0
		for _, document := range bytes.Split(raw, []byte("\n---\n")) {
			var kind struct {
				Kind string `json:"kind"`
			}
			if err := yaml.Unmarshal(document, &kind); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			switch kind.Kind {
			case "DatabaseBinding":
				var binding v1alpha1.DatabaseBinding
				if err := yaml.UnmarshalStrict(document, &binding); err != nil {
					t.Errorf("%s: DatabaseBinding: %v", file, err)
				}
				if binding.Namespace == "" || binding.Spec.Provider == "" {
					t.Errorf("%s: DatabaseBinding needs a namespace and a provider", file)
				}
			case "Project":
				projects++
				var project v1alpha1.Project
				if err := yaml.UnmarshalStrict(document, &project); err != nil {
					t.Errorf("%s: Project: %v", file, err)
				}
				for name, config := range project.Spec.Phases {
					var into any
					switch name {
					case connection.Name:
						into = &connection.Config{}
					case database.Name:
						into = &database.Config{}
					default:
						t.Errorf("%s: unknown phase %q", file, name)
						continue
					}
					if err := phase.DecodeConfig(config, into); err != nil {
						t.Errorf("%s: spec.phases.%s: %v", file, name, err)
					}
				}
			default:
				t.Errorf("%s: unexpected kind %q", file, kind.Kind)
			}
		}
		if projects == 0 {
			t.Errorf("%s has no Project", file)
		}
		if !strings.HasPrefix(string(raw), "#") {
			t.Errorf("%s should start by saying what it sets up", file)
		}
	}
}

const (
	chartRegistry  = "ghcr.io/farther-shore/charts"
	chartName      = "kubernetes-environments"
	chartNamespace = "environments-system"
)

// What `farthershore kubernetes setup` writes, with made-up keys. The
// Terraform and Flux examples read the real file.
const valuesFromTheCLI = `
project:
  create: true
  repository: {owner: acme, name: shop}
  business: {slug: shop, key: production-key, previewKey: preview-key}
`

// project renders the chart with the given values files, in order, and
// returns the Project it creates, which must be one the operator accepts.
func project(t *testing.T, values ...string) v1alpha1.Project {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed")
	}
	args := []string{"template", chartName, "../chart", "--namespace", chartNamespace, "--show-only", "templates/project.yaml"}
	for _, content := range values {
		file := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--values", file)
	}
	out, err := exec.Command("helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	for _, document := range bytes.Split(out, []byte("\n---\n")) {
		var found v1alpha1.Project
		if err := yaml.Unmarshal(document, &found); err != nil || found.Kind != "Project" {
			continue
		}
		if err := yaml.UnmarshalStrict(document, &found); err != nil {
			t.Fatalf("the chart's Project: %v", err)
		}
		return found
	}
	t.Fatalf("the chart made no Project:\n%s", out)
	return v1alpha1.Project{}
}

// documents returns a file's YAML documents by kind.
func documents(t *testing.T, file string) map[string]map[string]any {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(raw), "#") {
		t.Errorf("%s should start by saying what it sets up", file)
	}
	byKind := map[string]map[string]any{}
	for _, document := range bytes.Split(raw, []byte("\n---\n")) {
		var object map[string]any
		if err := yaml.Unmarshal(document, &object); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		kind, _ := object["kind"].(string)
		byKind[kind] = object
	}
	return byKind
}

// at walks nested maps; a missing step gives nil.
func at(object any, path ...string) any {
	for _, key := range path {
		next, _ := object.(map[string]any)
		object = next[key]
	}
	return object
}

func valuesOf(t *testing.T, object any) string {
	t.Helper()
	if object == nil {
		t.Fatal("no chart values")
	}
	raw, err := yaml.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The GitOps examples install the released chart into the namespace every
// other example assumes, commit no key, and set values the chart turns into
// a Project the operator accepts.
func TestGitOpsExamplesInstallTheChart(t *testing.T) {
	t.Run("Argo CD", func(t *testing.T) {
		application := documents(t, "gitops/argocd.yaml")["Application"]
		source := at(application, "spec", "source")
		if at(source, "repoURL") != chartRegistry || at(source, "chart") != chartName || at(source, "helm", "releaseName") != chartName {
			t.Errorf("source = %v; want chart %s from %s", source, chartName, chartRegistry)
		}
		if got := at(application, "spec", "destination", "namespace"); got != chartNamespace {
			t.Errorf("destination namespace = %v, want %s", got, chartNamespace)
		}
		values := at(source, "helm", "valuesObject")
		for _, secret := range [][]string{{"project", "token"}, {"project", "business", "key"}, {"project", "business", "previewKey"}} {
			if at(values, secret...) != nil {
				t.Errorf("%s would be committed to Git", strings.Join(secret, "."))
			}
		}
		got := project(t, valuesOf(t, values))
		if got.Spec.Repository.CredentialsSecretRef.Name != "shop-token" {
			t.Errorf("the token is read from %+v, want the Secret shop-token", got.Spec.Repository.CredentialsSecretRef)
		}
		business := got.Spec.Business
		if business == nil || business.SecretKeyRef.Name != "shop-business-key" || business.PreviewSecretKeyRef == nil || business.PreviewSecretKeyRef.Name != "shop-business-preview-key" {
			t.Errorf("business = %+v; want production's key and the previews' key, each from its own Secret", business)
		}
	})
	t.Run("Flux", func(t *testing.T) {
		objects := documents(t, "gitops/flux.yaml")
		if got, want := at(objects["OCIRepository"], "spec", "url"), "oci://"+chartRegistry+"/"+chartName; got != want {
			t.Errorf("OCIRepository url = %v, want %s", got, want)
		}
		release := objects["HelmRelease"]
		for _, object := range []map[string]any{objects["OCIRepository"], release} {
			if got := at(object, "metadata", "namespace"); got != chartNamespace {
				t.Errorf("%v is in namespace %v, want %s", object["kind"], got, chartNamespace)
			}
		}
		if at(release, "spec", "releaseName") != chartName || at(release, "spec", "chartRef", "name") != at(objects["OCIRepository"], "metadata", "name") {
			t.Errorf("HelmRelease spec = %v; want release %s of the OCIRepository above", release["spec"], chartName)
		}
		values := at(release, "spec", "values")
		if at(values, "project", "token") != nil || at(values, "project", "business") != nil {
			t.Error("the token and the business's keys belong in Secrets, not in Git")
		}
		got := project(t, valuesFromTheCLI, valuesOf(t, values))
		if got.Spec.Repository.CredentialsSecretRef.Name != "shop-token" {
			t.Errorf("the token is read from %+v, want the Secret shop-token", got.Spec.Repository.CredentialsSecretRef)
		}
		if got.Spec.Business == nil || got.Spec.Business.PreviewSecretKeyRef == nil {
			t.Errorf("business = %+v; the keys of the values Secret are lost", got.Spec.Business)
		}
	})
}

// The Terraform example installs the same chart into the same namespace, and
// the DatabaseBinding it applies is one the operator accepts.
func TestTerraformExampleInstallsTheChart(t *testing.T) {
	raw, err := os.ReadFile("terraform/main.tf")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"oci://` + chartRegistry + `"`, `chart            = "` + chartName + `"`, `namespace        = "` + chartNamespace + `"`, "file(var.values_file)"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("terraform/main.tf does not say %s", want)
		}
	}
	document := documents(t, "terraform/database-binding.yaml")["DatabaseBinding"]
	var binding v1alpha1.DatabaseBinding
	if err := yaml.UnmarshalStrict([]byte(valuesOf(t, document)), &binding); err != nil {
		t.Fatalf("terraform/database-binding.yaml: %v", err)
	}
	if binding.Namespace != chartNamespace || binding.Spec.Provider == "" {
		t.Errorf("DatabaseBinding needs namespace %s and a provider", chartNamespace)
	}
	raw, err = os.ReadFile("terraform/database.tf.example")
	if err != nil {
		t.Fatal(err)
	}
	if secret := binding.Spec.CredentialsSecretRef; secret == nil || !strings.Contains(string(raw), `name      = "`+secret.Name+`"`) {
		t.Errorf("terraform/database.tf.example does not create the Secret the binding reads: %+v", secret)
	}
}

// The infrastructure example's Project lists the Secrets that the Terraform
// example writes, each for the environment it is named after, and nothing
// in it goes to previews by itself.
func TestInfrastructureExamplesAgree(t *testing.T) {
	raw, err := os.ReadFile("terraform/outputs-secret.tf.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`name      = "${var.project}-${var.piece}-${var.environment}"`, "namespace = var.project_namespace", `default     = "` + chartNamespace + `"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("terraform/outputs-secret.tf.example does not say %s", want)
		}
	}
	raw, err = os.ReadFile("infrastructure.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var project v1alpha1.Project
	if err := yaml.UnmarshalStrict(raw, &project); err != nil {
		t.Fatal(err)
	}
	if project.Namespace != chartNamespace || len(project.Spec.Secrets) < 2 {
		t.Fatalf("infrastructure.yaml: namespace %q, %d secrets", project.Namespace, len(project.Spec.Secrets))
	}
	pieces := map[string]bool{}
	for _, secret := range project.Spec.Secrets {
		if len(secret.Environments) != 1 || secret.Environments[0] == v1alpha1.AudiencePreview {
			t.Errorf("secret %q is for %v; want one environment, and not every preview", secret.Name, secret.Environments)
			continue
		}
		environment := string(secret.Environments[0])
		piece, found := strings.CutSuffix(strings.TrimPrefix(secret.SecretRef.Name, project.Name+"-"), "-"+environment)
		if !found || !strings.HasPrefix(secret.SecretRef.Name, project.Name+"-") || secret.Name != piece+"-"+environment {
			t.Errorf("secret %q reads %q; want <project>-<piece>-%s, copied as <piece>-%s", secret.Name, secret.SecretRef.Name, environment, environment)
		}
		pieces[piece] = true
	}
	// More than one piece of infrastructure code: nothing assumes a single Secret.
	if len(pieces) < 2 {
		t.Errorf("infrastructure.yaml shows %d piece(s) of infrastructure; want at least two", len(pieces))
	}
}

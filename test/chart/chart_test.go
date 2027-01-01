// Package chart_test renders the Helm chart and checks what it would install:
// the things that protect a cluster by default must be there by default.
package chart_test

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type object struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name        string            `json:"name"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec  map[string]any   `json:"spec"`
	Rules []map[string]any `json:"rules"`
	// text is the object as the chart wrote it.
	text string
}

// render runs `helm template` and returns the objects by kind and name.
func render(t *testing.T, args ...string) (map[string]object, string) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed")
	}
	cmd := exec.Command("helm", append([]string{"template", "kubernetes-environments", "../../chart", "--namespace", "environments-system"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, stderr.String())
	}
	objects := map[string]object{}
	for _, document := range strings.Split(string(out), "\n---\n") {
		var o object
		if err := yaml.Unmarshal([]byte(document), &o); err != nil {
			t.Fatalf("%v in:\n%s", err, document)
		}
		if o.text = document; o.Kind != "" {
			objects[o.Kind+"/"+o.Metadata.Name] = o
		}
	}
	return objects, string(out)
}

func args(t *testing.T, objects map[string]object) []string {
	t.Helper()
	deployment, ok := objects["Deployment/kubernetes-environments"]
	if !ok {
		t.Fatal("no Deployment")
	}
	raw, _ := yaml.Marshal(deployment.Spec)
	var spec struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Args []string `json:"args"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	return spec.Template.Spec.Containers[0].Args
}

func has(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func TestDefaultsProtectTheCluster(t *testing.T) {
	objects, text := render(t)

	// Only the operator may create Environments or change their spec.
	policy, ok := objects["ValidatingAdmissionPolicy/kubernetes-environments-environments"]
	if !ok {
		t.Fatal("no admission policy by default")
	}
	raw := policy.text
	for _, want := range []string{
		`request.userInfo.username in ["system:serviceaccount:environments-system:kubernetes-environments"]`,
		"object.spec == oldObject.spec", "environments.farthershore.com/approved-commit", "failurePolicy: Fail", "resources: [environments]",
		"operations: [CREATE, UPDATE]",
		"expression: variables.trusted || request.operation == 'UPDATE'\n",
		"expression: variables.trusted || request.operation != 'UPDATE' || object.spec == oldObject.spec\n",
		"expression: variables.trusted || request.operation != 'UPDATE' || variables.approved == variables.approvedBefore\n",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("the admission policy lacks %q:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, "DELETE") {
		t.Error("the admission policy must leave deleting an Environment to people")
	}
	binding, ok := objects["ValidatingAdmissionPolicyBinding/kubernetes-environments-environments"]
	if !ok || binding.Spec["policyName"] != "kubernetes-environments-environments" || !strings.Contains(text, "validationActions: [Deny]") {
		t.Errorf("the policy is not bound to deny: %+v", binding.Spec)
	}

	// The operator's own pod reaches DNS, the Kubernetes API and https.
	netpol, ok := objects["NetworkPolicy/kubernetes-environments"]
	if !ok {
		t.Fatal("no NetworkPolicy for the operator by default")
	}
	raw = netpol.text
	for _, want := range []string{"policyTypes: [Egress]", "k8s-app: kube-dns", "k8s-app: node-local-dns", "kubernetes.io/metadata.name: kube-system", "port: 53}", "port: 443}", "port: 6443}"} {
		if !strings.Contains(raw, want) {
			t.Errorf("the operator's NetworkPolicy lacks %q:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, "port: 8080}") || strings.Contains(raw, "port: 80}") || strings.Contains(raw, "Ingress") {
		t.Errorf("the operator's NetworkPolicy allows plain http:\n%s", raw)
	}

	// What the operator is started with.
	got := args(t, objects)
	for _, want := range []string{
		"--metrics-bind-address=0",
		"--connector-image=ghcr.io/farther-shore/connector:0.1.0",
		"--connector-replicas=2",
		"--allow-insecure-api-urls=false",
		"--project-concurrency=4", "--environment-concurrency=8", "--min-poll-gap=5s",
		"--dns-namespace=kube-system", "--dns-pod-labels=k8s-app=kube-dns", "--dns-any-destination=false",
	} {
		if !has(got, want) {
			t.Errorf("the operator is not started with %s: %v", want, got)
		}
	}
	for _, arg := range got {
		if strings.HasPrefix(arg, "--allow-api-hosts") {
			t.Errorf("an API host is allowed by default: %s", arg)
		}
	}
	if strings.Contains(text, ":latest") {
		t.Error("an image is pinned to :latest")
	}
	if !strings.Contains(text, `image: "ghcr.io/farther-shore/kubernetes-environments:0.1.0"`) {
		t.Error("the operator image is not the published one by default")
	}
	// Metrics are off: no Service, no permission to check tokens.
	if _, ok := objects["Service/kubernetes-environments-metrics"]; ok || strings.Contains(text, "tokenreviews") {
		t.Error("metrics are served by default")
	}
	// The lock of a shared connector.
	role, _ := yaml.Marshal(objects["ClusterRole/kubernetes-environments"].Rules)
	if !strings.Contains(string(role), "leases") {
		t.Error("the operator may not hold the connector lock (leases)")
	}
}

func TestTheChartsProjectSurvivesUninstall(t *testing.T) {
	objects, _ := render(t, "--set", "project.create=true", "--set", "project.repository.owner=acme",
		"--set", "project.repository.name=shop", "--set", "project.token=t")
	project, ok := objects["Project/shop"]
	if !ok {
		t.Fatal("no Project")
	}
	if project.Metadata.Annotations["helm.sh/resource-policy"] != "keep" {
		t.Errorf("uninstalling the chart would delete the Project, and production with it: annotations = %v", project.Metadata.Annotations)
	}
}

// Production goes out with a release unless the builder says otherwise, and
// what else the Project's spec says about production is kept beside it.
func TestTheChartsProjectSaysWhatRollsProductionOut(t *testing.T) {
	base := []string{"--set", "project.create=true", "--set", "project.repository.owner=acme",
		"--set", "project.repository.name=shop", "--set", "project.token=t"}
	production := func(extra ...string) map[string]any {
		objects, _ := render(t, append(base, extra...)...)
		got, _ := objects["Project/shop"].Spec["production"].(map[string]any)
		return got
	}
	if got := production(); got["trigger"] != "Release" {
		t.Errorf("by default production = %v, want the Release trigger", got)
	}
	if got := production("--set", "project.production.trigger=Push"); got["trigger"] != "Push" {
		t.Errorf("project.production.trigger=Push gave production = %v", got)
	}
	got := production("--set", "project.production.trigger=Push", "--set", "project.spec.production.branch=live")
	if got["trigger"] != "Push" || got["branch"] != "live" {
		t.Errorf("with a branch in project.spec, production = %v; want both the trigger and the branch", got)
	}
}

// A repository can have a name that no namespace can. The Project, whose
// name its environments' namespaces begin with, gets one that works.
func TestTheProjectsNameComesFromTheRepository(t *testing.T) {
	for repository, want := range map[string]string{"shop": "shop", "My_App": "my-app", "shop.js": "shop-js", "_.x._": "x", strings.Repeat("a", 70): strings.Repeat("a", 63)} {
		objects, _ := render(t, "--set", "project.create=true", "--set", "project.repository.owner=acme",
			"--set", "project.repository.name="+repository, "--set", "project.token=t")
		project, ok := objects["Project/"+want]
		if _, token := objects["Secret/"+want+"-repository-token"]; !ok || !token {
			t.Errorf("repository %s: no Project and token Secret named after %q", repository, want)
			continue
		}
		if of := project.Spec["repository"].(map[string]any)["name"]; of != repository {
			t.Errorf("repository %s: the Project follows %v", repository, of)
		}
	}
	// A name somebody chose is not changed behind their back.
	objects, _ := render(t, "--set", "project.create=true", "--set", "project.name=My_App", "--set", "project.repository.owner=acme",
		"--set", "project.repository.name=shop", "--set", "project.token=t")
	if _, ok := objects["Project/My_App"]; !ok {
		t.Error("an explicit project.name was changed")
	}
}

// Setting a repository up is one command, the previews' key included, and
// previews never fall back to production's key.
func TestThePreviewsKeyIsGivenInTheSameCommand(t *testing.T) {
	base := []string{"--set", "project.create=true", "--set", "project.repository.owner=acme",
		"--set", "project.repository.name=shop", "--set", "project.token=t", "--set", "project.business.key=production-key"}
	objects, _ := render(t, append(base, "--set", "project.business.previewKey=preview-key")...)
	secret, ok := objects["Secret/shop-business-preview-key"]
	if !ok || !strings.Contains(secret.text, `FS_SECRET_KEY: "preview-key"`) || strings.Contains(secret.text, "production-key") {
		t.Fatalf("the previews' key is not in a Secret of its own:\n%s", secret.text)
	}
	business := objects["Project/shop"].Spec["business"].(map[string]any)
	if ref, _ := business["previewSecretKeyRef"].(map[string]any); ref["name"] != "shop-business-preview-key" || ref["key"] != "FS_SECRET_KEY" {
		t.Errorf("the Project does not name the previews' key: %v", business)
	}
	if ref := business["secretKeyRef"].(map[string]any); ref["name"] != "shop-business-key" {
		t.Errorf("production's key changed: %v", business)
	}

	objects, _ = render(t, base...)
	if _, ok := objects["Project/shop"].Spec["business"].(map[string]any)["previewSecretKeyRef"]; ok {
		t.Error("previews were given a key nobody set")
	}
}

func TestWhatCanBeTurnedOnAndOff(t *testing.T) {
	objects, text := render(t,
		"--set", "admissionPolicy.enabled=false", "--set", "networkPolicy.operator.enabled=false",
		"--set", "metrics.enabled=true",
		"--set", "connection.image=registry.example.com/connector:9", "--set", "connection.replicas=3",
		"--set-json", `connection.resources={"limits":{"memory":"512Mi"}}`,
		"--set-json", `apiURLs.allowedHosts=["git.internal","10.1.0.0/16"]`,
		"--set", "networkPolicy.dns.anyDestination=true",
		"--set-json", `imagePullSecrets=[{"name":"registry"},{"name":"mirror"}]`)
	for _, gone := range []string{"ValidatingAdmissionPolicy/kubernetes-environments-environments", "NetworkPolicy/kubernetes-environments"} {
		if _, ok := objects[gone]; ok {
			t.Errorf("%s is installed although it was turned off", gone)
		}
	}
	got := args(t, objects)
	for _, want := range []string{
		"--metrics-bind-address=:8443", "--metrics-secure=true",
		"--connector-image=registry.example.com/connector:9", "--connector-replicas=3",
		`--connector-resources={"limits":{"memory":"512Mi"}}`,
		"--allow-api-hosts=git.internal,10.1.0.0/16", "--dns-any-destination=true",
		"--image-pull-secrets=registry,mirror",
	} {
		if !has(got, want) {
			t.Errorf("the operator is not started with %s: %v", want, got)
		}
	}
	// Secure metrics need the cluster's say on who may read them.
	if _, ok := objects["ClusterRole/kubernetes-environments-metrics-reader"]; !ok || !strings.Contains(text, "tokenreviews") || !strings.Contains(text, "subjectaccessreviews") {
		t.Error("secure metrics lack the reader role or the permission to check callers")
	}

	objects, _ = render(t, "--set-json", `admissionPolicy.extraUsers=["system:serviceaccount:backup:restore"]`,
		"--set-json", `networkPolicy.operator.extraEgress=[{"namespace":"git","ports":[8080]},{"cidr":"10.9.0.0/16"}]`)
	raw := objects["ValidatingAdmissionPolicy/kubernetes-environments-environments"].text
	if !strings.Contains(raw, `"system:serviceaccount:environments-system:kubernetes-environments","system:serviceaccount:backup:restore"`) {
		t.Errorf("extra users are not trusted:\n%s", raw)
	}
	raw = objects["NetworkPolicy/kubernetes-environments"].text
	for _, want := range []string{"kubernetes.io/metadata.name: git", "port: 8080}", `cidr: "10.9.0.0/16"`} {
		if !strings.Contains(raw, want) {
			t.Errorf("the operator's NetworkPolicy lacks %q:\n%s", want, raw)
		}
	}
}

// A cluster inside a locked down network: everything it needs is a value,
// and none of it is on unless somebody set it.
func TestALockedDownNetworkIsAMatterOfValues(t *testing.T) {
	objects, _ := render(t)
	got := args(t, objects)
	for _, want := range []string{"--trust-projects=false", "--dns-port=53"} {
		if !has(got, want) {
			t.Errorf("by default the operator is not started with %s: %v", want, got)
		}
	}
	for _, arg := range got {
		for _, off := range []string{"--environment-extra-egress", "--pod-defaults", "--namespace-labels", "--namespace-annotations"} {
			if strings.HasPrefix(arg, off) {
				t.Errorf("%s is set by default: %s", off, arg)
			}
		}
	}

	objects, _ = render(t,
		"--set", "trustedProjects=true", "--set", "networkPolicy.dns.port=5353",
		"--set-json", `networkPolicy.environments.extraEgress=[{"cidr":"10.40.0.10/32","ports":[3128]},{"namespace":"kafka"}]`,
		"--set-json", `namespaces.labels={"cost-centre":"previews"}`,
		"--set-json", `namespaces.annotations={"platform/project":"shop"}`,
		"--set-json", `podDefaults={"env":[{"name":"HTTPS_PROXY","value":"http://proxy.internal:3128"}],"nodeSelector":{"pool":"platform"}}`,
		"--set-json", `extraEnv=[{"name":"HTTPS_PROXY","value":"http://proxy.internal:3128"},{"name":"SSL_CERT_FILE","value":"/etc/company-ca/ca.crt"}]`,
		"--set-json", `extraVolumes=[{"name":"company-ca","configMap":{"name":"company-ca"}}]`,
		"--set-json", `extraVolumeMounts=[{"name":"company-ca","mountPath":"/etc/company-ca","readOnly":true}]`,
		"--set-json", `podLabels={"team":"platform","app.kubernetes.io/name":"something-else"}`)
	got = args(t, objects)
	for _, want := range []string{
		"--trust-projects=true", "--dns-port=5353",
		`--environment-extra-egress=[{"cidr":"10.40.0.10/32","ports":[3128]},{"namespace":"kafka"}]`,
		`--namespace-labels={"cost-centre":"previews"}`, `--namespace-annotations={"platform/project":"shop"}`,
		`--pod-defaults={"env":[{"name":"HTTPS_PROXY","value":"http://proxy.internal:3128"}],"nodeSelector":{"pool":"platform"}}`,
	} {
		if !has(got, want) {
			t.Errorf("the operator is not started with %s: %v", want, got)
		}
	}
	raw, _ := yaml.Marshal(objects["Deployment/kubernetes-environments"].Spec)
	var spec struct {
		Selector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
		Template struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Volumes []struct {
					Name string `json:"name"`
				} `json:"volumes"`
				Containers []struct {
					Env []struct {
						Name  string `json:"name"`
						Value string `json:"value"`
					} `json:"env"`
					VolumeMounts []struct {
						Name      string `json:"name"`
						MountPath string `json:"mountPath"`
					} `json:"volumeMounts"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	manager := spec.Template.Spec.Containers[0]
	env := map[string]string{}
	for _, e := range manager.Env {
		env[e.Name] = e.Value
	}
	if env["HTTPS_PROXY"] != "http://proxy.internal:3128" || env["SSL_CERT_FILE"] != "/etc/company-ca/ca.crt" || env["OPERATOR_IMAGE"] == "" {
		t.Errorf("the operator's environment = %v", env)
	}
	if len(spec.Template.Spec.Volumes) != 1 || spec.Template.Spec.Volumes[0].Name != "company-ca" ||
		len(manager.VolumeMounts) != 1 || manager.VolumeMounts[0].MountPath != "/etc/company-ca" {
		t.Errorf("the certificate bundle is not mounted: %+v, %+v", spec.Template.Spec.Volumes, manager.VolumeMounts)
	}
	// A label somebody adds never changes which pods the Deployment, and
	// the operator's NetworkPolicy, select.
	labels := spec.Template.Metadata.Labels
	if labels["team"] != "platform" || labels["app.kubernetes.io/name"] != "kubernetes-environments" || labels["app.kubernetes.io/name"] != spec.Selector.MatchLabels["app.kubernetes.io/name"] {
		t.Errorf("pod labels = %v, selector = %v", labels, spec.Selector.MatchLabels)
	}
	policy := objects["NetworkPolicy/kubernetes-environments"].text
	if !strings.Contains(policy, "port: 5353}") || strings.Contains(policy, "port: 53}") {
		t.Errorf("the operator's own DNS rule does not follow the port:\n%s", policy)
	}
}

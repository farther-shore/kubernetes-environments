package gateway

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/phase"
)

func request(template string) phase.Request {
	project := &v1alpha1.Project{}
	project.Spec.Exposure.Mode = v1alpha1.ExposureGateway
	project.Spec.Exposure.Gateway = &v1alpha1.GatewayExposure{
		ParentRef:        v1alpha1.GatewayParentRef{Name: "public", Namespace: "gateways"},
		HostnameTemplate: template,
	}
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "shop-pr-4"}}
	env.Spec.Kind, env.Spec.PullRequest = v1alpha1.KindPreview, 4
	env.Spec.Stack.Services = []v1alpha1.Service{{Name: "web", Type: v1alpha1.ServiceWeb, Public: true, Port: 8080}}
	return phase.Request{Project: project, Environment: env, Namespace: "shop-pr-4"}
}

func TestOnlyOnForProjectsExposedThroughAGateway(t *testing.T) {
	req := request("{{.Service}}.example.com")
	if !(Phase{}).Enabled(req) {
		t.Error("should be on")
	}
	req.Project.Spec.Exposure.Mode = ""
	if (Phase{}).Enabled(req) {
		t.Error("should be off without spec.exposure.mode Gateway")
	}
	req.Project = nil
	if (Phase{}).Enabled(req) {
		t.Error("should be off when the project is gone")
	}
}

// Mistakes in the hostname template are explained, never retried as errors.
func TestHostnameTemplateMistakesAreExplained(t *testing.T) {
	for template, want := range map[string]string{
		"{{.Service":                    "the hostname template is invalid",
		"{{.Nope}}.example.com":         "the hostname template cannot be filled in",
		"{{.Service}}_bad!.example.com": `produced "web_bad!.example.com" for service "web", which is not a valid hostname`,
		// Every preview would answer to one name, and only the oldest would.
		"{{.Service}}.example.com": `every environment but production the same hostname, "web.example.com": put {{.Environment}} in`,
	} {
		result, err := (Phase{}).Reconcile(context.Background(), request(template))
		if err != nil || result.Ready || !strings.Contains(result.Message, want) {
			t.Errorf("template %q: %+v, %v; want a message containing %q", template, result, err, want)
		}
	}
	staging := request("{{.Service}}.example.com")
	staging.Environment.Name, staging.Environment.Spec.Kind, staging.Environment.Spec.Name = "shop-staging", v1alpha1.KindPersistent, "staging"
	if result, err := (Phase{}).Reconcile(context.Background(), staging); err != nil || result.Ready || !strings.Contains(result.Message, "the same hostname") {
		t.Errorf("staging with production's hostname: %+v, %v", result, err)
	}
	req := request("x")
	req.Project.Spec.Exposure.Gateway = nil
	if result, err := (Phase{}).Reconcile(context.Background(), req); err != nil || result.Ready || !strings.Contains(result.Message, "spec.exposure.gateway is not set") {
		t.Errorf("without gateway settings: %+v, %v", result, err)
	}
}

// The request's nil client shows that nothing is applied for a mistake; here
// a cluster answers, with what the Gateway made of the route.
func TestARouteTheGatewayRefusesHasNoURL(t *testing.T) {
	accepted := func(status, reason string, generation int64) []any {
		return []any{map[string]any{"conditions": []any{map[string]any{"type": "Accepted", "status": status, "reason": reason, "message": "m", "observedGeneration": generation}}}}
	}
	for name, c := range map[string]struct {
		parents []any
		url     bool
		reason  string
		again   bool
	}{
		"accepted":        {accepted("True", "Accepted", 2), true, "", false},
		"no answer yet":   {nil, true, "", true},
		"an old refusal":  {accepted("False", "NotAllowedByListeners", 1), true, "", true},
		"not allowed":     {accepted("False", "NotAllowedByListeners", 2), false, "the Gateway gateways/public refused its route: NotAllowedByListeners: its listener has to allow", true},
		"another refusal": {accepted("False", "NoMatchingListenerHostname", 2), false, "NoMatchingListenerHostname: m", true},
	} {
		req := request("{{.Service}}-{{.Environment}}.{{.Kind}}.example.com")
		req.Client = fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
				// Like the API server, answer with the object as it is there.
				if route, ok := obj.(interface{ UnstructuredContent() map[string]any }); ok && route.UnstructuredContent()["kind"] == "HTTPRoute" {
					content := route.UnstructuredContent()
					content["metadata"].(map[string]any)["generation"] = int64(2)
					content["status"] = map[string]any{"parents": c.parents}
				}
				return nil
			},
			DeleteAllOf: func(context.Context, client.WithWatch, client.Object, ...client.DeleteAllOfOption) error { return nil },
		}).Build()
		got, err := (Phase{}).Reconcile(context.Background(), req)
		if err != nil || !got.Ready {
			t.Errorf("%s: %+v, %v; want it ready: the Gateway must not hold a deploy up", name, got, err)
		}
		if c.url && got.URLs["web"] != "https://web-shop-pr-4.preview.example.com" {
			t.Errorf("%s: URL = %q", name, got.URLs["web"])
		}
		if (got.URLs["web"] != "") != c.url || !strings.Contains(got.Unexposed["web"], c.reason) || (got.Unexposed["web"] != "") != (c.reason != "") || (got.RequeueAfter > 0) != c.again {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestRouteSendsTheHostnameToTheService(t *testing.T) {
	req := request("")
	route := httpRoute(req, req.Project.Spec.Exposure.Gateway.ParentRef, req.Environment.Spec.Stack.Services[0], "web-shop-pr-4.preview.example.com")
	spec := route.Object["spec"].(map[string]any)
	parent := spec["parentRefs"].([]any)[0].(map[string]any)
	backend := spec["rules"].([]any)[0].(map[string]any)["backendRefs"].([]any)[0].(map[string]any)
	if route.GetNamespace() != "shop-pr-4" || route.GetName() != "web" || parent["name"] != "public" || parent["namespace"] != "gateways" ||
		spec["hostnames"].([]any)[0] != "web-shop-pr-4.preview.example.com" || backend["name"] != "web" || backend["port"] != int64(8080) {
		t.Errorf("route = %v", route.Object)
	}
	if labels := route.GetLabels(); labels[v1alpha1.LabelService] != "web" || labels[v1alpha1.LabelManagedBy] != v1alpha1.ManagedByValue {
		t.Errorf("labels = %v", labels)
	}
}

func TestOnlyPublicServicesThatRunAreExposed(t *testing.T) {
	env := request("").Environment
	env.Spec.Stack.Services = append(env.Spec.Stack.Services,
		v1alpha1.Service{Name: "docs", Type: v1alpha1.ServiceWeb, Public: true, Port: 8081},
		v1alpha1.Service{Name: "api", Type: v1alpha1.ServiceWeb, Port: 8082})
	if got := publicServices(env); len(got) != 2 || got[0].Name != "web" || got[1].Name != "docs" {
		t.Errorf("exposed %+v, want web and docs", got)
	}
	env.Spec.SkippedServices = []string{"docs"}
	if got := publicServices(env); len(got) != 1 || got[0].Name != "web" {
		t.Errorf("exposed %+v, want web only: this preview does not run docs", got)
	}
}

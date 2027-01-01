// Package gateway is the built-in "exposure-gateway" phase. For projects
// with spec.exposure.mode Gateway it gives every public web service a
// Gateway API HTTPRoute attached to the project's Gateway, and lets that
// Gateway's namespace reach the service.
package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/phase"
)

const (
	// Name of the phase.
	Name = "exposure-gateway"

	fieldOwner    = client.FieldOwner("kubernetes-environments-" + Name)
	policyName    = "allow-from-gateway"
	exposedByKey  = "environments.farthershore.com/exposed-by"
	routeAPIGroup = "gateway.networking.k8s.io"

	// recheck is how soon a route the Gateway has not accepted is looked at again.
	recheck = 15 * time.Second
)

// Phase implements phase.Phase.
type Phase struct{}

var _ phase.Phase = Phase{}

// Name implements phase.Phase.
func (Phase) Name() string { return Name }

// Enabled implements phase.Phase.
func (Phase) Enabled(req phase.Request) bool {
	return req.Project != nil && req.Project.Spec.Exposure.Mode == v1alpha1.ExposureGateway
}

// HostnameData is what hostname templates can use.
type HostnameData struct {
	Service     string
	Environment string
	Project     string
	Kind        string
	PullRequest int
}

// Reconcile implements phase.Phase.
func (Phase) Reconcile(ctx context.Context, req phase.Request) (phase.Result, error) {
	cfg := req.Project.Spec.Exposure.Gateway
	if cfg == nil {
		return phase.Result{Message: "spec.exposure.mode is Gateway but spec.exposure.gateway is not set"}, nil
	}
	env := req.Environment
	text := cfg.HostnameTemplate
	if env.Spec.Kind == v1alpha1.KindProduction && cfg.ProductionHostnameTemplate != "" {
		text = cfg.ProductionHostnameTemplate
	}

	urls, unexposed := map[string]string{}, map[string]string{}
	var again time.Duration
	exposed := []string{}
	for _, svc := range publicServices(env) {
		// Filled in with the same limits as every other template a
		// Project writes: no loops, a bounded result.
		data := HostnameData{
			Service: svc.Name, Environment: env.Name, Project: env.Spec.ProjectRef.Name,
			Kind: strings.ToLower(string(env.Spec.Kind)), PullRequest: env.Spec.PullRequest,
		}
		host, err := phase.Render(text, data)
		if err != nil {
			problem := strings.TrimPrefix(err.Error(), "invalid template: ")
			if strings.HasPrefix(err.Error(), "invalid template: ") {
				return phase.Result{Message: fmt.Sprintf("the hostname template is invalid: %s", problem)}, nil
			}
			return phase.Result{Message: fmt.Sprintf("the hostname template cannot be filled in: %v", err)}, nil
		}
		if errs := validation.IsDNS1123Subdomain(host); len(errs) > 0 {
			return phase.Result{Message: fmt.Sprintf("the hostname template produced %q for service %q, which is not a valid hostname", host, svc.Name)}, nil
		}
		if env.Spec.Kind != v1alpha1.KindProduction {
			// Of two routes for one hostname the older gets every request.
			data.Environment, data.PullRequest = data.Environment+"x", data.PullRequest+1
			if other, err := phase.Render(text, data); err == nil && other == host {
				return phase.Result{Message: fmt.Sprintf("the hostname template gives service %q of every environment but production the same hostname, %q: "+
					"put {{.Environment}} in spec.exposure.gateway.hostnameTemplate", svc.Name, host)}, nil
			}
		}
		route := httpRoute(req, cfg.ParentRef, svc, host)
		if err := req.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(route), fieldOwner, client.ForceOwnership); err != nil {
			if meta.IsNoMatchError(err) {
				return phase.Result{Message: "the Gateway API (gateway.networking.k8s.io/v1 HTTPRoute) is not installed in this cluster"}, nil
			}
			return phase.Result{}, fmt.Errorf("applying HTTPRoute %s: %w", svc.Name, err)
		}
		exposed = append(exposed, svc.Name)
		answered, refusal := acceptance(route)
		if refusal != "" {
			unexposed[svc.Name] = fmt.Sprintf("the Gateway %s/%s refused its route: %s", cfg.ParentRef.Namespace, cfg.ParentRef.Name, refusal)
		} else {
			urls[svc.Name] = "https://" + host
		}
		if !answered || refusal != "" {
			again = recheck
		}
	}

	// Routes of services that are no longer public.
	stale := labels.NewSelector()
	mine, _ := labels.NewRequirement(exposedByKey, selection.Equals, []string{Name})
	stale = stale.Add(*mine)
	if len(exposed) > 0 {
		gone, _ := labels.NewRequirement(v1alpha1.LabelService, selection.NotIn, exposed)
		stale = stale.Add(*gone)
	}
	routes := &unstructured.Unstructured{}
	routes.SetAPIVersion(routeAPIGroup + "/v1")
	routes.SetKind("HTTPRoute")
	err := req.Client.DeleteAllOf(ctx, routes, client.InNamespace(req.Namespace), client.MatchingLabelsSelector{Selector: stale})
	if err != nil && !meta.IsNoMatchError(err) {
		return phase.Result{}, fmt.Errorf("removing stale HTTPRoutes: %w", err)
	}

	if err := applyIngressPolicy(ctx, req, cfg.ParentRef.Namespace, exposed); err != nil {
		return phase.Result{}, err
	}
	// Ready all the same when the Gateway refuses: phases hold deploys up,
	// and the services do not need the Gateway to run.
	return phase.Result{Ready: true, URLs: urls, Unexposed: unexposed, RequeueAfter: again}, nil
}

// acceptance reads, from the route as the cluster has it, whether the
// Gateway has answered to it as it is now, and why it refuses it, if it does.
func acceptance(route *unstructured.Unstructured) (answered bool, refusal string) {
	parents, _, _ := unstructured.NestedSlice(route.Object, "status", "parents")
	for _, parent := range parents {
		parent, _ := parent.(map[string]any)
		conditions, _, _ := unstructured.NestedSlice(parent, "conditions")
		for _, condition := range conditions {
			condition, _ := condition.(map[string]any)
			if generation, _, _ := unstructured.NestedInt64(condition, "observedGeneration"); condition["type"] != "Accepted" || generation != route.GetGeneration() {
				continue
			}
			if condition["status"] == "True" {
				return true, ""
			}
			reason, _, _ := unstructured.NestedString(condition, "reason")
			message, _, _ := unstructured.NestedString(condition, "message")
			if reason == "NotAllowedByListeners" {
				message = "its listener has to allow routes from this environment's namespace (allowedRoutes); see \"The Gateway\" in the README"
			}
			answered, refusal = true, strings.TrimSuffix(reason+": "+message, ": ")
		}
	}
	return answered, refusal
}

// Finalize implements phase.Phase. It removes every route the phase made
// and closes the way in from the Gateway again. When the environment is
// deleted its namespace takes them along anyway; this matters when exposure
// is turned off for a Project whose environments live on: their services
// must stop being reachable from outside.
func (Phase) Finalize(ctx context.Context, req phase.Request) (bool, error) {
	routes := &unstructured.Unstructured{}
	routes.SetAPIVersion(routeAPIGroup + "/v1")
	routes.SetKind("HTTPRoute")
	err := req.Client.DeleteAllOf(ctx, routes, client.InNamespace(req.Namespace), client.MatchingLabels{
		v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue, exposedByKey: Name,
	})
	if err != nil && !meta.IsNoMatchError(err) && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("removing HTTPRoutes: %w", err)
	}
	policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: req.Namespace}}
	return true, client.IgnoreNotFound(req.Client.Delete(ctx, policy))
}

func objectLabels(req phase.Request, service string) map[string]any {
	l := map[string]any{
		v1alpha1.LabelManagedBy:   v1alpha1.ManagedByValue,
		v1alpha1.LabelEnvironment: req.Environment.Name,
		exposedByKey:              Name,
	}
	if service != "" {
		l[v1alpha1.LabelService] = service
	}
	return l
}

func httpRoute(req phase.Request, parent v1alpha1.GatewayParentRef, svc v1alpha1.Service, host string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": routeAPIGroup + "/v1",
		"kind":       "HTTPRoute",
		"metadata": map[string]any{
			"name":      svc.Name,
			"namespace": req.Namespace,
			"labels":    objectLabels(req, svc.Name),
		},
		"spec": map[string]any{
			"parentRefs": []any{map[string]any{"name": parent.Name, "namespace": parent.Namespace}},
			"hostnames":  []any{host},
			"rules": []any{map[string]any{
				"backendRefs": []any{map[string]any{"name": svc.Name, "port": int64(svc.Port)}},
			}},
		},
	}}
}

// publicServices are the services the environment runs that ask for a URL.
func publicServices(env *v1alpha1.Environment) []v1alpha1.Service {
	var out []v1alpha1.Service
	for _, svc := range env.Spec.Stack.Services {
		if svc.Type == v1alpha1.ServiceWeb && svc.Public && !env.Spec.Skips(svc.Name) {
			out = append(out, svc)
		}
	}
	return out
}

// applyIngressPolicy lets pods in the Gateway's namespace reach the public
// services; the environment's default policy only admits its own namespace.
func applyIngressPolicy(ctx context.Context, req phase.Request, gatewayNamespace string, exposed []string) error {
	policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: req.Namespace}}
	if len(exposed) == 0 {
		return client.IgnoreNotFound(req.Client.Delete(ctx, policy))
	}
	policy.Labels = map[string]string{}
	for k, v := range objectLabels(req, "") {
		policy.Labels[k] = v.(string)
	}
	var ports []networkingv1.NetworkPolicyPort
	for _, svc := range publicServices(req.Environment) {
		port := intstr.FromInt32(svc.Port)
		ports = append(ports, networkingv1.NetworkPolicyPort{Port: &port})
	}
	policy.Spec = networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: v1alpha1.LabelService, Operator: metav1.LabelSelectorOpIn, Values: exposed,
		}}},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		Ingress: []networkingv1.NetworkPolicyIngressRule{{
			From: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": gatewayNamespace},
			}}},
			Ports: ports,
		}},
	}
	return phase.Apply(ctx, req.Client, policy, fieldOwner)
}

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/netguard"
	"github.com/farther-shore/kubernetes-environments/phase"
)

func environmentOf(kind v1alpha1.EnvironmentKind, name string) *v1alpha1.Environment {
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "shop-" + strings.ToLower(string(kind))},
		Spec: v1alpha1.EnvironmentSpec{Kind: kind, Name: name, ProjectRef: v1alpha1.ProjectReference{Namespace: "team", Name: "shop"}}}
	if name != "" {
		env.Name = "shop-" + name
	}
	return env
}

// private lists what an isolation policy opens besides the environment's
// own namespace, DNS and public addresses.
func private(policy *networkingv1.NetworkPolicy) []string {
	var out []string
	for _, rule := range policy.Spec.Egress {
		var ports []string
		for _, port := range rule.Ports {
			ports = append(ports, port.Port.String())
		}
		for _, peer := range rule.To {
			switch {
			case peer.IPBlock != nil && len(peer.IPBlock.Except) == 0:
				out = append(out, fmt.Sprintf("%s:%s", peer.IPBlock.CIDR, strings.Join(ports, ",")))
			case peer.NamespaceSelector != nil && peer.PodSelector == nil:
				out = append(out, fmt.Sprintf("namespace/%s:%s", peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName], strings.Join(ports, ",")))
			}
		}
	}
	slices.Sort(out)
	return out
}

// A service reaches nothing private unless an administrator named it: for
// every environment in the operator's settings, or in the Project for the
// environments it lists. Production's database is not a preview's to reach.
func TestOnlyAnAdministratorOpensPrivateAddresses(t *testing.T) {
	project := &v1alpha1.Project{Spec: v1alpha1.ProjectSpec{
		Environments: []v1alpha1.PersistentEnvironment{{Name: "staging", Branch: "staging"}},
		Egress: []v1alpha1.EgressRule{
			{CIDR: "10.20.4.7/32", Ports: []int32{5432}, Environments: []v1alpha1.SecretAudience{v1alpha1.AudienceProduction}},
			{CIDR: "10.30.4.7/32", Ports: []int32{5432}, Environments: []v1alpha1.SecretAudience{"staging", v1alpha1.AudiencePreview}},
			// Says nothing about environments: production's only.
			{Namespace: "kafka"},
		},
	}}
	production, staging, preview := environmentOf(v1alpha1.KindProduction, ""), environmentOf(v1alpha1.KindPersistent, "staging"), environmentOf(v1alpha1.KindPreview, "")
	proxy := "10.40.0.10/32:3128"

	for _, test := range []struct {
		what    string
		r       *EnvironmentReconciler
		env     *v1alpha1.Environment
		project *v1alpha1.Project
		want    []string
	}{
		{"nothing set", &EnvironmentReconciler{AllowInternetEgress: true}, production, &v1alpha1.Project{}, nil},
		{"the operator's list reaches every environment", &EnvironmentReconciler{ExtraEgress: []phase.Peer{{CIDR: "10.40.0.10/32", Ports: []int32{3128}}}}, preview, &v1alpha1.Project{}, []string{proxy}},
		{"production", &EnvironmentReconciler{TrustProjects: true}, production, project, []string{"10.20.4.7/32:5432", "namespace/kafka:"}},
		{"staging", &EnvironmentReconciler{TrustProjects: true}, staging, project, []string{"10.30.4.7/32:5432"}},
		{"a preview", &EnvironmentReconciler{TrustProjects: true}, preview, project, []string{"10.30.4.7/32:5432"}},
		{"a Project that is not trusted with it", &EnvironmentReconciler{ExtraEgress: []phase.Peer{{CIDR: "10.40.0.10/32", Ports: []int32{3128}}}}, production, project, []string{proxy}},
	} {
		policy := test.r.isolation(test.env, test.project)
		if got := private(policy); !slices.Equal(got, test.want) {
			t.Errorf("%s: private places open = %v, want %v", test.what, got, test.want)
		}
		if policy.Namespace != test.env.Name || len(policy.Spec.Ingress) != 1 || policy.Spec.Ingress[0].From[0].NamespaceSelector != nil {
			t.Errorf("%s: the policy lets something else in: %+v", test.what, policy.Spec.Ingress)
		}
	}
	// Public addresses stay a setting of their own, and never include the
	// private ranges.
	closed := (&EnvironmentReconciler{TrustProjects: true}).isolation(production, project)
	for _, rule := range closed.Spec.Egress {
		for _, peer := range rule.To {
			if peer.IPBlock != nil && peer.IPBlock.CIDR == "0.0.0.0/0" {
				t.Errorf("public addresses are open although internet egress is off: %+v", rule)
			}
		}
	}
}

// A Project that reaches into the network, or labels namespaces, without
// the operator having been told that Projects may, is not followed at all,
// and says what to do.
func TestAProjectThatWidensTheNetworkNeedsTheOperatorsLeave(t *testing.T) {
	for what, spec := range map[string]v1alpha1.ProjectSpec{
		"spec.egress":    {Egress: []v1alpha1.EgressRule{{CIDR: "169.254.169.254/32"}}},
		"spec.namespace": {Namespace: &v1alpha1.NamespaceMetadata{Labels: map[string]string{"istio-injection": "enabled"}}},
	} {
		spec.Repository = v1alpha1.Repository{Owner: "acme", Name: "shop", APIURL: "https://api.github.com"}
		project := &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "shop"}, Spec: spec}
		r := &ProjectReconciler{Guard: &netguard.Policy{}, states: map[types.NamespacedName]*projectState{}}
		if _, err := r.reconcile(context.Background(), project); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		synced := meta.FindStatusCondition(project.Status.Conditions, v1alpha1.ProjectSynced)
		if synced == nil || synced.Status != metav1.ConditionFalse || synced.Reason != "NotAllowed" || !strings.Contains(synced.Message, "trustedProjects=true") {
			t.Errorf("%s: Synced = %+v, want a refusal that names the setting", what, synced)
		}
	}
}

// Namespaces carry what the administrator set for all of them, what the
// Project adds where it may, and the operator's own labels, which nothing
// replaces. What somebody adds afterwards stays.
func TestNamespaceLabelsAndAnnotations(t *testing.T) {
	ctx := context.Background()
	project := &v1alpha1.Project{Spec: v1alpha1.ProjectSpec{Namespace: &v1alpha1.NamespaceMetadata{
		Labels: map[string]string{
			"team": "payments", "cost-centre": "cc-2",
			// Not theirs to set.
			"pod-security.kubernetes.io/enforce": "privileged", v1alpha1.LabelProject: "somebody-else",
		},
		Annotations: map[string]string{"owner": "payments@example.com", v1alpha1.AnnotationNamespaceClaim: "forged"},
	}}}
	world := func(env *v1alpha1.Environment) client.Client {
		return fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(env).WithStatusSubresource(env).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				obj.SetUID("uid-1")
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	}
	namespace := func(c client.Client, r *EnvironmentReconciler, env *v1alpha1.Environment) *corev1.Namespace {
		t.Helper()
		current := &v1alpha1.Environment{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(env), current); err != nil {
			t.Fatal(err)
		}
		if err := r.ensureNamespace(ctx, current, current.DeepCopy(), project); err != nil {
			t.Fatal(err)
		}
		ns := &corev1.Namespace{}
		if err := c.Get(ctx, client.ObjectKey{Name: env.Name}, ns); err != nil {
			t.Fatal(err)
		}
		return ns
	}

	env := environmentOf(v1alpha1.KindProduction, "")
	c := world(env)
	r := &EnvironmentReconciler{Client: c, APIReader: c, TrustProjects: true,
		NamespaceLabels:      map[string]string{"cost-centre": "cc-1", "mesh": "off"},
		NamespaceAnnotations: map[string]string{"platform/project": "previews"}}
	ns := namespace(c, r, env)
	for label, want := range map[string]string{
		"mesh": "off", "team": "payments", "cost-centre": "cc-2", // the Project's wins over the default
		"pod-security.kubernetes.io/enforce": "baseline", v1alpha1.LabelProject: "shop",
	} {
		if ns.Labels[label] != want {
			t.Errorf("label %s = %q, want %q", label, ns.Labels[label], want)
		}
	}
	if ns.Annotations["platform/project"] != "previews" || ns.Annotations["owner"] != "payments@example.com" {
		t.Errorf("annotations = %v", ns.Annotations)
	}
	if claim := ns.Annotations[v1alpha1.AnnotationNamespaceClaim]; claim == "" || claim == "forged" {
		t.Errorf("the namespace's claim is %q: a Project chose it", claim)
	}

	// Somebody labels the namespace by hand; a setting changes; the label
	// stays, and so does the namespace's claim.
	claim := ns.Annotations[v1alpha1.AnnotationNamespaceClaim]
	ns.Labels["added-by-hand"] = "yes"
	ns.Annotations["noted-by-hand"] = "yes"
	if err := c.Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	r.NamespaceLabels["mesh"] = "on"
	ns = namespace(c, r, env)
	if ns.Labels["added-by-hand"] != "yes" || ns.Annotations["noted-by-hand"] != "yes" || ns.Labels["mesh"] != "on" || ns.Annotations[v1alpha1.AnnotationNamespaceClaim] != claim {
		t.Errorf("after a change: labels %v, annotations %v", ns.Labels, ns.Annotations)
	}

	// Where Projects are not trusted with it, only the operator's own
	// settings apply.
	env = environmentOf(v1alpha1.KindPreview, "")
	c = world(env)
	r = &EnvironmentReconciler{Client: c, APIReader: c, NamespaceLabels: map[string]string{"cost-centre": "cc-1"}}
	ns = namespace(c, r, env)
	if ns.Labels["cost-centre"] != "cc-1" || ns.Labels["team"] != "" || ns.Annotations["owner"] != "" {
		t.Errorf("an untrusted Project labelled its namespace: labels %v, annotations %v", ns.Labels, ns.Annotations)
	}
}

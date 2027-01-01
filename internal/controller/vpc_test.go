package controller_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/controller"
)

// opened lists the private places an environment's services may connect
// to: address ranges without exceptions, and whole namespaces.
func opened(namespace string) ([]string, error) {
	var policy networkingv1.NetworkPolicy
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "environment-isolation"}, &policy); err != nil {
		return nil, err
	}
	var out []string
	for _, rule := range policy.Spec.Egress {
		var ports []string
		for _, port := range rule.Ports {
			ports = append(ports, port.Port.String())
		}
		for _, peer := range rule.To {
			switch {
			case peer.IPBlock != nil && len(peer.IPBlock.Except) == 0:
				out = append(out, peer.IPBlock.CIDR+":"+strings.Join(ports, ","))
			case peer.NamespaceSelector != nil && peer.PodSelector == nil:
				out = append(out, "namespace/"+peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName]+":"+strings.Join(ports, ","))
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// The database behind a network peering is production's. A preview runs
// the code of a pull request and reaches only what the Project says
// previews may reach.
func TestAProjectOpensItsNetworkForTheEnvironmentsItNames(t *testing.T) {
	services := stackYAML(web("web"))
	p := newProject(t, operatorNamespace, "vpc", services, func(spec *v1alpha1.ProjectSpec) {
		spec.Egress = []v1alpha1.EgressRule{
			// Says nothing about environments: production's only.
			{CIDR: "10.20.4.7/32", Ports: []int32{5432}},
			{Namespace: "kafka", Ports: []int32{9092}, Environments: []v1alpha1.SecretAudience{v1alpha1.AudienceProduction, v1alpha1.AudiencePreview}},
		}
		spec.Namespace = &v1alpha1.NamespaceMetadata{
			Labels:      map[string]string{"cost-centre": "cc-7", "pod-security.kubernetes.io/enforce": "privileged"},
			Annotations: map[string]string{"owner": "payments"},
		}
	})
	p.pr(1, services)
	p.sync()

	for namespace, want := range map[string][]string{
		"vpc-production": {"10.20.4.7/32:5432", "namespace/kafka:9092"},
		"vpc-pr-1":       {"namespace/kafka:9092"},
	} {
		waitForEnvironment(t, namespace, nil)
		eventually(t, "the network rules of "+namespace, func() error {
			got, err := opened(namespace)
			if err == nil && !slices.Equal(got, want) {
				err = fmt.Errorf("open: %v, want %v", got, want)
			}
			return err
		})
		var ns corev1.Namespace
		if err := k8s.Get(ctx, client.ObjectKey{Name: namespace}, &ns); err != nil {
			t.Fatal(err)
		}
		if ns.Labels["cost-centre"] != "cc-7" || ns.Annotations["owner"] != "payments" {
			t.Errorf("%s: labels %v, annotations %v", namespace, ns.Labels, ns.Annotations)
		}
		if ns.Labels["pod-security.kubernetes.io/enforce"] != "baseline" {
			t.Errorf("%s: a Project changed the pod security level to %q", namespace, ns.Labels["pod-security.kubernetes.io/enforce"])
		}
	}

	// The Project stops naming the database: production loses the way there.
	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Egress = spec.Egress[1:] })
	eventually(t, "the database rule to go", func() error {
		got, err := opened("vpc-production")
		if err == nil && !slices.Equal(got, []string{"namespace/kafka:9092"}) {
			err = fmt.Errorf("open: %v", got)
		}
		return err
	})

	// An entry that names both a range and a namespace, or neither, or an
	// environment the Project does not have, is refused when it is written.
	for what, rule := range map[string]v1alpha1.EgressRule{
		"both":                   {CIDR: "10.0.0.0/8", Namespace: "kafka"},
		"neither":                {Ports: []int32{443}},
		"not a range":            {CIDR: "database.internal"},
		"an unknown environment": {CIDR: "10.0.0.0/8", Environments: []v1alpha1.SecretAudience{"qa"}},
	} {
		current := &v1alpha1.Project{}
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(p.obj), current); err != nil {
			t.Fatal(err)
		}
		current.Spec.Egress = []v1alpha1.EgressRule{rule}
		if err := k8s.Update(ctx, current); !apierrors.IsInvalid(err) {
			t.Errorf("an egress entry with %s was accepted: %v", what, err)
		}
	}
}

// previews.max caps how many previews a Project runs at once. The pull
// request that has to wait is told so, and gets its preview when one goes:
// lowest number first.
func TestPreviewsWaitForAPlace(t *testing.T) {
	services := stackYAML(web("web"))
	p := newProject(t, operatorNamespace, "cap", services, func(spec *v1alpha1.ProjectSpec) {
		spec.Previews.Max = ptr.To[int32](1)
	})
	head3 := p.pr(3, services)
	head2 := p.pr(2, services)
	p.pr(1, services)
	p.sync()

	waitForEnvironment(t, "cap-pr-1", nil)
	for number, head := range map[int]string{2: head2, 3: head3} {
		p.waitForComment(number, "This pull request has no preview environment", "no more than 1 at once (previews.max)", "lowest number goes first")
		p.waitForStatus(head, controller.StatusDeploy, "pending", "waiting for a place")
	}
	consistently(t, "the waiting pull requests to get nothing", func() error {
		for _, name := range []string{"cap-pr-2", "cap-pr-3"} {
			if _, err := getEnvironment(name); !apierrors.IsNotFound(err) {
				return fmt.Errorf("%s exists although every place is taken (%v)", name, err)
			}
		}
		return nil
	})

	// The first pull request is closed. Its place goes to #2, not #3.
	git.Close(owner, p.repo, 1)
	p.sync()
	waitForNoEnvironment(t, "cap-pr-1")
	p.sync()
	waitForEnvironment(t, "cap-pr-2", nil)
	p.waitForComment(3, "no more than 1 at once (previews.max)")
	if _, err := getEnvironment("cap-pr-3"); !apierrors.IsNotFound(err) {
		t.Errorf("cap-pr-3 exists beside cap-pr-2 (%v)", err)
	}

	// Lowering the limit removes nothing; raising it lets the next one in.
	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Previews.Max = ptr.To[int32](2) })
	p.sync()
	waitForEnvironment(t, "cap-pr-3", nil)
	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Previews.Max = ptr.To[int32](1) })
	p.sync()
	consistently(t, "both previews to stay when the limit is lowered", func() error {
		for _, name := range []string{"cap-pr-2", "cap-pr-3"} {
			if env, err := getEnvironment(name); err != nil || !env.DeletionTimestamp.IsZero() {
				return fmt.Errorf("%s was removed (%v)", name, err)
			}
		}
		return nil
	})
}

// One cluster runs the previews and another runs production: this one is
// told that production is not its to run. It creates none, and says nothing
// about what a pull request would change in a production it cannot see.
func TestAClusterThatOnlyRunsPreviews(t *testing.T) {
	services := stackYAML(web("web"))
	p := newProject(t, operatorNamespace, "onlypr", services, func(spec *v1alpha1.ProjectSpec) {
		spec.Production.Enabled = ptr.To(false)
	})
	head := p.pr(1, services)
	p.sync()
	waitUntilReady(t, "onlypr-pr-1")
	p.waitForSynced("ProductionOff", "this cluster does not run production", "1 pull requests are followed")
	p.waitForStatus(head, controller.StatusDeploy, "success", "")
	p.waitForComment(1, "Preview environment `onlypr-pr-1`", "Ready")
	consistently(t, "production to stay away", func() error {
		if _, err := getEnvironment("onlypr-production"); !apierrors.IsNotFound(err) {
			return fmt.Errorf("a production environment exists (%v)", err)
		}
		if _, ok := p.state().Latest(head, controller.StatusPromotion); ok {
			return fmt.Errorf("the pull request is told what it changes in production")
		}
		if body := p.comment(1); strings.Contains(body, "in production") {
			return fmt.Errorf("the comment speaks of production:\n%s", body)
		}
		return nil
	})

	// A production that is already there is never removed by the setting.
	q := newProject(t, operatorNamespace, "moved", services, nil)
	q.sync()
	waitForEnvironment(t, "moved-production", nil)
	q.update(func(spec *v1alpha1.ProjectSpec) { spec.Production.Enabled = ptr.To(false) })
	q.sync()
	q.waitForSynced("ProductionOff", "this cluster does not run production")
	consistently(t, "the production that was there to stay", func() error {
		env, err := getEnvironment("moved-production")
		if err == nil && !env.DeletionTimestamp.IsZero() {
			err = fmt.Errorf("it is being deleted")
		}
		return err
	})
}

// A person keeps a service's values in a Secret named like the service. A
// shared secret that is given the same name does not write over it.
func TestASharedSecretNeverReplacesAPersonsSecret(t *testing.T) {
	makeSecret(t, operatorNamespace, "mine-shared", map[string]string{"STRIPE_KEY": "shared"})
	p := newProject(t, operatorNamespace, "mine", stackYAML(web("web", "    secretEnv: [STRIPE_KEY]\n")), nil)
	p.sync()
	waitForEnvironment(t, "mine-production", nil)
	theirs := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "mine-production", Name: "web"}, StringData: map[string]string{"STRIPE_KEY": "theirs"}}
	eventually(t, "the person's Secret", func() error { return k8s.Create(ctx, theirs) })

	p.update(func(spec *v1alpha1.ProjectSpec) {
		spec.Secrets = []v1alpha1.ProjectSecret{{Name: "web", SecretRef: corev1.LocalObjectReference{Name: "mine-shared"},
			Environments: []v1alpha1.SecretAudience{v1alpha1.AudienceProduction}}}
	})
	waitForEnvironment(t, "mine-production", hasCondition(v1alpha1.ConditionSecretsMissing, metav1.ConditionTrue,
		`already has a Secret named "web" that the operator did not copy there`))
	consistently(t, "the person's Secret to stay theirs", func() error {
		current := &corev1.Secret{}
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(theirs), current); err != nil {
			return err
		}
		if string(current.Data["STRIPE_KEY"]) != "theirs" || current.Labels[v1alpha1.LabelProjectSecret] != "" {
			return fmt.Errorf("it was written over: data %q, labels %v", current.Data["STRIPE_KEY"], current.Labels)
		}
		return nil
	})

	// Under another name the copy is made, and kept up to date as before.
	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Secrets[0].Name = "shared" })
	eventually(t, "the copy under its own name", func() error {
		got, err := secretOf("mine-production", "shared")
		if err == nil && got["STRIPE_KEY"] != "shared" {
			err = fmt.Errorf("the copy holds %v", got)
		}
		return err
	})
	makeSecret(t, operatorNamespace, "mine-shared", map[string]string{"STRIPE_KEY": "rotated"})
	annotate(t, "mine-production", "test/resync", "1")
	eventually(t, "the copy to follow its source", func() error {
		got, err := secretOf("mine-production", "shared")
		if err == nil && got["STRIPE_KEY"] != "rotated" {
			err = fmt.Errorf("the copy holds %v", got)
		}
		return err
	})
}

package connection

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/phase"
)

// Every tenant's connectors live in one namespace. Whatever an object there
// is called, or says about its network, another tenant's is never written
// over, used or removed.
func TestAnotherTenantsConnectorIsLeftAlone(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	mine := sharedFor("team-a", "office")
	theirs := mine
	theirs.tenant = "team-b" // as if the names had collided
	meta := func(s shared, name, component string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: "connectors", Name: name, Labels: s.labels(component)}
	}
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "shop-production"},
		Spec: v1alpha1.EnvironmentSpec{ProjectRef: v1alpha1.ProjectReference{Namespace: "team-a", Name: "shop"}}}
	ref := &corev1.ConfigMap{ObjectMeta: meta(mine, "my-ref", componentRef), Data: map[string]string{"network": "office", "tenant": "team-a"}}
	ref.Labels[v1alpha1.LabelEnvironment] = env.Name
	state := &corev1.Secret{ObjectMeta: meta(theirs, mine.name+"-state", componentNetwork), Data: map[string][]byte{"machine-key.pem": []byte("theirs")}}
	job := &batchv1.Job{ObjectMeta: meta(theirs, mine.name+"-key", componentEnroll)}
	public := &corev1.ConfigMap{ObjectMeta: meta(theirs, mine.name+"-key", componentNetwork), Data: map[string]string{"machine.pub": "theirs"}}
	own := &corev1.Secret{ObjectMeta: meta(mine, "mine", componentNetwork)}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(env, ref, state, job, public, own).Build()
	w := &work{Phase: New(Options{Namespace: "connectors"}), ctx: context.Background(), env: env, req: phase.Request{Client: c, Environment: env}}

	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "belongs to something else") {
			t.Errorf("%s: %v, want a refusal", what, err)
		}
	}
	refused("writing over a Secret", w.apply(mine, &corev1.Secret{ObjectMeta: meta(mine, state.Name, componentNetwork)}))
	_, err := w.job(mine, job.Name)
	refused("using a Job", err)
	_, _, err = w.publicKey(mine, state.Name)
	refused("handing out a key", err)

	// Letting go of the connector removes this tenant's objects only.
	if problem, err := w.releaseShared("", false); problem != nil || err != nil {
		t.Fatalf("releaseShared = %+v, %v", problem, err)
	}
	for _, obj := range []client.Object{state, job, public} {
		if err := c.Get(w.ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Errorf("another tenant's %T was removed: %v", obj, err)
		}
	}
	for _, obj := range []client.Object{own, ref} {
		if err := c.Get(w.ctx, client.ObjectKeyFromObject(obj), obj); err == nil {
			t.Errorf("%T %s was left behind", obj, obj.GetName())
		}
	}
}

// A shared connector signs in on port 443 and carries requests on port 7844.
// With 443 alone it enrolls, starts, and never connects.
func TestASharedConnectorMayReachTheTunnelPort(t *testing.T) {
	type open struct {
		protocol corev1.Protocol
		port     int32
	}
	public := map[open]bool{}
	for _, rule := range sharedEgress("team-a", nil) {
		for _, peer := range rule.To {
			if peer.IPBlock == nil {
				continue
			}
			if !slices.Contains([]string{"0.0.0.0/0", "::/0"}, peer.IPBlock.CIDR) || len(peer.IPBlock.Except) == 0 {
				t.Errorf("addresses inside the cluster are reachable: %+v", peer.IPBlock)
			}
			if len(rule.Ports) == 0 {
				t.Error("every port of every public address is open")
			}
			for _, port := range rule.Ports {
				public[open{*port.Protocol, port.Port.IntVal}] = true
			}
		}
	}
	want := map[open]bool{{corev1.ProtocolTCP, 443}: true, {corev1.ProtocolTCP, 7844}: true, {corev1.ProtocolUDP, 7844}: true}
	if !maps.Equal(public, want) {
		t.Errorf("open to public addresses: %v, want %v", public, want)
	}
}

// An enrollment is for one machine key. With a new key the old one cannot
// work any more, although it is still in the Secret and its Job succeeded:
// the person has to be told so, not that the connector is starting.
func TestANewMachineKeyNeedsANewEnrollment(t *testing.T) {
	ctx := context.Background()
	w := newRulesWorld(t, v1alpha1.KindProduction)
	w.cfg.Network.EnrollmentTokenSecretRef = &SecretKeyRef{Name: "enrollment"}
	s := sharedFor("team", "office")
	state := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "connectors", Name: s.name + "-state", Labels: s.labels(componentNetwork)}}
	for _, obj := range []client.Object{state, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "enrollment"},
		Data: map[string][]byte{"enrollment": []byte("token")}}} {
		if err := w.c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	// enroll ends whatever Job is going in the given way first.
	enroll := func(public string, ended batchv1.JobConditionType) *waiting {
		t.Helper()
		var jobs batchv1.JobList
		if err := w.c.List(ctx, &jobs, client.InNamespace("connectors")); err != nil {
			t.Fatal(err)
		}
		for i := range jobs.Items {
			if phase.StateOf(&jobs.Items[i]) == phase.JobRunning {
				jobs.Items[i].Status.Conditions = []batchv1.JobCondition{{Type: ended, Status: corev1.ConditionTrue}}
				if err := w.c.Status().Update(ctx, &jobs.Items[i]); err != nil {
					t.Fatal(err)
				}
			}
		}
		problem, err := w.work().enroll(s, state, public)
		if err != nil || problem == nil {
			t.Fatalf("enroll = %+v, %v", problem, err)
		}
		return problem
	}
	enroll("old key", batchv1.JobComplete)
	if got := enroll("old key", batchv1.JobComplete); !strings.Contains(got.message, "starting the connector") {
		t.Fatalf("after enrolling: %s", got.message)
	}
	if got := enroll("new key", batchv1.JobComplete); !strings.Contains(got.message, "enrolling the connector") {
		t.Fatalf("with a new key: %s", got.message)
	}
	if got := enroll("new key", batchv1.JobFailed); !got.failed || !strings.Contains(got.message, "a new enrollment is needed") || !strings.Contains(got.message, "new key") {
		t.Errorf("after the old enrollment was refused: %+v", got)
	}
}

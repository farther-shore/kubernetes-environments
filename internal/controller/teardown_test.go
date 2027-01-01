package controller_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/phase/connection"
)

// Another network means another connector: the old one is let go once the
// rules have moved. Taking the phase out removes the rules, the way in and
// the connector, while the environment lives on.
func TestChangingTheNetworkAndTurningTheConnectionOff(t *testing.T) {
	platform.AddNetwork("net_before", "before")
	platform.AddNetwork("net_after", "after")
	configure := withBusiness(t, "team-a", "biz-moving", "fsk_moving")
	config := func(name string) connection.Config {
		return connection.Config{
			Previews: connection.ModeConfig{Mode: connection.ModeNone},
			Backends: []connection.Backend{{Backend: "api", Service: "web"}},
			Network:  &connection.Network{Name: name, ID: "net_" + name, EnrollmentTokenSecretRef: &connection.SecretKeyRef{Name: name + "-enrollment"}},
		}
	}
	p := newProject(t, "team-a", "moving", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		configure(spec)
		phases(t, spec, connection.Name, config("before"))
	})
	connectors := func() string {
		var names []string
		for _, d := range connectorsOf(t)["team-a"] {
			for _, network := range []string{"before", "after"} {
				if strings.HasPrefix(d.Name, "connector-"+network+"-") {
					names = append(names, network)
				}
			}
		}
		return strings.Join(names, ",")
	}
	p.sync()
	enroll(t, p, "before", "net_before", "before-enrollment")
	waitUntilReady(t, p.production())
	if got := connectors(); got != "before" {
		t.Fatalf("connectors = %q", got)
	}

	p.update(func(spec *v1alpha1.ProjectSpec) { phases(t, spec, connection.Name, config("after")) })
	enroll(t, p, "after", "net_after", "after-enrollment")
	eventually(t, "the first network's connector to be let go", func() error {
		if got := connectors(); got != "after" {
			return fmt.Errorf("connectors = %q", got)
		}
		return nil
	})
	waitUntilReady(t, p.production())
	if rules := rulesOf("biz-moving"); len(rules) != 1 || rules[0].Network != "net_after" {
		t.Errorf("rules = %+v, want one on the new network", rules)
	}

	p.update(func(spec *v1alpha1.ProjectSpec) { delete(spec.Phases, connection.Name) })
	eventually(t, "the connection to be undone", func() error {
		if rules := rulesOf("biz-moving"); len(rules) != 0 {
			return fmt.Errorf("rules = %+v", rules)
		}
		if got := connectors(); got != "" {
			return fmt.Errorf("connectors = %q", got)
		}
		for _, obj := range []client.Object{
			&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: p.production(), Name: "allow-connector-web"}},
			&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: p.production(), Name: "connector"}},
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: p.production(), Name: "connection-state"}},
		} {
			if err := gone(obj); err != nil {
				return err
			}
		}
		return nil
	})
	if env := waitUntilReady(t, p.production()); len(env.Status.ActivePhases) != 0 || len(env.Status.PhaseState) != 0 {
		t.Errorf("activePhases = %v, phaseState = %v", env.Status.ActivePhases, env.Status.PhaseState)
	}
}

// Git hosts that never answer hold up their own Projects and nobody else's.
func TestOneSlowRepositoryDoesNotHoldUpTheOthers(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slow.Close)
	for _, name := range []string{"slow-a", "slow-b", "slow-c"} {
		newProject(t, operatorNamespace, name, stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) { spec.Repository.APIURL = slow.URL })
	}
	t.Cleanup(func() { close(release) }) // first of the clean-ups to run
	time.Sleep(500 * time.Millisecond)   // let the three be picked up
	start := time.Now()
	newProject(t, operatorNamespace, "quick", stackYAML(web("web")), nil)
	waitForEnvironment(t, "quick-production", nil)
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the project waited %s behind three slow ones", took.Round(time.Second))
	}
}

// A Project's own secrets are copied under names the Project chooses. Such a
// name can never be one the operator keeps its own Secrets under.
func TestAProjectSecretCannotTakeAReservedName(t *testing.T) {
	reserved := []string{v1alpha1.BusinessSecretName, "connection-state", "connector-state"}
	makeSecret(t, operatorNamespace, "reserve-source", map[string]string{"KEY": "value"})
	p := newProject(t, operatorNamespace, "reserve", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		for _, name := range append([]string{"allowed"}, reserved...) {
			spec.Secrets = append(spec.Secrets, v1alpha1.ProjectSecret{Name: name, SecretRef: corev1.LocalObjectReference{Name: "reserve-source"}})
		}
	})
	p.sync()
	eventually(t, "the allowed secret to be copied", func() error {
		_, err := secretOf("reserve-production", "allowed")
		return err
	})
	consistently(t, "the reserved names to stay free", func() error {
		for _, name := range reserved {
			if err := gone(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "reserve-production", Name: name}}); err != nil {
				return err
			}
		}
		return nil
	})
	env, err := getEnvironment("reserve-production")
	if err != nil {
		t.Fatal(err)
	}
	said := fmt.Sprintf("%+v", env.Status)
	for _, name := range reserved {
		if !strings.Contains(said, fmt.Sprintf("project secret %q: the name is one the operator uses", name)) {
			t.Errorf("nothing says why %s was not copied: %s", name, said)
		}
	}
}

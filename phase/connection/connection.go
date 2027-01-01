// Package connection is the phase that gives an environment's services a
// private connection to Farther Shore, so that the platform can reach
// backends that have no public address. It runs the Farther Shore connector
// in one of two ways:
//
//   - network: one shared connector per private network and tenant serves
//     every environment of that tenant that names the network, production
//     included. A tenant is one namespace that holds Projects: Projects in
//     the same namespace share a connector, Projects in different
//     namespaces never do. Each environment registers a rule that sends its
//     backend's requests to its own Service.
//   - relay: one small connector per backend runs inside the environment's
//     own namespace. It needs nothing but the business's secret key and
//     serves previews only.
//
// How the connector image is driven is in contract.go, and only there. See
// docs/connection.md.
package connection

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/phase"
)

const (
	// Name is the phase's name and its key in spec.phases.
	Name = "connection"

	fieldOwner = client.FieldOwner("kubernetes-environments-connection")

	// AnnotationSkipCleanup on an Environment lets it go on, or go, without
	// its rules being removed first. Any value works.
	AnnotationSkipCleanup = "environments.farthershore.com/skip-connection-cleanup"

	// LabelNetwork marks everything that belongs to one shared connector.
	LabelNetwork = "environments.farthershore.com/network"

	componentRelay   = "connector"
	componentJob     = "connection-job"
	componentPolicy  = "connection-policy"
	componentNetwork = "network-connector"
	componentEnroll  = "network-connector-enroll"
	componentRef     = "network-connector-ref"

	stateName  = "connection-state"
	policyName = "connector"

	// ProductionEnvironment is what the production environment is called on
	// Farther Shore.
	ProductionEnvironment = "production"
	// DefaultEnvironmentTemplate names a preview's environment on Farther Shore.
	DefaultEnvironmentTemplate = "pr-{{.PullRequest}}"
)

// Modes of the phase.
const (
	ModeNetwork = "network"
	ModeRelay   = "relay"
	ModeNone    = "none"
)

// Config is spec.phases.connection of a Project.
type Config struct {
	// Production says how the production environment connects, and with it
	// the project's other long-lived ones. Default: network.
	Production ModeConfig `json:"production,omitempty"`
	// Previews says how preview environments connect. Default: relay.
	Previews ModeConfig `json:"previews,omitempty"`
	// Backends maps each Farther Shore backend to the service of the stack
	// that serves it.
	Backends []Backend `json:"backends"`
	// Network is the private network of network mode.
	Network *Network `json:"network,omitempty"`
	// EnvironmentTemplate names a preview's environment on Farther Shore.
	// Default "pr-{{.PullRequest}}". Production is always "production", and an
	// environment the Project lists has the name it has there.
	EnvironmentTemplate string `json:"environmentTemplate,omitempty"`
}

// ModeConfig selects a mode.
type ModeConfig struct {
	// Mode is "network", "relay" or "none".
	Mode string `json:"mode,omitempty"`
}

// Backend maps one backend to one service.
type Backend struct {
	// Backend is the backend's slug on Farther Shore.
	Backend string `json:"backend"`
	// Service is the name of a service in the stack file.
	Service string `json:"service"`
	// Port defaults to the service's port in the stack file. Another port
	// the service's pods listen on may be named instead: the phase then
	// adds it to the service's Service, so that it can be reached.
	Port int32 `json:"port,omitempty"`
}

// Network names a private network and how to join it.
type Network struct {
	// Name of the network. Environments of Projects in the same namespace
	// that name the same network share one connector. Projects in another
	// namespace get a connector of their own, even for the same name.
	Name string `json:"name"`
	// ID of the network, as `farthershore networks list` shows it.
	// Rules are registered against it. Default: Name.
	ID string `json:"id,omitempty"`
	// EnrollmentTokenSecretRef points at a Secret, in the Project's
	// namespace, holding an enrollment for the network. It is used once,
	// when the network has no connector for this namespace yet.
	EnrollmentTokenSecretRef *SecretKeyRef `json:"enrollmentTokenSecretRef,omitempty"`
}

// SecretKeyRef selects one key of a Secret.
type SecretKeyRef struct {
	Name string `json:"name"`
	// Key defaults to "enrollment".
	Key string `json:"key,omitempty"`
}

// Options are the operator's own settings for the phase.
type Options struct {
	// Image is the connector image. It is the operator's setting and no
	// Project can change it: a connector holds a credential of the private
	// network, so what runs as one is decided by whoever runs the operator.
	Image string
	// Resources of every connector container. Default: a small request and
	// a memory limit.
	Resources corev1.ResourceRequirements
	// Replicas of each shared connector. Default 2.
	Replicas int32
	// HelperImage holds the operator's helper program at /helper.
	HelperImage string
	// Logins are what both images are pulled with.
	Logins phase.Logins
	// APIURL overrides the Farther Shore API connectors talk to.
	APIURL string
	// Namespace holds the shared connectors.
	Namespace string
	// ExtraEgress are extra places connector pods may connect to.
	ExtraEgress []phase.Peer
	// PodDefaults are added to every pod the phase runs.
	PodDefaults phase.PodDefaults
	// Logs reads what rule Jobs printed.
	Logs phase.Logs
	// Events, when set, records a warning on the Environment when a
	// connector needs a person.
	Events record.EventRecorder
	// RetryAfter is how long a failed rule Job is kept before it is tried
	// again. Default one minute.
	RetryAfter time.Duration
	// RecheckAfter is how long a registered rule is taken to still exist on
	// Farther Shore before the operator asks again. Default ten minutes.
	RecheckAfter time.Duration
	// Now is the clock. Default time.Now.
	Now func() time.Time
}

// Phase is the connection phase.
type Phase struct{ Options }

// New returns the phase with defaults filled in.
func New(opts Options) Phase {
	if opts.Image == "" {
		opts.Image = DefaultImage
	}
	if opts.Namespace == "" {
		opts.Namespace = "environments-connectors"
	}
	if opts.Logs == nil {
		opts.Logs = phase.NoLogs{}
	}
	if opts.RetryAfter <= 0 {
		opts.RetryAfter = time.Minute
	}
	if opts.RecheckAfter <= 0 {
		opts.RecheckAfter = 10 * time.Minute
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Replicas <= 0 {
		opts.Replicas = 2
	}
	return Phase{opts}
}

// Name implements phase.Phase.
func (Phase) Name() string { return Name }

// Enabled implements phase.Phase. An environment whose mode is "none" has
// the phase turned off: what an earlier mode did is undone by Teardown. A
// broken configuration counts as on, so that Reconcile says what is wrong.
func (p Phase) Enabled(req phase.Request) bool {
	if len(req.Config.Raw) == 0 {
		return false
	}
	w, problem := p.load(context.Background(), req)
	return problem != nil || w.mode() != ModeNone
}

// work is one call of the phase for one environment.
type work struct {
	Phase
	ctx context.Context
	req phase.Request
	env *v1alpha1.Environment
	cfg Config
	// environment is the environment's name on Farther Shore.
	environment string
	// notes are things a person should know that do not stop the phase.
	notes []string
	// unreachable is the first backend mapped to something the connector
	// could never reach. It only matters where the environment connects.
	unreachable *waiting
}

// note keeps a remark for a person: an event on the Environment and, when
// the environment is being deleted, a line on its pull request.
func (w *work) note(format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	w.notes = append(w.notes, message)
	if w.Events != nil {
		w.Events.Event(w.env, corev1.EventTypeWarning, "ConnectionRule", message)
	}
}

// waiting is a reason the phase is not done; failed marks one that needs a
// person.
type waiting struct {
	message string
	failed  bool
	after   time.Duration
	// explained marks a failure whose message is already a sentence for a
	// person, not what a command printed.
	explained bool
	// passing says that this ends without anyone doing anything.
	passing bool
}

func wait(format string, args ...any) *waiting {
	return &waiting{message: fmt.Sprintf(format, args...)}
}

func fail(format string, args ...any) *waiting {
	return &waiting{message: fmt.Sprintf(format, args...), failed: true}
}

func (p Phase) load(ctx context.Context, req phase.Request) (*work, *waiting) {
	w := &work{Phase: p, ctx: ctx, req: req, env: req.Environment}
	if len(req.Config.Raw) > 0 {
		if err := phase.DecodeConfig(req.Config, &w.cfg); err != nil {
			return w, fail("invalid configuration: %v", err)
		}
	}
	cfg := &w.cfg
	if cfg.Production.Mode == "" {
		cfg.Production.Mode = ModeNetwork
	}
	if cfg.Previews.Mode == "" {
		cfg.Previews.Mode = ModeRelay
	}
	for name, mode := range map[string]string{"production": cfg.Production.Mode, "previews": cfg.Previews.Mode} {
		if mode != ModeNetwork && mode != ModeRelay && mode != ModeNone {
			return w, fail(`invalid configuration: %s.mode is %q; use "network", "relay" or "none"`, name, mode)
		}
	}
	if cfg.Production.Mode == ModeRelay {
		return w, fail(`invalid configuration: production.mode cannot be "relay": a relay serves previews only; use "network"`)
	}
	seen := map[string]bool{}
	for i := range cfg.Backends {
		b := &cfg.Backends[i]
		if b.Backend == "" || b.Service == "" {
			return w, fail("invalid configuration: backends[%d] needs both backend and service", i)
		}
		if seen[key(b.Backend)] {
			return w, fail("invalid configuration: backend %q is listed twice", b.Backend)
		}
		seen[key(b.Backend)] = true
		// The connector reaches a backend through the Service of its stack
		// service. Only a web service has one. A port other than the
		// service's own is added to that Service by ensurePorts; without
		// that the rule would be registered and never reachable.
		found := false
		for _, svc := range w.env.Spec.Stack.Services {
			if svc.Name != b.Service {
				continue
			}
			found = true
			if svc.Type != "" && svc.Type != v1alpha1.ServiceWeb && w.unreachable == nil {
				w.unreachable = fail("invalid configuration: backend %q: service %q is a %s service, which has no address to connect to; map the backend to a web service",
					b.Backend, b.Service, svc.Type)
			}
			if b.Port == 0 {
				b.Port = svc.Port
			}
		}
		if !found && w.unreachable == nil {
			w.unreachable = fail("invalid configuration: backend %q: there is no service %q in the stack file", b.Backend, b.Service)
		}
	}
	// A service that a focused preview skips has nothing to connect to.
	configured := len(cfg.Backends)
	cfg.Backends = slices.DeleteFunc(cfg.Backends, func(b Backend) bool { return w.env.Spec.Skips(b.Service) })
	if configured > 0 && len(cfg.Backends) == 0 {
		cfg.Previews.Mode = ModeNone
	}
	if cfg.EnvironmentTemplate == "" {
		cfg.EnvironmentTemplate = DefaultEnvironmentTemplate
	}
	w.environment = string(w.env.Spec.Audience())
	if w.env.Spec.Kind == v1alpha1.KindPreview {
		name, err := phase.Render(cfg.EnvironmentTemplate, phase.DataFor(w.env))
		if err != nil || name == "" {
			return w, fail("invalid configuration: environmentTemplate %q: %v", cfg.EnvironmentTemplate, err)
		}
		// "Production" is close enough to be a mistake as well.
		if strings.EqualFold(strings.TrimSpace(name), ProductionEnvironment) {
			return w, fail("invalid configuration: environmentTemplate %q gives the environment name %q for this preview, which is production's; "+
				"use a name that only previews have, such as %q", cfg.EnvironmentTemplate, name, DefaultEnvironmentTemplate)
		}
		if req.Project != nil && slices.ContainsFunc(req.Project.Spec.Environments, func(e v1alpha1.PersistentEnvironment) bool {
			return strings.EqualFold(strings.TrimSpace(name), e.Name)
		}) {
			return w, fail("invalid configuration: environmentTemplate %q gives the environment name %q for this preview, which is one of the project's environments; "+
				"use a name that only previews have, such as %q", cfg.EnvironmentTemplate, name, DefaultEnvironmentTemplate)
		}
		w.environment = name
	}
	return w, nil
}

func (w *work) mode() string {
	if w.env.Spec.Kind == v1alpha1.KindPreview {
		return w.cfg.Previews.Mode
	}
	return w.cfg.Production.Mode
}

func (w *work) connector() connectorInput {
	return connectorInput{Image: w.Image, Resources: w.Resources, APIURL: w.APIURL}
}

func (w *work) labels(component string) map[string]string { return phase.Labels(w.env, component) }

// key turns a backend's slug into something usable in object names.
func key(backend string) string { return phase.UniqueDNSName(backend, 30) }

// Reconcile implements phase.Phase.
func (p Phase) Reconcile(ctx context.Context, req phase.Request) (phase.Result, error) {
	w, problem := p.load(ctx, req)
	if problem == nil {
		var err error
		problem, err = w.reconcile()
		if err != nil {
			return phase.Result{}, err
		}
	}
	if problem != nil {
		after := problem.after
		if after <= 0 && !problem.failed {
			after = 5 * time.Second
		}
		return phase.Result{Message: problem.message, Failed: problem.failed, RequeueAfter: after}, nil
	}
	return phase.Result{Ready: true}, nil
}

func (w *work) reconcile() (*waiting, error) {
	mode := w.mode()
	// Whatever the other mode left behind goes first.
	if mode != ModeRelay {
		if problem, err := w.cleanRelay(); problem != nil || err != nil {
			return problem, err
		}
	}
	if mode != ModeNetwork {
		if problem, err := w.cleanNetwork(); problem != nil || err != nil {
			return problem, err
		}
	}
	if len(w.cfg.Backends) == 0 {
		return fail("invalid configuration: backends is empty; list the backends to connect"), nil
	}
	if w.unreachable != nil {
		return w.unreachable, nil
	}
	for _, b := range w.cfg.Backends {
		if b.Port == 0 {
			return fail("invalid configuration: backend %q: service %q has no port in the stack file; give the service a port there", b.Backend, b.Service), nil
		}
	}
	if err := w.ensurePorts(); err != nil {
		return nil, err
	}
	if problem, err := w.businessKey(); problem != nil || err != nil {
		return problem, err
	}
	if err := w.ensureEgress(); err != nil {
		return nil, err
	}
	if mode == ModeRelay {
		return w.relay()
	}
	return w.network()
}

// annotationPorts, on the Service of a stack service, lists the ports the
// phase added to it for backends that name a port of their own.
const annotationPorts = "environments.farthershore.com/connection-ports"

// portName names a port the phase added to a Service.
func portName(port int32) string { return fmt.Sprintf("connection-%d", port) }

// ensurePorts makes every backend's port reachable. A stack service's
// Service has the service's own port and no other, so a backend that names
// another port would get a target nothing answers on. The phase adds that
// port to the Service, as a field of its own: the operator's workload code
// goes on owning the Service's own port, and neither undoes the other.
func (w *work) ensurePorts() error {
	own := map[string]int32{}
	for _, svc := range w.env.Spec.Stack.Services {
		own[svc.Name] = svc.Port
	}
	extra := map[string][]int32{}
	for _, b := range w.cfg.Backends {
		if b.Port != 0 && b.Port != own[b.Service] && !slices.Contains(extra[b.Service], b.Port) {
			extra[b.Service] = append(extra[b.Service], b.Port)
		}
	}
	for service, ports := range extra {
		slices.Sort(ports)
		names := make([]string, len(ports))
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: service, Namespace: w.req.Namespace, Labels: w.labels("")},
			Spec:       corev1.ServiceSpec{Selector: map[string]string{v1alpha1.LabelService: service}},
		}
		for i, port := range ports {
			names[i] = fmt.Sprint(port)
			service.Spec.Ports = append(service.Spec.Ports, corev1.ServicePort{
				Name: portName(port), Port: port, TargetPort: intstr.FromInt32(port), Protocol: corev1.ProtocolTCP,
			})
		}
		service.Annotations = map[string]string{annotationPorts: strings.Join(names, ",")}
		if err := phase.Own(w.env, service, w.req.Client); err != nil {
			return err
		}
		if err := phase.Apply(w.ctx, w.req.Client, service, fieldOwner); err != nil {
			return err
		}
	}
	return w.releasePorts(extra)
}

// releasePorts takes the ports the phase added off every Service but those
// in keep. A Service left with no port at all is one only the phase wrote
// to, and is removed.
func (w *work) releasePorts(keep map[string][]int32) error {
	var list corev1.ServiceList
	if err := w.req.Client.List(w.ctx, &list, client.InNamespace(w.req.Namespace),
		client.MatchingLabels{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue}); err != nil {
		return err
	}
	for i := range list.Items {
		service := &list.Items[i]
		if _, kept := keep[service.Name]; kept || service.Annotations[annotationPorts] == "" {
			continue
		}
		others := 0
		for _, port := range service.Spec.Ports {
			if port.Name != portName(port.Port) {
				others++
			}
		}
		if others == 0 {
			if err := client.IgnoreNotFound(w.req.Client.Delete(w.ctx, service)); err != nil {
				return err
			}
			continue
		}
		// Applying the Service with nothing in it gives up what the phase
		// set: its ports and the annotation. The rest is not the phase's.
		empty := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: service.Name, Namespace: service.Namespace}}
		if err := phase.Apply(w.ctx, w.req.Client, empty, fieldOwner); err != nil {
			return err
		}
	}
	return nil
}

// businessKey checks that the environment holds its business's secret key.
func (w *work) businessKey() (*waiting, error) {
	data, err := phase.SecretData(w.ctx, w.req.Client, w.req.Namespace, v1alpha1.BusinessSecretName)
	if err != nil {
		return nil, err
	}
	if len(data[v1alpha1.BusinessSecretKey]) > 0 {
		return nil, nil
	}
	if w.req.Project != nil && w.req.Project.Spec.Business == nil {
		return fail("the Project has no spec.business: a private connection needs the business's secret key"), nil
	}
	if w.req.Project != nil && !phase.IsProduction(w.env) && w.req.Project.Spec.Business.PreviewSecretKeyRef == nil {
		if w.env.Spec.Kind == v1alpha1.KindPersistent {
			return fail("only production is given the business's production secret key, and the Project names no key for environment %q: "+
				"set spec.business.previewSecretKeyRef to a Secret holding a key that every environment but production uses", w.env.Spec.Name), nil
		}
		return fail("previews are never given the business's production secret key, and the Project names no key for them: " +
			"set spec.business.previewSecretKeyRef to a Secret holding a key previews may use, or set previews.mode to \"none\""), nil
	}
	return wait("waiting for the business's secret key"), nil
}

// ensureEgress lets the connector pods of this namespace reach Farther
// Shore even where the environment's own pods may not reach the internet.
func (w *work) ensureEgress() error {
	policy := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: w.req.Namespace, Labels: w.labels("")},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: v1alpha1.LabelComponent, Operator: metav1.LabelSelectorOpIn, Values: []string{componentRelay, componentJob},
			}}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      phase.Egress(true, w.ExtraEgress...),
		},
	}
	return phase.Apply(w.ctx, w.req.Client, policy, fieldOwner)
}

// --- relay mode -------------------------------------------------------------

func relayName(backend string) string { return "connector-" + key(backend) }

func (w *work) relay() (*waiting, error) {
	keyData, err := phase.SecretData(w.ctx, w.req.Client, w.req.Namespace, v1alpha1.BusinessSecretName)
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	var pending []string
	for _, b := range w.cfg.Backends {
		name := relayName(b.Backend)
		wanted[name] = true
		labels := w.labels(componentRelay)
		labels["environments.farthershore.com/backend"] = key(b.Backend)
		selector := map[string]string{v1alpha1.LabelComponent: componentRelay, "environments.farthershore.com/backend": key(b.Backend)}
		// Inside its own namespace the connector reaches the service by name.
		target := fmt.Sprintf("http://%s:%d", b.Service, b.Port)
		pod, err := w.podSpec(w.req.Namespace, relayContainer(w.connector(), v1alpha1.BusinessSecretName, b.Backend, w.environment, target))
		if err != nil {
			return nil, err
		}
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: w.req.Namespace, Labels: labels},
			Spec: appsv1.DeploymentSpec{
				// One client per backend and environment: a second would
				// replace the first, so the old pod stops before the new starts.
				Replicas: ptr.To[int32](1),
				Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
				Selector: &metav1.LabelSelector{MatchLabels: selector},
				// A changed key restarts the connector with it.
				Template: w.PodDefaults.Template(labels, map[string]string{"environments.farthershore.com/key-digest": phase.Digest(keyData)}, pod),
			},
		}
		if err := phase.Own(w.env, deployment, w.req.Client); err != nil {
			return nil, err
		}
		if err := phase.Apply(w.ctx, w.req.Client, deployment, fieldOwner); err != nil {
			return nil, err
		}
		if !available(deployment) {
			pending = append(pending, b.Backend)
		}
	}
	if err := w.deleteRelays(wanted); err != nil {
		return nil, err
	}
	if len(pending) > 0 {
		if problem, err := w.imageProblem(w.req.Namespace, map[string]string{v1alpha1.LabelComponent: componentRelay}); problem != nil || err != nil {
			return problem, err
		}
		return wait("waiting for the connector of backend %s to connect to environment %q on Farther Shore; if this does not change, check that the environment exists there and that the backend uses a private connection",
			quoted(pending), w.environment), nil
	}
	return nil, nil
}

// podSpec is the pod of one connector container, for a namespace.
func (w *work) podSpec(namespace string, container corev1.Container) (corev1.PodSpec, error) {
	logins, err := w.Logins.For(w.ctx, w.req.Client, namespace)
	if err != nil {
		return corev1.PodSpec{}, err
	}
	defaults, err := w.PodDefaults.VolumesIn(w.ctx, w.req.Client, w.Logins.Namespace, namespace)
	return corev1.PodSpec{
		ImagePullSecrets:              logins,
		Containers:                    []corev1.Container{container},
		Volumes:                       append(volumes(), defaults...),
		AutomountServiceAccountToken:  ptr.To(false),
		EnableServiceLinks:            ptr.To(false),
		TerminationGracePeriodSeconds: ptr.To(stopSeconds),
		SecurityContext:               &corev1.PodSecurityContext{FSGroup: ptr.To(connectorUser)},
	}, err
}

func available(d *appsv1.Deployment) bool {
	return d.Status.ObservedGeneration >= d.Generation && d.Status.AvailableReplicas >= 1 && d.Status.UpdatedReplicas >= 1
}

// deleteRelays removes the relay Deployments that are not wanted.
func (w *work) deleteRelays(wanted map[string]bool) error {
	var list appsv1.DeploymentList
	if err := w.req.Client.List(w.ctx, &list, client.InNamespace(w.req.Namespace),
		client.MatchingLabels{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue, v1alpha1.LabelComponent: componentRelay}); err != nil {
		return err
	}
	for i := range list.Items {
		if wanted[list.Items[i].Name] {
			continue
		}
		if err := client.IgnoreNotFound(w.req.Client.Delete(w.ctx, &list.Items[i])); err != nil {
			return err
		}
	}
	return nil
}

// cleanRelay stops every relay of the environment and waits for its pods.
func (w *work) cleanRelay() (*waiting, error) {
	if err := w.deleteRelays(nil); err != nil {
		return nil, err
	}
	gone, err := phase.PodsGone(w.ctx, w.req.Client, w.req.Namespace, map[string]string{v1alpha1.LabelComponent: componentRelay})
	if err != nil || gone {
		return nil, err
	}
	return wait("waiting for the environment's connectors to stop"), nil
}

func quoted(names []string) string {
	sort.Strings(names)
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = fmt.Sprintf("%q", name)
	}
	return strings.Join(out, ", ")
}

// --- clean-up -----------------------------------------------------------------

// Finalize implements phase.Phase.
func (p Phase) Finalize(ctx context.Context, req phase.Request) (bool, error) {
	teardown, err := p.Teardown(ctx, req)
	return teardown.Done, err
}

// Teardown implements phase.Finalizer: stop the environment's relays, take
// its rules off the network and, when it was the last one using it, remove
// the shared connector.
func (p Phase) Teardown(ctx context.Context, req phase.Request) (phase.Teardown, error) {
	w, _ := p.load(ctx, req) // a broken configuration must not block clean-up
	if _, skip := req.Environment.Annotations[AnnotationSkipCleanup]; skip {
		if _, err := w.releaseShared("", true); err != nil {
			return phase.Teardown{}, err
		}
		return phase.Teardown{Done: true, Notes: []string{
			"The private connection was not cleaned up because the environment carries the annotation " + AnnotationSkipCleanup +
				"; rules it registered may still exist on Farther Shore."}}, nil
	}
	problem, err := w.cleanRelay()
	if problem == nil && err == nil {
		problem, err = w.cleanNetwork()
	}
	if err != nil {
		return phase.Teardown{}, err
	}
	if problem != nil {
		message := problem.message
		if problem.failed {
			message += fmt.Sprintf("\nTo delete the environment anyway, set the annotation %s on it.", AnnotationSkipCleanup)
		}
		return phase.Teardown{Message: message, Failed: problem.failed, RequeueAfter: problem.after, Notes: w.notes}, nil
	}
	if err := w.releasePorts(nil); err != nil {
		return phase.Teardown{}, err
	}
	// What is left in the namespace is of no use without the phase.
	for _, obj := range []client.Object{
		&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: req.Namespace}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: stateName, Namespace: req.Namespace}},
	} {
		if err := client.IgnoreNotFound(req.Client.Delete(ctx, obj)); err != nil {
			return phase.Teardown{}, err
		}
	}
	return phase.Teardown{Done: true, Notes: w.notes}, nil
}

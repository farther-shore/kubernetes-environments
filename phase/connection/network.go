package connection

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/phase"
)

// --- the shared connector -----------------------------------------------------

// shared names the connector of one network for one tenant. A tenant is a
// namespace that holds Projects: the environments of every Project in that
// namespace that name the network use the same connector, and no
// environment of a Project in another namespace ever does.
type shared struct {
	tenant, network string
	// key identifies the connector in labels; name is the name of its objects.
	key, name string
}

// sharedFor names a connector. Connectors of every tenant live in one
// namespace, and a tenant chooses its networks' names, so the names carry a
// hash nobody can steer. Even so, an object is only changed or removed after
// a look at whose it is. The name leaves room for "-enroll-" and eight more
// characters in a Job's 63.
func sharedFor(tenant, network string) shared {
	k := phase.StrongHash("network", tenant, network)
	return shared{tenant: tenant, network: network, key: k, name: "connector-" + phase.DNSName(network, 10) + "-" + k}
}

// owns reports whether an object of the connectors' namespace is part of
// this connector.
func (s shared) owns(obj client.Object) bool {
	return obj.GetLabels()[v1alpha1.LabelTenant] == s.tenant && obj.GetLabels()[LabelNetwork] == s.key
}

func (s shared) taken(obj client.Object) error {
	return fmt.Errorf("network %q: %T %q in namespace %q belongs to something else and is left alone; remove it, or give the network another name",
		s.network, obj, obj.GetName(), obj.GetNamespace())
}

// apply writes one object of a shared connector, unless an object of that
// name is somebody else's.
func (w *work) apply(s shared, obj client.Object) error {
	switch obj.(type) {
	case *corev1.ServiceAccount, *rbacv1.Role, *rbacv1.RoleBinding:
		// Not readable with the operator's permissions. They are named
		// after the connector like its state Secret, which is checked first.
	default:
		existing := obj.DeepCopyObject().(client.Object)
		err := w.req.Client.Get(w.ctx, client.ObjectKeyFromObject(obj), existing)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		if err == nil && !s.owns(existing) {
			return s.taken(existing)
		}
	}
	return phase.Apply(w.ctx, w.req.Client, obj, fieldOwner)
}

// job is phase.GetJob for a Job of a shared connector.
func (w *work) job(s shared, name string) (phase.JobState, error) {
	job, state, err := phase.GetJob(w.ctx, w.req.Client, w.Namespace, name)
	if err == nil && job != nil && !s.owns(job) {
		return state, s.taken(job)
	}
	return state, err
}

func (s shared) labels(component string) map[string]string {
	return map[string]string{
		v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue,
		v1alpha1.LabelComponent: component,
		LabelNetwork:            s.key,
		v1alpha1.LabelTenant:    s.tenant,
	}
}

func (s shared) refName(environment string) string {
	return s.name + "-ref-" + phase.Hash(environment)
}

func (w *work) network() (*waiting, error) {
	net := w.cfg.Network
	if net == nil || net.Name == "" {
		return fail(`invalid configuration: network mode needs network.name`), nil
	}
	s := sharedFor(w.env.Spec.ProjectRef.Namespace, net.Name)
	connector, err := w.ensureShared(s)
	if err != nil {
		return nil, err
	}
	if connector != nil && connector.failed {
		return connector, nil
	}
	if err := w.allowConnector(s); err != nil {
		return nil, err
	}
	rules, err := w.ensureRules()
	if err != nil {
		return nil, err
	}
	if rules != nil {
		// What passes by itself does not hide what the connector waits for,
		// which may be a person.
		if rules.passing && connector != nil {
			return connector, nil
		}
		return rules, nil
	}
	// The Project may have named another network before: the rules have moved
	// by now, so the connector of that one is let go.
	if problem, err := w.releaseShared(s.key, false); problem != nil || err != nil {
		return problem, err
	}
	return connector, nil
}

// ensureShared makes sure the network's connector exists and counts this
// environment among its users.
func (w *work) ensureShared(s shared) (*waiting, error) {
	c, ctx := w.req.Client, w.ctx
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: w.Namespace, Labels: map[string]string{
		v1alpha1.LabelManagedBy:              v1alpha1.ManagedByValue,
		"pod-security.kubernetes.io/enforce": "restricted",
	}}}
	if err := phase.Apply(ctx, c, namespace, fieldOwner); err != nil {
		return nil, err
	}
	unlock, busy, err := w.lockConnector(s.key, s.network)
	defer unlock()
	if busy != nil || err != nil {
		return busy, err
	}

	// This environment uses the connector. The connector is removed when
	// the last such note is.
	ref := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: s.refName(w.env.Name), Namespace: w.Namespace, Labels: s.labels(componentRef)},
		Data: map[string]string{
			"environment": w.env.Name,
			"project":     w.env.Spec.ProjectRef.Namespace + "/" + w.env.Spec.ProjectRef.Name,
			"tenant":      s.tenant,
			"network":     s.network,
		},
	}
	ref.Labels[v1alpha1.LabelEnvironment] = w.env.Name
	if err := w.apply(s, ref); err != nil {
		return nil, err
	}

	policy := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: s.name, Namespace: w.Namespace, Labels: s.labels(componentNetwork)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{LabelNetwork: s.key}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			// Nothing connects to a connector. It connects out: to Farther
			// Shore, and to the services of its own tenant's environment
			// namespaces. Never to another tenant's.
			Egress: sharedEgress(s.tenant, w.ExtraEgress),
		},
	}
	if err := w.apply(s, policy); err != nil {
		return nil, err
	}

	// The connector's saved state: its machine key and its credential.
	// Both are written by the connector itself, in the two Jobs below, and
	// kept in a Secret only the operator and those Jobs can touch.
	stateSecret := s.name + "-state"
	secret := &corev1.Secret{}
	err = c.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: stateSecret}, secret)
	if apierrors.IsNotFound(err) {
		secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: stateSecret, Namespace: w.Namespace, Labels: s.labels(componentNetwork)}}
		err = c.Create(ctx, secret)
	}
	if err != nil {
		return nil, err
	}
	if !s.owns(secret) {
		return nil, s.taken(secret)
	}
	state := secret.Data

	// 1. A key. An enrollment can only be created for a key that exists.
	if len(state[machineKeyFile]) == 0 {
		return w.makeKey(s, stateSecret)
	}
	public, problem, err := w.publicKey(s, stateSecret)
	if problem != nil || err != nil {
		return problem, err
	}

	// 2. Replicas, once there is a credential to give them.
	credential := credentialKey(state)
	up := false
	if credential != "" {
		if up, err = w.runShared(s, stateSecret, credential, state[credential]); err != nil {
			return nil, err
		}
	}
	if up {
		return nil, nil
	}
	if problem, err := w.imageProblem(w.Namespace, s.labels(componentNetwork)); problem != nil || err != nil {
		return problem, err
	}
	if public == "" {
		// There is a credential and the key's public half is not on record
		// any more. While the credential may still work it is kept. Once
		// the platform has refused it, nobody can be enrolled for this key
		// again, so the connector starts over with a new one.
		crashed, err := w.crashed(s)
		if err != nil {
			return nil, err
		}
		if !crashed {
			return wait("waiting for the connector of network %q to connect to Farther Shore", s.network), nil
		}
		return wait("network %q: creating the connector's key", s.network), w.newKey(s, stateSecret)
	}
	// 3. No credential, or one that does not work: enroll.
	return w.enroll(s, secret, public)
}

// runShared runs the replicas of a network's connector from its saved
// credential and reports whether one of them is connected.
func (w *work) runShared(s shared, stateSecret, credential string, content []byte) (bool, error) {
	// How many replicas, of which image, with which resources is the
	// operator's setting: no Project decides what runs with the network's
	// credential.
	replicas := w.Replicas
	labels := s.labels(componentNetwork)
	pod, err := w.podSpec(w.Namespace, networkContainer(w.connector(), s.network))
	if err != nil {
		return false, err
	}
	// Every replica reads the one credential and keeps a state directory
	// of its own.
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "credential", VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{
			SecretName: stateSecret, DefaultMode: ptr.To[int32](0o440),
			Items: []corev1.KeyToPath{{Key: credential, Path: credentialFile}},
		},
	}})
	// Replicas spread over nodes, so that one node going away leaves one,
	// and over zones where the cluster has several. Both are wishes: a
	// cluster of one node or one zone still runs every replica.
	pod.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
		MaxSkew: 1, TopologyKey: corev1.LabelTopologyZone, WhenUnsatisfiable: corev1.ScheduleAnyway,
		LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
	}}
	pod.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight: 100,
			PodAffinityTerm: corev1.PodAffinityTerm{
				TopologyKey:   corev1.LabelHostname,
				LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
			},
		}},
	}}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: s.name, Namespace: w.Namespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			// A roll-out never takes a working replica away before its
			// replacement is connected: a credential nobody renews for a
			// few minutes stops being accepted.
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType, RollingUpdate: &appsv1.RollingUpdateDeployment{
				MaxUnavailable: ptr.To(intstr.FromInt32(0)), MaxSurge: ptr.To(intstr.FromInt32(1)),
			}},
			// A new credential restarts the replicas with it.
			Template: w.PodDefaults.Template(labels, map[string]string{"environments.farthershore.com/credential-digest": phase.Digest(map[string][]byte{"c": content})}, pod),
		},
	}
	if err := w.apply(s, deployment); err != nil {
		return false, err
	}
	budget := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: s.name, Namespace: w.Namespace, Labels: labels},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromInt32(1)),
			Selector:     &metav1.LabelSelector{MatchLabels: labels},
		},
	}
	return available(deployment), w.apply(s, budget)
}

// tunnelPort is where a shared connector opens its tunnel, over UDP or, where
// that is blocked, TCP. A preview's relay needs only 443.
const tunnelPort = 7844

// sharedEgress is what a tenant's shared connector may connect to.
func sharedEgress(tenant string, extra []phase.Peer) []networkingv1.NetworkPolicyEgressRule {
	port := intstr.FromInt32(tunnelPort)
	return append(phase.Egress(true, extra...),
		networkingv1.NetworkPolicyEgressRule{
			To: phase.PublicAddresses(),
			Ports: []networkingv1.NetworkPolicyPort{
				{Protocol: ptr.To(corev1.ProtocolUDP), Port: &port},
				{Protocol: ptr.To(corev1.ProtocolTCP), Port: &port},
			},
		},
		networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{
				MatchLabels:      map[string]string{v1alpha1.LabelProjectNamespace: tenant},
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: v1alpha1.LabelEnvironment, Operator: metav1.LabelSelectorOpExists}},
			}}},
		})
}

// saver is the pod, and what it is allowed to do, that runs the connector
// once and saves the connector's state directory to the state Secret.
func (w *work) saver(s shared, stateSecret, name, waitFor, annotate string, before ...corev1.Container) (*batchv1.Job, error) {
	c, ctx := w.req.Client, w.ctx
	labels := s.labels(componentEnroll)
	names := metav1.ObjectMeta{Name: s.name + "-setup", Namespace: w.Namespace, Labels: labels}
	objects := []client.Object{
		&corev1.ServiceAccount{ObjectMeta: names},
		// The pod may write one Secret: the connector's state.
		&rbacv1.Role{ObjectMeta: names, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{stateSecret}, Verbs: []string{"get", "patch"},
		}}},
		&rbacv1.RoleBinding{ObjectMeta: names,
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: names.Name},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: names.Name, Namespace: w.Namespace}}},
		&networkingv1.NetworkPolicy{ObjectMeta: names, Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: labels},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      phase.Egress(true, append(phase.APIServer(ctx, c), w.ExtraEgress...)...),
		}},
	}
	for _, obj := range objects {
		if err := w.apply(s, obj); err != nil {
			return nil, err
		}
	}
	command := []string{"/helper", "save", "--state-dir", stateDir, "--wait-for", waitFor,
		"--namespace", w.Namespace, "--secret", stateSecret, "--timeout", "4m"}
	if annotate != "" {
		command = append(command, "--annotate", annotate)
	}
	pod, err := w.podSpec(w.Namespace, corev1.Container{
		Name: "save", Image: w.HelperImage, Command: command, Resources: phase.SmallResources(),
		SecurityContext: phase.Locked(connectorUser),
		VolumeMounts:    []corev1.VolumeMount{{Name: "state", MountPath: stateMount}},
	})
	if err != nil {
		return nil, err
	}
	pod.InitContainers = before
	pod.RestartPolicy = corev1.RestartPolicyNever
	pod.ServiceAccountName = names.Name
	pod.AutomountServiceAccountToken = ptr.To(true)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: w.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:          ptr.To[int32](0),
			ActiveDeadlineSeconds: ptr.To[int64](300),
			Template:              w.PodDefaults.Template(labels, nil, pod),
		},
	}, nil
}

// makeKey has the connector create its machine key and saves it.
func (w *work) makeKey(s shared, stateSecret string) (*waiting, error) {
	c, ctx := w.req.Client, w.ctx
	jobName := s.name + "-key"
	state, err := w.job(s, jobName)
	if err != nil {
		return nil, err
	}
	switch state {
	case phase.JobMissing:
		// A public key published for a key that is no longer there would be
		// handed out for the new one.
		published := &corev1.ConfigMap{}
		err := c.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: jobName}, published)
		if client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		if err == nil {
			if !s.owns(published) {
				return nil, s.taken(published)
			}
			if err := client.IgnoreNotFound(c.Delete(ctx, published)); err != nil {
				return nil, err
			}
		}
		// Nor may the public half on record outlive its key.
		secret := &corev1.Secret{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: stateSecret}, secret); err != nil {
			return nil, err
		}
		if _, stale := secret.Annotations[AnnotationMachineKey]; stale && s.owns(secret) {
			before := secret.DeepCopy()
			delete(secret.Annotations, AnnotationMachineKey)
			if err := c.Patch(ctx, secret, client.MergeFrom(before)); err != nil {
				return nil, err
			}
		}
		job, err := w.saver(s, stateSecret, jobName, machineKeyFile, "", keyContainer(w.connector()))
		if err != nil {
			return nil, err
		}
		if err := c.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
	case phase.JobFailed:
		output, err := phase.Output(ctx, c, w.Logs, w.Namespace, jobName, "connector", 20)
		if err != nil {
			return nil, err
		}
		// Nothing was saved, so it is safe to try again from scratch.
		if err := phase.DeleteJob(ctx, c, w.Namespace, jobName); err != nil {
			return nil, err
		}
		return &waiting{message: fmt.Sprintf("network %q: the connector could not create its key; trying again: %s", s.network, lastLine(output)), after: w.RetryAfter}, nil
	case phase.JobRunning:
		if problem, err := w.imageProblem(w.Namespace, map[string]string{"job-name": jobName}); problem != nil || err != nil {
			return problem, err
		}
	}
	return wait("network %q: creating the connector's key", s.network), nil
}

// AnnotationMachineKey, on a connector's state Secret, is the public half
// of the machine key the Secret holds. It is kept beside the private half
// so that the two cannot drift apart: the ConfigMap people read it from is
// only a copy, written again whenever it is missing or differs.
const AnnotationMachineKey = "environments.farthershore.com/machine-public-key"

// publicKey returns the public half of the connector's key, which the Job
// that created the key printed. It is kept on the state Secret and copied
// to a ConfigMap for people to read. "" with no problem means that the
// public half is not on record and the Secret holds a credential: a
// credential is never thrown away to make a key again.
func (w *work) publicKey(s shared, stateSecret string) (string, *waiting, error) {
	c, ctx := w.req.Client, w.ctx
	name := s.name + "-key"
	secret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: stateSecret}, secret); err != nil {
		return "", nil, err
	}
	if !s.owns(secret) {
		return "", nil, s.taken(secret)
	}
	published := &corev1.ConfigMap{}
	err := c.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: name}, published)
	if client.IgnoreNotFound(err) != nil {
		return "", nil, err
	}
	if err == nil && !s.owns(published) {
		return "", nil, s.taken(published)
	}
	public := strings.TrimSpace(secret.Annotations[AnnotationMachineKey])
	if public == "" {
		// An earlier version of the operator kept it in the ConfigMap only.
		// (A ConfigMap left by a key that is gone is removed in makeKey.)
		public = strings.TrimSpace(published.Data["machine.pub"])
		if public == "" {
			output, err := phase.Output(ctx, c, w.Logs, w.Namespace, name, "connector", 40)
			if err != nil {
				return "", nil, err
			}
			public = publicKey(output)
		}
		if public == "" {
			if credentialKey(secret.Data) != "" {
				return "", nil, nil
			}
			// What the Job printed is gone, and a private key without its
			// public half is no use: start again with a new key. Nothing
			// is lost: there is no credential yet.
			return "", wait("network %q: creating the connector's key", s.network), w.newKey(s, stateSecret)
		}
		before := secret.DeepCopy()
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations[AnnotationMachineKey] = public
		if err := c.Patch(ctx, secret, client.MergeFrom(before)); err != nil {
			return "", nil, err
		}
	}
	if strings.TrimSpace(published.Data["machine.pub"]) != public {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: w.Namespace, Labels: s.labels(componentNetwork)},
			Data:       map[string]string{"machine.pub": public + "\n", "network": s.network, "tenant": s.tenant},
		}
		if err := w.apply(s, cm); err != nil {
			return "", nil, err
		}
	}
	return public, nil, phase.DeleteJob(ctx, c, w.Namespace, name)
}

// newKey empties a connector's saved state so that it makes a new key. It
// is only called when that state is of no use: there is no credential in
// it, or the platform refuses the one there is.
func (w *work) newKey(s shared, stateSecret string) error {
	c, ctx := w.req.Client, w.ctx
	if err := phase.DeleteJob(ctx, c, w.Namespace, s.name+"-key"); err != nil {
		return err
	}
	blank := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: stateSecret, Namespace: w.Namespace, Labels: s.labels(componentNetwork)}}
	return c.Update(ctx, blank)
}

// AnnotationEnrollment, on a connector's state Secret, identifies the
// enrollment its credential came from, without revealing it.
const AnnotationEnrollment = "environments.farthershore.com/enrollment-digest"

// enroll gets the connector a credential: it runs the connector once with
// its saved key and the Project's enrollment, and saves the result. When
// there is no enrollment to use, it says exactly how to make one.
func (w *work) enroll(s shared, state *corev1.Secret, public string) (*waiting, error) {
	c, ctx, net := w.req.Client, w.ctx, w.cfg.Network
	hadCredential := credentialKey(state.Data) != ""
	networkRef := net.ID
	if networkRef == "" {
		networkRef = "<network id>"
	}
	ref := net.EnrollmentTokenSecretRef
	refKey, secretName, projectNamespace := "enrollment", "<name>", w.env.Spec.ProjectRef.Namespace
	if ref != nil && ref.Name != "" {
		secretName = ref.Name
		if ref.Key != "" {
			refKey = ref.Key
		}
	}
	// needs says what a person has to do; why is the one-line reason.
	needs := func(failed bool, why string) *waiting {
		message := fmt.Sprintf("network %q: %s\n", s.network, why) +
			"1. Save the public key of this cluster's connector:\n" +
			fmt.Sprintf("   kubectl -n %s get configmap %s-key -o jsonpath='{.data.machine\\.pub}' > machine.pub\n", w.Namespace, s.name) +
			"2. Where you are signed in to Farther Shore, create an enrollment for that key:\n" +
			"   " + enrollCommand(networkRef) + "\n" +
			"3. Within 15 minutes, put it in the Secret the Project names:\n" +
			fmt.Sprintf("   kubectl -n %s create secret generic %s --from-file=%s=enrollment.json --dry-run=client -o yaml | kubectl apply -f -\n", projectNamespace, secretName, refKey) +
			"The public key, which is not a secret:\n" + public
		if ref == nil || ref.Name == "" {
			message += "\nThe Project does not name a Secret yet: set network.enrollmentTokenSecretRef."
		}
		if failed && w.Events != nil {
			w.Events.Event(w.env, corev1.EventTypeWarning, "ConnectorNeedsEnrollment", fmt.Sprintf("network %q: %s", s.network, why))
		}
		return &waiting{message: message, failed: failed, after: 15 * time.Second}
	}
	refused := "the connector's credential is no longer accepted, so it must be enrolled again: " +
		"it was revoked, or another connector replaced it while this one was gone for 30 days"

	var token map[string][]byte
	if ref != nil && ref.Name != "" && w.req.Project != nil {
		// Only ever read from the Project's own namespace.
		source, err := phase.SecretData(ctx, c, w.req.Project.Namespace, ref.Name)
		if err != nil {
			return nil, err
		}
		if len(source[refKey]) > 0 {
			token = map[string][]byte{"enrollment": source[refKey]}
		}
	}
	// The enrollment that is there is the one the credential came from.
	if token == nil || state.Annotations[AnnotationEnrollment] == phase.Digest(token) {
		if !hadCredential {
			return needs(false, "the connector on this cluster needs an enrollment"), nil
		}
		crashed, err := w.crashed(s)
		if err != nil {
			return nil, err
		}
		if crashed {
			return needs(true, refused), nil
		}
		return wait("waiting for the connector of network %q to connect to Farther Shore", s.network), nil
	}

	// A new enrollment gives a new Job; the same one is never tried twice.
	digest := phase.Digest(token)
	// So does a new key: an enrollment is for one key only.
	jobName := s.name + "-enroll-" + phase.Hash(digest, public)[:8]
	jobState, err := w.job(s, jobName)
	if err != nil {
		return nil, err
	}
	switch jobState {
	case phase.JobSucceeded:
		// The credential is saved; the next round starts the replicas.
		return &waiting{message: fmt.Sprintf("starting the connector of network %q", s.network), after: time.Second}, nil
	case phase.JobFailed:
		output, err := phase.Output(ctx, c, w.Logs, w.Namespace, jobName, "connector", 40)
		if err != nil {
			return nil, err
		}
		return needs(true, explainEnrollFailure(output)+"; a new enrollment is needed"), nil
	case phase.JobRunning:
		return wait("enrolling the connector of network %q", s.network), nil
	}

	copyName := s.name + "-enrollment"
	enrollment := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: copyName, Namespace: w.Namespace, Labels: s.labels(componentEnroll)}, Data: token}
	if err := w.apply(s, enrollment); err != nil {
		return nil, err
	}
	connector := enrollContainer(w.connector(), s.network, "enrollment")
	// The connector keeps running once enrolled, so it runs beside the
	// step that waits for it and is stopped when that step is done.
	connector.RestartPolicy = ptr.To(corev1.ContainerRestartPolicyAlways)
	job, err := w.saver(s, state.Name, jobName, credentialPattern, AnnotationEnrollment+"="+digest,
		corev1.Container{
			// The key the enrollment was created for, and nothing else: an
			// old credential would be used instead of the enrollment.
			Name: "key", Image: w.HelperImage, Command: []string{"/helper", "seed", "/seed", stateDir, machineKeyFile},
			Resources:       phase.SmallResources(),
			SecurityContext: phase.Locked(connectorUser),
			VolumeMounts:    []corev1.VolumeMount{{Name: "seed", MountPath: "/seed", ReadOnly: true}, {Name: "state", MountPath: stateMount}},
		}, connector)
	if err != nil {
		return nil, err
	}
	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes,
		corev1.Volume{Name: "enrollment", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: copyName, DefaultMode: ptr.To[int32](0o440)},
		}},
		corev1.Volume{Name: "seed", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: state.Name, DefaultMode: ptr.To[int32](0o440)},
		}})
	if err := c.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	return wait("enrolling the connector of network %q", s.network), nil
}

// crashed reports whether a replica of the connector has exited with an
// error, which is what a connector does when its credential is refused.
func (w *work) crashed(s shared) (bool, error) {
	var pods corev1.PodList
	if err := w.req.Client.List(w.ctx, &pods, client.InNamespace(w.Namespace), client.MatchingLabels(s.labels(componentNetwork))); err != nil {
		return false, err
	}
	for _, pod := range pods.Items {
		for _, status := range pod.Status.ContainerStatuses {
			for _, ended := range []*corev1.ContainerStateTerminated{status.State.Terminated, status.LastTerminationState.Terminated} {
				if ended != nil && ended.ExitCode != 0 {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// releaseShared stops counting this environment among the users of every
// connector but the one with the key keep ("" keeps none) and removes a
// connector when no user is left. force does not wait.
func (w *work) releaseShared(keep string, force bool) (*waiting, error) {
	c, ctx := w.req.Client, w.ctx
	var mine corev1.ConfigMapList
	if err := c.List(ctx, &mine, client.InNamespace(w.Namespace), client.MatchingLabels{
		v1alpha1.LabelComponent: componentRef, v1alpha1.LabelEnvironment: w.env.Name,
	}); err != nil {
		return nil, err
	}
	for i := range mine.Items {
		if keep != "" && mine.Items[i].Labels[LabelNetwork] == keep {
			continue
		}
		problem, err := w.releaseOne(&mine.Items[i], force)
		if problem != nil || err != nil {
			return problem, err
		}
	}
	return nil, nil
}

// releaseOne takes one note of this environment using a connector away,
// and the connector with it when it was the last.
func (w *work) releaseOne(ref *corev1.ConfigMap, force bool) (*waiting, error) {
	c, ctx := w.req.Client, w.ctx
	{
		networkKey := ref.Labels[LabelNetwork]
		unlock, busy, err := w.lockConnector(networkKey, ref.Data["network"])
		defer unlock()
		if busy != nil || err != nil {
			return busy, err
		}
		// Only ever what carries this tenant's label as well.
		selector := client.MatchingLabels{LabelNetwork: networkKey, v1alpha1.LabelTenant: ref.Labels[v1alpha1.LabelTenant]}
		var refs corev1.ConfigMapList
		if err := c.List(ctx, &refs, client.InNamespace(w.Namespace), selector, client.MatchingLabels{v1alpha1.LabelComponent: componentRef}); err != nil {
			return nil, err
		}
		others := 0
		for j := range refs.Items {
			other := &refs.Items[j]
			if other.Name == ref.Name {
				continue
			}
			// A note left by an environment that no longer exists does not count.
			err := c.Get(ctx, client.ObjectKey{Name: other.Labels[v1alpha1.LabelEnvironment]}, &v1alpha1.Environment{})
			if apierrors.IsNotFound(err) {
				if err := client.IgnoreNotFound(c.Delete(ctx, other)); err != nil {
					return nil, err
				}
				continue
			}
			if err != nil {
				return nil, err
			}
			others++
		}
		if others == 0 {
			in := client.InNamespace(w.Namespace)
			for _, kind := range []client.Object{
				&appsv1.Deployment{}, &policyv1.PodDisruptionBudget{}, &batchv1.Job{}, &networkingv1.NetworkPolicy{},
				&rbacv1.RoleBinding{}, &rbacv1.Role{}, &corev1.ServiceAccount{}, &corev1.Secret{},
			} {
				if err := c.DeleteAllOf(ctx, kind, in, selector, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
					return nil, err
				}
			}
			var published corev1.ConfigMapList
			if err := c.List(ctx, &published, in, selector, client.MatchingLabels{v1alpha1.LabelComponent: componentNetwork}); err != nil {
				return nil, err
			}
			for i := range published.Items {
				if err := client.IgnoreNotFound(c.Delete(ctx, &published.Items[i])); err != nil {
					return nil, err
				}
			}
			if !force {
				gone, err := phase.PodsGone(ctx, c, w.Namespace, map[string]string{LabelNetwork: networkKey})
				if err != nil {
					return nil, err
				}
				if !gone {
					return wait("waiting for the connector of network %q to stop", ref.Data["network"]), nil
				}
			}
		}
		if err := client.IgnoreNotFound(c.Delete(ctx, ref)); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// --- rules ----------------------------------------------------------------------

// allowConnector lets the network's connector pods, and nothing else from
// outside the namespace, reach the services that are mapped to a backend.
func (w *work) allowConnector(s shared) error {
	// One policy per service, with every port a backend of it is reached
	// on: two backends of one service must not write over each other's.
	ports := map[string][]networkingv1.NetworkPolicyPort{}
	var services []string
	seen := map[string]bool{}
	for _, b := range w.cfg.Backends {
		if seen[fmt.Sprintf("%s:%d", b.Service, b.Port)] {
			continue
		}
		seen[fmt.Sprintf("%s:%d", b.Service, b.Port)] = true
		if _, known := ports[b.Service]; !known {
			services = append(services, b.Service)
		}
		port := intstr.FromInt32(b.Port)
		ports[b.Service] = append(ports[b.Service], networkingv1.NetworkPolicyPort{Protocol: ptr.To(corev1.ProtocolTCP), Port: &port})
	}
	wanted := map[string]bool{}
	for _, service := range services {
		name := "allow-connector-" + phase.UniqueDNSName(service, 40)
		wanted[name] = true
		policy := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: w.req.Namespace, Labels: w.labels(componentPolicy)},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{v1alpha1.LabelService: service}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{{
					From: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: w.Namespace}},
						PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{LabelNetwork: s.key, v1alpha1.LabelComponent: componentNetwork}},
					}},
					Ports: ports[service],
				}},
			},
		}
		if err := phase.Apply(w.ctx, w.req.Client, policy, fieldOwner); err != nil {
			return err
		}
	}
	return w.deleteAllowances(wanted)
}

func (w *work) deleteAllowances(wanted map[string]bool) error {
	var list networkingv1.NetworkPolicyList
	if err := w.req.Client.List(w.ctx, &list, client.InNamespace(w.req.Namespace),
		client.MatchingLabels{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue, v1alpha1.LabelComponent: componentPolicy}); err != nil {
		return err
	}
	for i := range list.Items {
		if !wanted[list.Items[i].Name] {
			if err := client.IgnoreNotFound(w.req.Client.Delete(w.ctx, &list.Items[i])); err != nil {
				return err
			}
		}
	}
	return nil
}

// The rules an environment registered are remembered on the Environment
// itself, so that they can still be removed when its namespace was deleted
// behind the operator's back. For a backend, by the suffix of the key:
//
//   - ".json" is the record `rules add` printed, which is what removes the
//     rule again;
//   - ".args" says what that rule was registered for, and with which key;
//   - ".spec" is a hash of ".args";
//   - ".intent" says what the operator has started to register and has not
//     read the result of yet. It is written down BEFORE the Job that
//     registers is created, because a rule exists on the platform from the
//     moment that Job succeeds, whether or not anybody reads what it printed;
//   - ".checked" is when the platform last confirmed the rule;
//   - ".probe", ".probed" and ".blocked" follow a removal the platform
//     refused: see removeRule.
//
// A copy is kept in a ConfigMap of the namespace only so that the Job that
// removes a rule can read the record as a file.
func (w *work) rules() (map[string]string, error) {
	var data map[string]string
	if err := phase.LoadState(w.ctx, w.req, "", &data); err != nil {
		return nil, err
	}
	if data == nil {
		// Written by an earlier version of the operator.
		var err error
		if data, err = phase.ConfigMapData(w.ctx, w.req.Client, w.req.Namespace, stateName); err != nil {
			return nil, err
		}
	}
	if data == nil {
		data = map[string]string{}
	}
	return data, nil
}

var ruleSuffixes = []string{".json", ".args", ".spec", ".intent", ".checked", ".probe", ".probed", ".blocked"}

// strayPrefix begins the key of a rule that a look registered for another
// business than the rule it was looking for: see lookForRule.
const strayPrefix = "stray-"

// ruleKeys lists the backends something is on record for: a rule, or the
// start of registering one.
func ruleKeys(data map[string]string) []string {
	seen := map[string]bool{}
	var keys []string
	for name := range data {
		for _, suffix := range []string{".json", ".intent"} {
			if k, ok := strings.CutSuffix(name, suffix); ok && data[name] != "" && !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	// A stray is removed before anything else is tried again.
	sort.Slice(keys, func(i, j int) bool {
		if a, b := strings.HasPrefix(keys[i], strayPrefix), strings.HasPrefix(keys[j], strayPrefix); a != b {
			return a
		}
		return keys[i] < keys[j]
	})
	return keys
}

func forget(data map[string]string, k string) {
	for _, suffix := range ruleSuffixes {
		delete(data, k+suffix)
	}
}

func (w *work) saveRules(data map[string]string) error {
	var state any
	if len(data) > 0 {
		state = data
	}
	if err := phase.SaveState(w.ctx, w.req, state); err != nil {
		return err
	}
	return w.copyRules(data)
}

// copyRules writes the ConfigMap copy of the rule records.
func (w *work) copyRules(data map[string]string) error {
	records := map[string]string{}
	for name, value := range data {
		if strings.HasSuffix(name, ".json") {
			records[name] = value
		}
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: stateName, Namespace: w.req.Namespace, Labels: w.labels("")}, Data: records}
	// Replaced whole, so that removed keys go.
	err := w.req.Client.Update(w.ctx, cm)
	if apierrors.IsNotFound(err) {
		err = w.req.Client.Create(w.ctx, cm)
	}
	return err
}

// ruleArgs is what a rule is registered for.
type ruleArgs struct {
	Network     string `json:"network"`
	Backend     string `json:"backend"`
	Environment string `json:"environment"`
	Target      string `json:"target"`
	// Key identifies the secret key the rule was registered with, without
	// revealing it. The platform ties a rule to the key that created it:
	// only that key removes it, and when the key is rotated or revoked the
	// rule is removed with it. A rule registered with another key than the
	// environment holds now is therefore registered again.
	Key string `json:"key"`
}

func (a ruleArgs) spec() string {
	return phase.Hash(a.Network, a.Backend, a.Environment, a.Target, a.Key)
}

// sameRule reports whether two registrations are for the same rule, whatever
// key they were made with.
func (a ruleArgs) sameRule(b ruleArgs) bool {
	a.Key, b.Key = "", ""
	return a == b
}

func (a ruleArgs) encode() string {
	raw, _ := json.Marshal(a)
	return string(raw)
}

func decodeArgs(text string) (ruleArgs, bool) {
	var a ruleArgs
	if text == "" || json.Unmarshal([]byte(text), &a) != nil {
		return ruleArgs{}, false
	}
	return a, true
}

func addJobName(k string, a ruleArgs) string { return "connection-rule-" + k + "-" + a.spec()[:8] }

// keyDigest identifies the business key the environment holds.
func (w *work) keyDigest() (string, error) {
	data, err := phase.SecretData(w.ctx, w.req.Client, w.req.Namespace, v1alpha1.BusinessSecretName)
	if err != nil || len(data[v1alpha1.BusinessSecretKey]) == 0 {
		return "", err
	}
	return phase.Digest(map[string][]byte{"key": data[v1alpha1.BusinessSecretKey]}), nil
}

// registered returns what the rule on record for a backend was registered
// for. A record an earlier version of the operator wrote says less: it is
// taken to have been registered with the key the environment holds, which
// the next check with the platform confirms or corrects.
func (w *work) registered(data map[string]string, k, keyDigest string) (ruleArgs, bool) {
	record := data[k+".json"]
	if record == "" {
		return ruleArgs{}, false
	}
	if args, ok := decodeArgs(data[k+".args"]); ok {
		return args, true
	}
	var parsed struct {
		NetworkID   string `json:"networkId"`
		LocalTarget string `json:"localTarget"`
		Data        struct {
			NetworkID   string `json:"networkId"`
			LocalTarget string `json:"localTarget"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(record), &parsed)
	args := ruleArgs{Network: parsed.NetworkID + parsed.Data.NetworkID, Target: parsed.LocalTarget + parsed.Data.LocalTarget,
		Backend: k, Environment: w.environment, Key: keyDigest}
	for _, b := range w.cfg.Backends {
		if key(b.Backend) == k {
			args.Backend = b.Backend
		}
	}
	return args, true
}

// onRecord returns what the rule on record for a backend is for: the one
// registered or, without one, the one that was started.
func (w *work) onRecord(data map[string]string, k, keyDigest string) (ruleArgs, bool) {
	if data[k+".json"] == "" {
		return decodeArgs(data[k+".intent"])
	}
	return w.registered(data, k, keyDigest)
}

func (w *work) ensureRules() (*waiting, error) {
	net := w.cfg.Network
	networkRef := net.ID
	if networkRef == "" {
		networkRef = net.Name
	}
	data, err := w.rules()
	if err != nil {
		return nil, err
	}
	keyDigest, err := w.keyDigest()
	if err != nil {
		return nil, err
	}
	// What a look left behind for another business goes before anything else.
	for _, k := range ruleKeys(data) {
		if strings.HasPrefix(k, strayPrefix) {
			if problem, err := w.removeRule(data, k); problem != nil || err != nil {
				return problem, err
			}
		}
	}
	wanted := map[string]bool{}
	var problems []*waiting
	for _, b := range w.cfg.Backends {
		k := key(b.Backend)
		wanted[k] = true
		// The connector runs in another namespace: the full name of the Service.
		want := ruleArgs{Network: networkRef, Backend: b.Backend, Environment: w.environment, Key: keyDigest,
			Target: fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", b.Service, w.req.Namespace, b.Port)}
		have, registered := w.registered(data, k, keyDigest)
		if registered && data[k+".args"] == "" && data[k+".spec"] == phase.Hash(want.Network, want.Backend, want.Environment, want.Target) {
			// An earlier version's record of this very rule.
			have = want
			data[k+".args"], data[k+".spec"] = want.encode(), want.spec()
		}
		intent, started := decodeArgs(data[k+".intent"])
		switch {
		case registered && !have.sameRule(want), started && !intent.sameRule(want):
			// Registered, or being registered, for something else: that goes first.
			if problem, err := w.removeRule(data, k); problem != nil || err != nil {
				return problem, err
			}
			registered = false
		case registered && have == want && !started && data[k+".probe"] == "" && !w.due(data[k+".checked"], w.recheckAfter(data[k+".json"])):
			if !ruleServing(data[k+".json"]) {
				problems = append(problems, notServing(k, networkRef))
			}
			continue
		}
		// Not registered, due for a look, or registered with another key than
		// the environment holds now. Adding says which: for the same key,
		// network and target the platform answers with the rule that is there.
		problem, err := w.addRule(data, k, want, registered && have == want && ruleServing(data[k+".json"]))
		if err != nil {
			return nil, err
		}
		if problem != nil {
			problems = append(problems, problem)
		}
	}
	// Rules of backends that are no longer listed.
	for _, k := range ruleKeys(data) {
		if !wanted[k] {
			if problem, err := w.removeRule(data, k); problem != nil || err != nil {
				return problem, err
			}
		}
	}
	if len(problems) > 0 {
		return problems[0], nil
	}
	return nil, nil
}

// due reports whether a rule the platform confirmed at checked is to be
// confirmed again. Nothing tells the operator when a rule goes away on the
// platform (with its key, or by hand), so it asks from time to time.
func (w *work) due(checked string, after time.Duration) bool {
	at, err := time.Parse(time.RFC3339, checked)
	return err != nil || !w.Now().Before(at.Add(after))
}

// servingCheck is how soon a rule is asked about again whose network was
// still being set up, which usually takes a few seconds.
const servingCheck = 20 * time.Second

// recheckAfter is how long the answer on record for a rule is relied on.
func (w *work) recheckAfter(record string) time.Duration {
	if ruleServing(record) {
		return w.RecheckAfter
	}
	return servingCheck
}

// notServing says that a rule is registered and that no request can reach it
// yet. Farther Shore sets the network up by itself.
func notServing(backend, network string) *waiting {
	return &waiting{message: fmt.Sprintf("waiting for Farther Shore to finish setting up network %q: requests do not reach backend %q yet. "+
		"If this lasts more than a few minutes, look at it with: farthershore networks status --network %s", network, backend, network),
		passing: true, after: servingCheck}
}

// addRule registers the rule want for a backend, or makes sure the platform
// still has it. confirmed says that the rule is on record as registered
// exactly so: a look that takes a while, or cannot reach the platform, then
// leaves the environment as it is. A refusal never does: the environment is
// not ready while the platform will not confirm its rule.
func (w *work) addRule(data map[string]string, k string, want ruleArgs, confirmed bool) (*waiting, error) {
	jobName := addJobName(k, want)
	if data[k+".intent"] != want.encode() {
		if earlier, started := decodeArgs(data[k+".intent"]); started && addJobName(k, earlier) != jobName {
			// The same rule under another key: that attempt is over.
			if err := phase.DeleteJob(w.ctx, w.req.Client, w.req.Namespace, addJobName(k, earlier)); err != nil {
				return nil, err
			}
		}
		// Written down first: once the Job succeeds the rule exists.
		data[k+".intent"] = want.encode()
		if err := w.saveRules(data); err != nil {
			return nil, err
		}
	}
	problem, output, err := w.runRuleJob(jobName, ruleAddContainer(w.connector(), v1alpha1.BusinessSecretName, want.Network, want.Backend, want.Environment, want.Target), nil)
	if err != nil {
		return nil, err
	}
	if problem != nil {
		switch {
		case problem.explained:
			return problem, nil
		case !problem.failed:
			if confirmed {
				return nil, nil
			}
			return problem, nil
		case confirmed && readFailure(problem.message).transient():
			return nil, nil
		}
		return &waiting{message: explainRuleFailure(problem.message, want.Backend, want.Environment),
			passing: readFailure(problem.message).passes(), after: w.RetryAfter}, nil
	}
	record, _, ok := ruleRecord(output)
	if !ok {
		// Finished, but what it printed is gone: once more.
		if err := phase.DeleteJob(w.ctx, w.req.Client, w.req.Namespace, jobName); err != nil {
			return nil, err
		}
		if confirmed {
			return nil, nil
		}
		return wait("registering the rule for backend %q", want.Backend), nil
	}
	if old := data[k+".json"]; old != "" && ruleOwner(old) != "" && ruleOwner(record) != "" && ruleOwner(old) != ruleOwner(record) {
		_, oldID, _ := ruleRecord(old)
		w.note("The secret key of this environment now belongs to another business than before. The rule %s of backend %q, registered for the earlier business, "+
			"is still on Farther Shore and cannot be removed with this key. To end it, %s", oldID, want.Backend, howToRemove(removeCommand(want.Network, oldID)))
	}
	forget(data, k)
	data[k+".json"], data[k+".args"], data[k+".spec"] = record, want.encode(), want.spec()
	data[k+".checked"] = w.Now().UTC().Format(time.RFC3339)
	if err := w.saveRules(data); err != nil {
		return nil, err
	}
	if err := phase.DeleteJob(w.ctx, w.req.Client, w.req.Namespace, jobName); err != nil {
		return nil, err
	}
	if !ruleServing(record) {
		return notServing(k, want.Network), nil
	}
	return nil, nil
}

// runRuleJob runs one short connector command with the business's own key.
// It returns what the command printed once it succeeded. A failure comes
// back as a failed waiting whose message is what the command printed.
func (w *work) runRuleJob(name string, container corev1.Container, extra []corev1.Volume) (*waiting, string, error) {
	c, ctx := w.req.Client, w.ctx
	job, state, err := phase.GetJob(ctx, c, w.req.Namespace, name)
	if err != nil {
		return nil, "", err
	}
	switch state {
	case phase.JobMissing:
		pod, err := w.podSpec(w.req.Namespace, container)
		if err != nil {
			return nil, "", err
		}
		pod.Volumes = append(pod.Volumes, extra...)
		pod.RestartPolicy = corev1.RestartPolicyNever
		labels := w.labels(componentJob)
		job = &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: w.req.Namespace, Labels: labels},
			Spec: batchv1.JobSpec{
				BackoffLimit:          ptr.To[int32](0),
				ActiveDeadlineSeconds: ptr.To[int64](120),
				Template:              w.PodDefaults.Template(labels, nil, pod),
			},
		}
		if err := phase.Own(w.env, job, c); err != nil {
			return nil, "", err
		}
		if err := c.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, "", err
		}
		return wait("talking to Farther Shore"), "", nil
	case phase.JobRunning:
		if problem, err := w.imageProblem(w.req.Namespace, map[string]string{"job-name": name}); problem != nil || err != nil {
			return problem, "", err
		}
		return wait("talking to Farther Shore"), "", nil
	}
	output, err := phase.Output(ctx, c, w.Logs, w.req.Namespace, name, container.Name, 60)
	if err != nil {
		return nil, "", err
	}
	if state == phase.JobSucceeded {
		return nil, output, nil
	}
	// Failed. It is kept for a while, then removed so that it runs again.
	if finished := jobFinished(job); time.Since(finished) >= w.RetryAfter {
		if err := phase.DeleteJob(ctx, c, w.req.Namespace, name); err != nil {
			return nil, "", err
		}
	}
	return &waiting{message: output, failed: true, after: w.RetryAfter}, "", nil
}

// imageProblem says so when a pod of the connector cannot start because an
// image cannot be pulled, which nothing else the phase reports would explain.
func (w *work) imageProblem(namespace string, labels map[string]string) (*waiting, error) {
	image, reason, err := phase.ImageProblem(w.ctx, w.req.Client, namespace, labels)
	if err != nil || reason == "" {
		return nil, err
	}
	message := explainImage(w.Image, reason)
	if image != "" && image != w.Image {
		message = phase.ExplainImage(image, reason)
	}
	if w.Events != nil {
		w.Events.Event(w.env, corev1.EventTypeWarning, "ConnectorImageNotPulled", message)
	}
	return &waiting{message: message, failed: true, explained: true, after: w.RetryAfter}, nil
}

func jobFinished(job *batchv1.Job) time.Time {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed || condition.Type == batchv1.JobComplete {
			return condition.LastTransitionTime.Time
		}
	}
	return job.CreationTimestamp.Time
}

// removeRule takes one registered rule off the network, with the key of the
// business that registered it, and forgets it.
//
// The platform has no answer of its own for "there is no such rule". It
// refuses a removal whose identity no longer matches, and that covers a
// rule that is already gone (removed by hand, with its environment, backend
// or network, or with the key that created it, when that key was rotated)
// as well as a rule that is still there but is not this key's to remove.
// So a refused removal is followed by a look: the same rule is registered
// again with the key the environment holds. If that works, the rule on
// record was gone, the new one is this key's, and it is removed. If the
// platform knows no such environment or backend, there is no rule left. If
// it answers that another rule is in the way, one exists that this key
// cannot remove, and a person is told which.
func (w *work) removeRule(data map[string]string, k string) (*waiting, error) {
	key, err := phase.SecretData(w.ctx, w.req.Client, w.req.Namespace, v1alpha1.BusinessSecretName)
	if err != nil {
		return nil, err
	}
	if len(key[v1alpha1.BusinessSecretKey]) == 0 {
		return fail("the rule of backend %q cannot be removed: the business's secret key is gone from the environment", k), nil
	}
	if err := w.ensureEgress(); err != nil {
		return nil, err
	}
	record := data[k+".json"]
	if record == "" || data[k+".probe"] != "" {
		// Only the start of a registration is on record, or the removal
		// was refused: find out what the platform has.
		return w.lookOrLetGo(data, k)
	}
	jobName := "connection-unrule-" + k + "-" + phase.Hash(record)[:8]
	container := ruleRemoveContainer(w.connector(), v1alpha1.BusinessSecretName, k+".json")
	volume := corev1.Volume{Name: "rules", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: stateName},
	}}}
	// The Job reads the record from the copy in the namespace.
	if err := w.copyRules(data); err != nil {
		return nil, err
	}
	problem, _, err := w.runRuleJob(jobName, container, []corev1.Volume{volume})
	if err != nil {
		return nil, err
	}
	done := func() (*waiting, error) {
		forget(data, k)
		if err := w.saveRules(data); err != nil {
			return nil, err
		}
		return nil, phase.DeleteJob(w.ctx, w.req.Client, w.req.Namespace, jobName)
	}
	switch {
	case problem == nil:
		return done()
	case problem.explained:
		return problem, nil
	case !problem.failed:
		return wait("removing the rule of backend %q from the network", k), nil
	}
	cannot := func(why string) *waiting {
		message := fmt.Sprintf("the rule of backend %q could not be removed from the network", k)
		if why != "" {
			message += ": " + why
		}
		return &waiting{message: message, failed: true, after: w.RetryAfter}
	}
	if _, skip := w.env.Annotations[AnnotationSkipCleanup]; skip {
		// A person said to go on without it.
		w.noteLeftBehind(data, k, explainRemovalFailure(problem.message))
		return done()
	}
	switch ruleRemoval(problem.message) {
	case removalGone:
		return done()
	case removalUnsure:
		if data[k+".probed"] != "" {
			// It was registered with this very key a moment ago.
			return cannot(explainRemovalFailure(problem.message) + "; the platform accepted the rule from this key and now refuses to remove it. Check that the network still has a connected connector"), nil
		}
		data[k+".probe"] = "1"
		if err := w.saveRules(data); err != nil {
			return nil, err
		}
		if err := phase.DeleteJob(w.ctx, w.req.Client, w.req.Namespace, jobName); err != nil {
			return nil, err
		}
		return w.lookOrLetGo(data, k)
	}
	return cannot(explainRemovalFailure(problem.message)), nil
}

// noteLeftBehind says that the rule on record for a backend is given up on.
func (w *work) noteLeftBehind(data map[string]string, k, why string) {
	_, ruleID, _ := ruleRecord(data[k+".json"])
	args, _ := w.onRecord(data, k, "")
	rule, command := "rule", listCommand(args.Network)
	if ruleID != "" {
		rule, command = "rule "+ruleID, removeCommand(args.Network, ruleID)
	}
	w.note("The %s of backend %q was not removed from Farther Shore (%s) and is no longer tracked, because the environment carries the annotation %s. "+
		"If it still exists, %s", rule, k, why, AnnotationSkipCleanup, howToRemove(command))
}

// lookOrLetGo is lookForRule, except that a look that needs a person ends
// with the rule forgotten when a person has already said to go on without it.
func (w *work) lookOrLetGo(data map[string]string, k string) (*waiting, error) {
	problem, err := w.lookForRule(data, k)
	if err != nil || problem == nil || !problem.failed || problem.explained {
		return problem, err
	}
	if _, skip := w.env.Annotations[AnnotationSkipCleanup]; !skip {
		return problem, nil
	}
	args, _ := w.onRecord(data, k, "")
	if args.Key, err = w.keyDigest(); err != nil {
		return nil, err
	}
	w.noteLeftBehind(data, k, "it could not be found out whether it is still there")
	forget(data, k)
	if err := w.saveRules(data); err != nil {
		return nil, err
	}
	return nil, phase.DeleteJob(w.ctx, w.req.Client, w.req.Namespace, addJobName(k, args))
}

// lookForRule finds out whether the platform still has the rule that is on
// record for a backend, or that the operator had started to register, by
// registering it again with the key the environment holds. See removeRule.
func (w *work) lookForRule(data map[string]string, k string) (*waiting, error) {
	keyDigest, err := w.keyDigest()
	if err != nil {
		return nil, err
	}
	record := data[k+".json"]
	_, ruleID, _ := ruleRecord(record)
	args, known := w.onRecord(data, k, keyDigest)
	registeredWith := args.Key
	otherBusiness := &waiting{message: fmt.Sprintf("the rule of backend %q could not be removed from the network: it was registered for another business than the one the environment's secret key belongs to now. "+
		"Give the environment the key that registered it. Or: %s", k, howToRemove(removeCommand(args.Network, ruleID))), failed: true, after: w.RetryAfter}
	if data[k+".blocked"] == keyDigest && keyDigest != "" {
		// Looked already with this key; another key may fare better.
		return otherBusiness, nil
	}
	if !known || args.Network == "" || args.Target == "" {
		return &waiting{message: fmt.Sprintf("the rule of backend %q could not be removed from the network, and there is too little on record to check whether it is still there. "+
			"Look where you are signed in (farthershore networks rules list). If it is, %s. Then set the annotation %s on the environment", k, howToRemove("farthershore networks rules remove"), AnnotationSkipCleanup),
			failed: true, after: w.RetryAfter}, nil
	}
	args.Key = keyDigest
	jobName := addJobName(k, args)
	problem, output, err := w.runRuleJob(jobName, ruleAddContainer(w.connector(), v1alpha1.BusinessSecretName, args.Network, args.Backend, args.Environment, args.Target), nil)
	if err != nil {
		return nil, err
	}
	if problem != nil {
		switch {
		case problem.explained:
			return problem, nil
		case !problem.failed:
			return wait("checking the rule of backend %q on Farther Shore", k), nil
		}
		switch ruleCheck(problem.message) {
		case checkAbsent:
			// No such environment or backend there, so no rule either.
			if record != "" && registeredWith != keyDigest {
				// Said under another key than registered the rule. If that
				// key is the same business's, the rule is gone for certain.
				// The operator cannot tell whose it is, so it says what it knows.
				w.note("The rule %s of backend %q was registered with another secret key than the environment holds now, and Farther Shore knows no environment %q "+
					"with that backend for the business of the key it holds. If the key was rotated, the rule went with the old key and nothing is left to do. "+
					"If the key is another business's, the rule may still exist. If it does, %s", ruleID, k, args.Environment, howToRemove(removeCommand(args.Network, ruleID)))
			}
			forget(data, k)
			if err := w.saveRules(data); err != nil {
				return nil, err
			}
			return nil, phase.DeleteJob(w.ctx, w.req.Client, w.req.Namespace, jobName)
		case checkForeign:
			command := listCommand(args.Network)
			if ruleID != "" {
				command = removeCommand(args.Network, ruleID)
			}
			return &waiting{message: fmt.Sprintf("the rule of backend %q could not be removed from the network: a rule for it in environment %q exists on Farther Shore "+
				"that the environment's secret key did not register, so this key cannot remove it. Give the environment the key that registered it. Or: %s",
				k, args.Environment, howToRemove(command)), failed: true, after: w.RetryAfter}, nil
		case checkLater:
			return &waiting{message: fmt.Sprintf("checking the rule of backend %q: %s", k, readFailure(problem.message).later()), after: w.RetryAfter}, nil
		}
		return &waiting{message: fmt.Sprintf("the rule of backend %q could not be removed from the network, and Farther Shore would not say whether it is still there: %s. "+
			"If the network was deleted, its rules went with it: set the annotation %s on the environment to go on",
			k, explainRuleFailure(problem.message, args.Backend, args.Environment), AnnotationSkipCleanup), failed: true, after: w.RetryAfter}, nil
	}
	found, _, ok := ruleRecord(output)
	if !ok {
		if err := phase.DeleteJob(w.ctx, w.req.Client, w.req.Namespace, jobName); err != nil {
			return nil, err
		}
		return wait("checking the rule of backend %q on Farther Shore", k), nil
	}
	if record != "" && ruleOwner(record) != "" && ruleOwner(found) != "" && ruleOwner(record) != ruleOwner(found) {
		// The key is another business's. What it registered just now is
		// that business's rule and is taken away again; the rule on record
		// is not this key's to remove.
		stray := strayPrefix + phase.Hash(found)[:8]
		data[stray+".json"], data[stray+".args"], data[stray+".spec"], data[stray+".probed"] = found, args.encode(), args.spec(), "1"
		data[k+".blocked"] = keyDigest
		if err := w.saveRules(data); err != nil {
			return nil, err
		}
		if err := phase.DeleteJob(w.ctx, w.req.Client, w.req.Namespace, jobName); err != nil {
			return nil, err
		}
		return otherBusiness, nil
	}
	// The platform had no such rule, or this key's own. Either way the one
	// it answered with is this key's, and that one is removed.
	forget(data, k)
	data[k+".json"], data[k+".args"], data[k+".spec"], data[k+".probed"] = found, args.encode(), args.spec(), "1"
	if err := w.saveRules(data); err != nil {
		return nil, err
	}
	if err := phase.DeleteJob(w.ctx, w.req.Client, w.req.Namespace, jobName); err != nil {
		return nil, err
	}
	return &waiting{message: fmt.Sprintf("removing the rule of backend %q from the network", k), after: time.Second}, nil
}

// cleanNetwork takes every rule of the environment off its network, closes
// the way in for the connector and lets go of the shared connector.
func (w *work) cleanNetwork() (*waiting, error) {
	data, err := w.rules()
	if err != nil {
		return nil, err
	}
	for _, k := range ruleKeys(data) {
		if problem, err := w.removeRule(data, k); problem != nil || err != nil {
			return problem, err
		}
	}
	if err := w.deleteAllowances(nil); err != nil {
		return nil, err
	}
	return w.releaseShared("", false)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

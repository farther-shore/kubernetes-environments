package phase

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

// This file holds what the built-in phases share: reading and copying
// Secrets, running short Jobs and reading how they ended, and the network
// rules of the pods a phase runs.

// Logs reads what a container printed. The operator needs it for the one
// thing a finished Job cannot hand back any other way: its standard output.
type Logs interface {
	// Tail returns up to the last lines of a container's output. A pod that
	// is gone, or has not started, gives "" and no error.
	Tail(ctx context.Context, namespace, pod, container string, lines int64) (string, error)
}

// NoLogs is a Logs that never has anything.
type NoLogs struct{}

// Tail implements Logs.
func (NoLogs) Tail(context.Context, string, string, string, int64) (string, error) { return "", nil }

// SecretData returns the data of a Secret, or nil when it does not exist.
func SecretData(ctx context.Context, c client.Reader, namespace, name string) (map[string][]byte, error) {
	var secret corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if secret.Data == nil {
		return map[string][]byte{}, nil
	}
	return secret.Data, nil
}

// Digest returns a short fingerprint of Secret data. It changes when any
// key or value does, and says nothing about the values.
func Digest(data map[string][]byte) string {
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	sum := sha256.New()
	for _, key := range keys {
		fmt.Fprintf(sum, "%d:%s=%d:", len(key), key, len(data[key]))
		sum.Write(data[key])
	}
	return hex.EncodeToString(sum.Sum(nil))[:16]
}

// ConfigMapData returns the data of a ConfigMap, or nil when it does not exist.
func ConfigMapData(ctx context.Context, c client.Reader, namespace, name string) (map[string]string, error) {
	var cm corev1.ConfigMap
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &cm)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if cm.Data == nil {
		return map[string]string{}, nil
	}
	return cm.Data, nil
}

// LoadState reads a phase's notes about an environment. Nothing saved
// leaves into untouched. Notes written by an earlier version of the
// operator, which kept them in a ConfigMap of the environment's namespace,
// are still found.
func LoadState(ctx context.Context, req Request, legacyConfigMap string, into any) error {
	if req.State != nil {
		if found, err := req.State.Load(into); found || err != nil {
			return err
		}
	}
	if legacyConfigMap == "" {
		return nil
	}
	data, err := ConfigMapData(ctx, req.Client, req.Namespace, legacyConfigMap)
	if err != nil || data == nil || data["state"] == "" {
		return err
	}
	return json.Unmarshal([]byte(data["state"]), into)
}

// SaveState writes a phase's notes about an environment on the Environment
// itself. It has been stored when SaveState returns.
func SaveState(ctx context.Context, req Request, state any) error {
	if req.State == nil {
		return fmt.Errorf("the phase was given nowhere to keep its state")
	}
	return req.State.Save(ctx, state)
}

// MemoryState is a State that lives in memory, for tests of a phase.
type MemoryState struct{ Raw []byte }

// Load implements State.
func (m *MemoryState) Load(into any) (bool, error) {
	if len(m.Raw) == 0 {
		return false, nil
	}
	return true, json.Unmarshal(m.Raw, into)
}

// Save implements State.
func (m *MemoryState) Save(_ context.Context, value any) error {
	if value == nil {
		m.Raw = nil
		return nil
	}
	raw, err := json.Marshal(value)
	m.Raw = raw
	return err
}

// JobState says how far a Job is.
type JobState int

const (
	// JobMissing: there is no such Job.
	JobMissing JobState = iota
	JobRunning
	JobSucceeded
	JobFailed
)

// GetJob reads a Job and says how far it is.
func GetJob(ctx context.Context, c client.Reader, namespace, name string) (*batchv1.Job, JobState, error) {
	job := &batchv1.Job{}
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, job)
	if apierrors.IsNotFound(err) {
		return nil, JobMissing, nil
	}
	if err != nil {
		return nil, JobMissing, err
	}
	return job, StateOf(job), nil
}

// StateOf says how far a Job is that exists.
func StateOf(job *batchv1.Job) JobState {
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobComplete:
			return JobSucceeded
		case batchv1.JobFailed:
			return JobFailed
		}
	}
	return JobRunning
}

// DeleteJob removes a Job and its pods.
func DeleteJob(ctx context.Context, c client.Client, namespace, name string) error {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	return client.IgnoreNotFound(c.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
}

// JobPod returns the newest pod of a Job, or nil when it has none.
func JobPod(ctx context.Context, c client.Reader, namespace, job string) (*corev1.Pod, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{"job-name": job}); err != nil {
		return nil, err
	}
	var newest *corev1.Pod
	for i := range pods.Items {
		if newest == nil || newest.CreationTimestamp.Before(&pods.Items[i].CreationTimestamp) {
			newest = &pods.Items[i]
		}
	}
	return newest, nil
}

// LastWords returns what a container of a Job's pod left as its termination
// message, or "" when it left none.
func LastWords(ctx context.Context, c client.Reader, namespace, job, container string) (string, error) {
	pod, err := JobPod(ctx, c, namespace, job)
	if err != nil || pod == nil {
		return "", err
	}
	statuses := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
	fallback := ""
	for _, status := range statuses {
		terminated := status.State.Terminated
		if terminated == nil || strings.TrimSpace(terminated.Message) == "" {
			continue
		}
		if status.Name == container {
			return strings.TrimSpace(terminated.Message), nil
		}
		if terminated.ExitCode != 0 {
			fallback = strings.TrimSpace(terminated.Message)
		}
	}
	return fallback, nil
}

// Output returns what a container of a Job's pod printed last.
func Output(ctx context.Context, c client.Reader, logs Logs, namespace, job, container string, lines int64) (string, error) {
	pod, err := JobPod(ctx, c, namespace, job)
	if err != nil || pod == nil {
		return "", err
	}
	return logs.Tail(ctx, namespace, pod.Name, container, lines)
}

// PodsGone reports whether no pod with these labels is left in a namespace.
func PodsGone(ctx context.Context, c client.Reader, namespace string, labels map[string]string) (bool, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels(labels)); err != nil {
		return false, err
	}
	return len(pods.Items) == 0, nil
}

// Locked is the security context of every container a phase runs: no root,
// no privileges, nothing writable but the volumes it is given.
func Locked(user int64) *corev1.SecurityContext {
	return &corev1.SecurityContext{
		RunAsNonRoot:             ptr.To(true),
		RunAsUser:                ptr.To(user),
		RunAsGroup:               ptr.To(user),
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// SmallResources are the requests and limits of the short helper containers
// the operator runs (copying a file, saving a result): every pod the
// operator creates says what it needs, so none of them can starve a node.
// They count against a preview's resourceQuota, and a quota on limits.cpu
// refuses a pod with a container that has no CPU limit.
func SmallResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
	}
}

// Peer is somewhere pods the operator runs may connect to, besides DNS and
// the public internet: a private package mirror, a self-hosted Git server.
type Peer struct {
	// CIDR is an address range, such as "10.20.0.0/16".
	CIDR string `json:"cidr,omitempty"`
	// Namespace allows every pod of a namespace of this cluster.
	Namespace string `json:"namespace,omitempty"`
	// Ports limits the peer to these TCP ports; empty means every port.
	Ports []int32 `json:"ports,omitempty"`
}

var (
	privateV4 = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "100.64.0.0/10", "127.0.0.0/8"}
	privateV6 = []string{"fc00::/7", "fe80::/10", "::1/128"}
)

// DNSOptions say where pods may send DNS queries.
type DNSOptions struct {
	// Namespace and PodLabels select the cluster's DNS pods.
	Namespace string
	PodLabels map[string]string
	// AnyDestination allows port 53 to any address instead. It is needed
	// where DNS is answered by something that is not a pod, such as a
	// node-local cache on the node's own network, and lets a pod send
	// anything to port 53 anywhere.
	AnyDestination bool
	// Port the DNS pods listen on. Default 53; 5353 on OpenShift, whose
	// rules see the port of the pod and not that of the Service.
	Port int32
}

// nodeDNSCacheLabels select the pods of NodeLocal DNSCache. Where a cluster
// runs it as pods (Google Kubernetes Engine does), a query sent to the
// cluster's DNS is answered by the cache pod on the same node, so a rule that
// allows only the DNS pods lets no name resolve. Where there is no such pod,
// this selects nothing.
var nodeDNSCacheLabels = map[string]string{"k8s-app": "node-local-dns"}

var dnsOptions = DNSOptions{Namespace: "kube-system", PodLabels: map[string]string{"k8s-app": "kube-dns"}, Port: 53}

// SetDNS replaces where pods may send DNS queries. Call it before the
// manager starts.
func SetDNS(options DNSOptions) {
	if options.Namespace == "" {
		options.Namespace = "kube-system"
	}
	if len(options.PodLabels) == 0 {
		options.PodLabels = map[string]string{"k8s-app": "kube-dns"}
	}
	if options.Port == 0 {
		options.Port = 53
	}
	dnsOptions = options
}

// DNSEgress is the rule that lets a pod resolve names: the DNS port of the
// cluster's DNS pods, of the cache pods a cluster may run on each node, and
// nothing else. An open port 53 to any address would be a way out of every
// other rule.
func DNSEgress() networkingv1.NetworkPolicyEgressRule {
	dns := intstr.FromInt32(dnsOptions.Port)
	rule := networkingv1.NetworkPolicyEgressRule{Ports: []networkingv1.NetworkPolicyPort{
		{Protocol: ptr.To(corev1.ProtocolUDP), Port: &dns},
		{Protocol: ptr.To(corev1.ProtocolTCP), Port: &dns},
	}}
	if !dnsOptions.AnyDestination {
		for _, pods := range []map[string]string{dnsOptions.PodLabels, nodeDNSCacheLabels} {
			rule.To = append(rule.To, networkingv1.NetworkPolicyPeer{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: dnsOptions.Namespace}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: pods},
			})
		}
	}
	return rule
}

// PublicAddresses are all addresses but the private ones: the internet, and
// nothing inside the cluster or the network around it.
func PublicAddresses() []networkingv1.NetworkPolicyPeer {
	return []networkingv1.NetworkPolicyPeer{
		{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: privateV4}},
		{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: privateV6}},
	}
}

// Egress builds the outbound rules of pods a phase runs: DNS, HTTPS (or any
// port) to public addresses, and the peers given. Everything else, private
// addresses and other namespaces included, stays closed.
func Egress(httpsOnly bool, peers ...Peer) []networkingv1.NetworkPolicyEgressRule {
	internet := networkingv1.NetworkPolicyEgressRule{To: PublicAddresses()}
	if httpsOnly {
		internet.Ports = tcpPorts(443)
	}
	return append([]networkingv1.NetworkPolicyEgressRule{DNSEgress(), internet}, PeerRules(peers...)...)
}

// PeerRules are the outbound rules that open the peers given, one each.
func PeerRules(peers ...Peer) []networkingv1.NetworkPolicyEgressRule {
	var rules []networkingv1.NetworkPolicyEgressRule
	for _, peer := range peers {
		rule := networkingv1.NetworkPolicyEgressRule{Ports: tcpPorts(peer.Ports...)}
		switch {
		case peer.CIDR != "":
			rule.To = []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: peer.CIDR}}}
		case peer.Namespace != "":
			rule.To = []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: peer.Namespace}},
			}}
		default:
			continue
		}
		rules = append(rules, rule)
	}
	return rules
}

// CheckPeers reports the first peer that names no place, or one that is not
// an address range.
func CheckPeers(peers []Peer) error {
	for i, peer := range peers {
		switch {
		case peer.CIDR != "" && peer.Namespace != "":
			return fmt.Errorf("entry %d names both a cidr and a namespace; make it two entries", i+1)
		case peer.CIDR != "":
			if _, err := netip.ParsePrefix(peer.CIDR); err != nil {
				return fmt.Errorf("entry %d: %q is not an address range such as 10.20.0.0/16", i+1, peer.CIDR)
			}
		case peer.Namespace == "":
			return fmt.Errorf("entry %d needs a cidr or a namespace", i+1)
		}
	}
	return nil
}

func tcpPorts(ports ...int32) []networkingv1.NetworkPolicyPort {
	var out []networkingv1.NetworkPolicyPort
	for _, port := range ports {
		p := intstr.FromInt32(port)
		out = append(out, networkingv1.NetworkPolicyPort{Protocol: ptr.To(corev1.ProtocolTCP), Port: &p})
	}
	return out
}

// DNSName turns any text into something usable inside an object name.
func DNSName(text string, max int) string {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if len(name) > max {
		name = strings.Trim(name[:max], "-")
	}
	if name == "" {
		name = "x"
	}
	return name
}

// UniqueDNSName is DNSName for names that must differ when the texts do: a
// text that had to be cut ends in a hash of the whole.
func UniqueDNSName(text string, max int) string {
	name := DNSName(text, len(text)+1)
	if len(name) <= max {
		return name
	}
	hash := Hash(text)
	return DNSName(name, max-len(hash)-1) + "-" + hash
}

// Short returns the first seven characters of a commit.
func Short(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

// Tail returns the last n lines of text.
func Tail(text string, n int) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// Own makes the environment the owner of an object in its namespace, so
// that a change to the object wakes the environment up.
func Own(env *v1alpha1.Environment, obj client.Object, c client.Client) error {
	return controllerutil.SetControllerReference(env, obj, c.Scheme())
}

// APIServer returns where the cluster's own API is served, for the few pods
// that must hand a result back to it. A network policy sees the addresses
// behind the "kubernetes" Service, not the Service itself.
func APIServer(ctx context.Context, c client.Reader) []Peer {
	var peers []Peer
	var slices discoveryv1.EndpointSliceList
	if err := c.List(ctx, &slices, client.InNamespace(metav1.NamespaceDefault),
		client.MatchingLabels{discoveryv1.LabelServiceName: "kubernetes"}); err != nil {
		return nil
	}
	for _, slice := range slices.Items {
		var ports []int32
		for _, port := range slice.Ports {
			if port.Port != nil {
				ports = append(ports, *port.Port)
			}
		}
		for _, endpoint := range slice.Endpoints {
			for _, address := range endpoint.Addresses {
				suffix := "/32"
				if strings.Contains(address, ":") {
					suffix = "/128"
				}
				peers = append(peers, Peer{CIDR: address + suffix, Ports: ports})
			}
		}
	}
	return peers
}

// PodDefaults is what whoever runs the operator adds to every pod the
// operator itself runs (connectors and their short helpers): what a locked
// down cluster needs before such a pod can start or get out. A proxy and a
// private certificate authority (Env, Volumes, VolumeMounts), and where
// the pods may run (NodeSelector, Tolerations, PriorityClassName). It is the
// operator's setting: no Project and no stack file can change it. Services
// of a stack never get it.
type PodDefaults struct {
	// Env is added to every container, such as HTTPS_PROXY and NO_PROXY.
	Env []corev1.EnvVar `json:"env,omitempty"`
	// Volumes and VolumeMounts: the mounts are added to every container.
	Volumes           []corev1.Volume      `json:"volumes,omitempty"`
	VolumeMounts      []corev1.VolumeMount `json:"volumeMounts,omitempty"`
	NodeSelector      map[string]string    `json:"nodeSelector,omitempty"`
	Tolerations       []corev1.Toleration  `json:"tolerations,omitempty"`
	PriorityClassName string               `json:"priorityClassName,omitempty"`
	Annotations       map[string]string    `json:"annotations,omitempty"`
	Labels            map[string]string    `json:"labels,omitempty"`
}

// defaultsPrefix begins the names of the copies of what the defaults'
// volumes name. It is under the reserved prefix "connection-", so no
// service of a stack can ask for such a Secret.
const defaultsPrefix = "connection-defaults-"

// VolumesIn returns the defaults' volumes for a pod in a namespace. A
// ConfigMap or Secret that a volume names is looked for in the operator's
// own namespace (from) and copied to where the pod runs, under a name of the
// operator's: a bundle of certificates is put in one place only. When it is
// not there, the volume is returned as it was written, and the pod's events
// say what it cannot find.
func (d PodDefaults) VolumesIn(ctx context.Context, c client.Client, from, namespace string) ([]corev1.Volume, error) {
	var volumes []corev1.Volume
	for _, volume := range d.Volumes {
		volume = *volume.DeepCopy()
		var copy client.Object
		switch {
		case from == namespace:
		case volume.ConfigMap != nil:
			source := &corev1.ConfigMap{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: from, Name: volume.ConfigMap.Name}, source); err != nil {
				if !apierrors.IsNotFound(err) {
					return nil, err
				}
				break
			}
			volume.ConfigMap.Name = defaultsPrefix + volume.ConfigMap.Name
			copy = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: volume.ConfigMap.Name}, Data: source.Data, BinaryData: source.BinaryData}
		case volume.Secret != nil:
			source := &corev1.Secret{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: from, Name: volume.Secret.SecretName}, source); err != nil {
				if !apierrors.IsNotFound(err) {
					return nil, err
				}
				break
			}
			volume.Secret.SecretName = defaultsPrefix + volume.Secret.SecretName
			copy = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: volume.Secret.SecretName}, Type: source.Type, Data: source.Data}
		}
		if copy != nil {
			copy.SetNamespace(namespace)
			copy.SetLabels(map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue, v1alpha1.LabelComponent: "pod-defaults"})
			if err := Apply(ctx, c, copy, client.FieldOwner("kubernetes-environments")); err != nil {
				return nil, err
			}
		}
		volumes = append(volumes, volume)
	}
	return volumes, nil
}

// Template is the pod template of a pod the operator runs: the pod and its
// own labels and annotations, with the defaults underneath. The pod's
// volumes come from VolumesIn. What the
// operator sets itself always wins, so a default can never change which
// pods a selector finds or what a container was given.
//
// A service mesh that adds a proxy container to every pod is told to leave
// these alone: a short Job would never finish beside a proxy that keeps
// running, and a connector's tunnel is not HTTP a proxy understands.
func (d PodDefaults) Template(labels, annotations map[string]string, pod corev1.PodSpec) corev1.PodTemplateSpec {
	merged := func(layers ...map[string]string) map[string]string {
		out := map[string]string{}
		for _, layer := range layers {
			for k, v := range layer {
				out[k] = v
			}
		}
		return out
	}
	for _, containers := range [][]corev1.Container{pod.InitContainers, pod.Containers} {
		for i := range containers {
			c := &containers[i]
			set := map[string]bool{}
			for _, e := range c.Env {
				set[e.Name] = true
			}
			for _, e := range d.Env {
				if !set[e.Name] {
					c.Env = append(c.Env, e)
				}
			}
			c.VolumeMounts = append(c.VolumeMounts, d.VolumeMounts...)
		}
	}
	if len(d.NodeSelector) > 0 {
		pod.NodeSelector = merged(d.NodeSelector, pod.NodeSelector)
	}
	pod.Tolerations = append(pod.Tolerations, d.Tolerations...)
	if pod.PriorityClassName == "" {
		pod.PriorityClassName = d.PriorityClassName
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: merged(map[string]string{"sidecar.istio.io/inject": "false"}, d.Labels, labels),
			Annotations: merged(map[string]string{"sidecar.istio.io/inject": "false", "linkerd.io/inject": "disabled"},
				d.Annotations, annotations),
		},
		Spec: pod,
	}
}

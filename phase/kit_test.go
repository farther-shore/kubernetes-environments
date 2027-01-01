package phase

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

func TestDecodeConfigRejectsUnknownFields(t *testing.T) {
	var cfg struct {
		Mode string `json:"mode"`
	}
	if err := DecodeConfig(runtime.RawExtension{Raw: []byte(`{"mode":"relay"}`)}, &cfg); err != nil || cfg.Mode != "relay" {
		t.Fatalf("cfg = %+v, err = %v", cfg, err)
	}
	err := DecodeConfig(runtime.RawExtension{Raw: []byte(`{"mode":"relay","mdoe":"x"}`)}, &cfg)
	if err == nil || !strings.Contains(err.Error(), `unknown field "mdoe"`) {
		t.Errorf("a misspelt field must be named: %v", err)
	}
	if err := DecodeConfig(runtime.RawExtension{}, &cfg); err == nil {
		t.Error("a phase that reads its configuration must be told when there is none")
	}
}

// A quota on limits.cpu refuses a pod with a container without a CPU limit.
func TestSmallResourcesFitAnyQuota(t *testing.T) {
	r := SmallResources()
	for name, list := range map[string]corev1.ResourceList{"requests": r.Requests, "limits": r.Limits} {
		if list.Cpu().IsZero() || list.Memory().IsZero() {
			t.Errorf("%s = %v, want CPU and memory", name, list)
		}
	}
}

func preview() *v1alpha1.Environment {
	return &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "shop-pr-12"},
		Spec: v1alpha1.EnvironmentSpec{
			Kind: v1alpha1.KindPreview, Commit: "0123456789abcdef",
			ProjectRef:  v1alpha1.ProjectReference{Namespace: "team", Name: "shop"},
			PullRequest: 12, Branch: "feature/x",
		},
	}
}

func TestRenderFillsInTheEnvironment(t *testing.T) {
	data := DataFor(preview())
	got, err := Render("preview/pr-{{.PullRequest}}-{{.Branch}}-{{.Environment}}-{{.Kind}}-{{.ShortCommit}}", data)
	if err != nil || got != "preview/pr-12-feature/x-shop-pr-12-preview-0123456" {
		t.Errorf("rendered %q, %v", got, err)
	}
	if _, err := Render("{{.Nope}}", data); err == nil {
		t.Error("a name that does not exist must be an error, not an empty string")
	}
	if _, err := Render("{{", data); err == nil {
		t.Error("a broken template must be an error")
	}
	production := preview()
	production.Spec.Kind, production.Spec.PullRequest = v1alpha1.KindProduction, 0
	if got, _ := Render("{{.PullRequest}}/{{.Kind}}", DataFor(production)); got != "0/production" || !IsProduction(production) {
		t.Errorf("production rendered %q", got)
	}
}

func TestNamesAndHashes(t *testing.T) {
	if Hash("a", "b") == Hash("ab") || Hash("a", "b") != Hash("a", "b") || len(Hash("a")) != 10 {
		t.Error("Hash must be stable, 10 characters, and tell its parts apart")
	}
	for in, want := range map[string]string{"My Network!": "my-network", "": "x", "---": "x", "abcdefgh": "abcde"} {
		max := 20
		if in == "abcdefgh" {
			max = 5
		}
		if got := DNSName(in, max); got != want {
			t.Errorf("DNSName(%q) = %q, want %q", in, got, want)
		}
	}
	public, private := UniqueDNSName("customer-facing-subscription-management-api-public", 40), UniqueDNSName("customer-facing-subscription-management-api-private", 40)
	if public == private || len(public) > 40 || len(private) > 40 || UniqueDNSName("web", 40) != "web" {
		t.Errorf("UniqueDNSName = %q and %q, want two names of at most 40 characters", public, private)
	}
	if Short("0123456789") != "0123456" || Short("abc") != "abc" {
		t.Error("Short")
	}
	if Tail("a\nb\nc\n", 2) != "b\nc" || Tail("a", 5) != "a" {
		t.Error("Tail")
	}
	labels := Labels(preview(), "connector")
	if labels[v1alpha1.LabelComponent] != "connector" || labels[v1alpha1.LabelManagedBy] != v1alpha1.ManagedByValue || labels[v1alpha1.LabelEnvironment] != "shop-pr-12" {
		t.Errorf("labels = %v", labels)
	}
	if Digest(map[string][]byte{"a": []byte("1")}) == Digest(map[string][]byte{"a": []byte("2")}) ||
		Digest(map[string][]byte{"a": []byte("1"), "b": nil}) != Digest(map[string][]byte{"b": nil, "a": []byte("1")}) {
		t.Error("Digest must depend on the content and not on the order")
	}
}

// Pods a phase runs may reach DNS, the public internet and the peers that
// were named: never private addresses, never other namespaces.
func TestEgressKeepsPrivateAddressesClosed(t *testing.T) {
	rules := Egress(true, Peer{Namespace: "mirror", Ports: []int32{8080}}, Peer{CIDR: "10.1.2.3/32"}, Peer{})
	if len(rules) != 4 {
		t.Fatalf("rules = %d, want dns, internet and two peers", len(rules))
	}
	// DNS goes to the cluster's DNS pods only: port 53 open to any address
	// would be a way around every other rule.
	dns := rules[0]
	if dns.Ports[0].Port.IntValue() != 53 {
		t.Errorf("dns rule = %+v", dns)
	}
	wantDNSPeers(t, dns, "kube-dns")
	internet := rules[1]
	if internet.Ports[0].Port.IntValue() != 443 || internet.To[0].IPBlock.CIDR != "0.0.0.0/0" {
		t.Errorf("internet rule = %+v", internet)
	}
	closed := strings.Join(internet.To[0].IPBlock.Except, ",")
	for _, private := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"} {
		if !strings.Contains(closed, private) {
			t.Errorf("%s is reachable", private)
		}
	}
	if rules[2].To[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "mirror" || rules[2].Ports[0].Port.IntValue() != 8080 {
		t.Errorf("namespace peer = %+v", rules[2])
	}
	if rules[3].To[0].IPBlock.CIDR != "10.1.2.3/32" {
		t.Errorf("address peer = %+v", rules[3])
	}
	if any := Egress(false); len(any[1].Ports) != 0 {
		t.Error("without httpsOnly every port is open to the internet")
	}
	locked := Locked(1234)
	if !*locked.RunAsNonRoot || *locked.AllowPrivilegeEscalation || !*locked.ReadOnlyRootFilesystem || locked.Capabilities.Drop[0] != "ALL" {
		t.Errorf("Locked = %+v", locked)
	}
}

// Who gets a secret of the project, and what a preview gets only because
// it refers to another environment.
func TestWhoReceivesAProjectSecret(t *testing.T) {
	env := func(kind v1alpha1.EnvironmentKind, name string, fork bool) *v1alpha1.Environment {
		return &v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{Kind: kind, Name: name, Fork: fork}}
	}
	production, staging := env(v1alpha1.KindProduction, "", false), env(v1alpha1.KindPersistent, "staging", false)
	pr, fork := env(v1alpha1.KindPreview, "", false), env(v1alpha1.KindPreview, "", true)
	type audiences = []v1alpha1.SecretAudience
	for _, c := range []struct {
		env           *v1alpha1.Environment
		audiences     audiences
		reference     string
		own, borrowed bool
	}{
		{production, nil, "", true, false},
		{staging, nil, "", false, false},
		{pr, nil, "", false, false},
		{pr, nil, "staging", false, false},
		{pr, nil, "production", false, true},
		{fork, nil, "production", false, false},
		{staging, audiences{"staging"}, "", true, false},
		{staging, audiences{"preview", "production"}, "production", false, false},
		{pr, audiences{"staging"}, "", false, false},
		{pr, audiences{"staging"}, "staging", false, true},
		{pr, audiences{"staging", "preview"}, "staging", true, false},
		{fork, audiences{"staging"}, "staging", false, false},
		{fork, audiences{"preview"}, "staging", true, false},
	} {
		project := &v1alpha1.Project{}
		project.Spec.Previews.Reference = c.reference
		if own, borrowed := Receives(c.env, c.audiences), ReceivesByReference(project, c.env, c.audiences); own != c.own || borrowed != c.borrowed {
			t.Errorf("%s (fork %v) of %v, reference %q: %v, by reference %v; want %v, %v",
				c.env.Spec.Audience(), c.env.Spec.Fork, c.audiences, c.reference, own, borrowed, c.own, c.borrowed)
		}
	}
}

// wantDNSPeers checks that a DNS rule opens port 53 to the cluster's DNS pods
// and to the cache a cluster may run on each node, and to nothing else.
func wantDNSPeers(t *testing.T, rule networkingv1.NetworkPolicyEgressRule, dnsApp string) {
	t.Helper()
	var apps []string
	for _, peer := range rule.To {
		if peer.IPBlock != nil || peer.NamespaceSelector == nil || peer.PodSelector == nil ||
			peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "kube-system" || len(peer.PodSelector.MatchLabels) != 1 {
			t.Fatalf("port 53 is open to %+v", peer)
		}
		apps = append(apps, peer.PodSelector.MatchLabels["k8s-app"])
	}
	if want := []string{dnsApp, "node-local-dns"}; !slices.Equal(apps, want) {
		t.Errorf("port 53 is open to the pods %v, want %v", apps, want)
	}
}

// Google Kubernetes Engine answers DNS from a cache on every node: pods of
// their own, with a label of their own. With only the cluster's DNS pods
// allowed, no pod there could resolve a name (found on GKE, 2026-12-29).
func TestDNSReachesTheCacheOnEachNode(t *testing.T) {
	wantDNSPeers(t, DNSEgress(), "kube-dns")

	// Naming other DNS pods keeps the cache reachable.
	before := dnsOptions
	t.Cleanup(func() { dnsOptions = before })
	SetDNS(DNSOptions{PodLabels: map[string]string{"k8s-app": "coredns"}})
	wantDNSPeers(t, DNSEgress(), "coredns")

	// Any destination means no peers at all.
	SetDNS(DNSOptions{AnyDestination: true})
	if rule := DNSEgress(); len(rule.To) != 0 || len(rule.Ports) != 2 {
		t.Errorf("dns rule for any destination = %+v", rule)
	}
}

// What an administrator opens is opened exactly: the range or namespace
// named, on the ports named, and nothing beside it.
func TestPeerRulesOpenOnlyWhatIsNamed(t *testing.T) {
	rules := PeerRules(Peer{CIDR: "10.20.4.7/32", Ports: []int32{5432}}, Peer{Namespace: "kafka"}, Peer{})
	if len(rules) != 2 {
		t.Fatalf("%d rules, want one for each peer that names a place: %+v", len(rules), rules)
	}
	database, broker := rules[0], rules[1]
	if len(database.To) != 1 || database.To[0].IPBlock == nil || database.To[0].IPBlock.CIDR != "10.20.4.7/32" ||
		len(database.Ports) != 1 || database.Ports[0].Port.IntVal != 5432 || *database.Ports[0].Protocol != corev1.ProtocolTCP {
		t.Errorf("the database rule = %+v", database)
	}
	if len(broker.To) != 1 || broker.To[0].NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != "kafka" || broker.To[0].IPBlock != nil || len(broker.Ports) != 0 {
		t.Errorf("the namespace rule = %+v", broker)
	}
	for _, bad := range [][]Peer{{{CIDR: "10.20.0.0"}}, {{CIDR: "database.internal"}}, {{}}, {{CIDR: "10.0.0.0/8", Namespace: "kafka"}}} {
		if err := CheckPeers(bad); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
	if err := CheckPeers([]Peer{{CIDR: "10.20.0.0/16"}, {CIDR: "fd00::/8"}, {Namespace: "kafka"}}); err != nil {
		t.Errorf("good peers were refused: %v", err)
	}
}

// OpenShift's DNS pods listen on 5353, and a rule there sees that port.
func TestTheDNSPortFollowsTheSetting(t *testing.T) {
	before := dnsOptions
	t.Cleanup(func() { dnsOptions = before })
	ports := func() []int32 {
		var out []int32
		for _, port := range DNSEgress().Ports {
			out = append(out, port.Port.IntVal)
		}
		return out
	}
	if got := ports(); !slices.Equal(got, []int32{53, 53}) {
		t.Errorf("by default DNS is on %v", got)
	}
	SetDNS(DNSOptions{})
	if got := ports(); !slices.Equal(got, []int32{53, 53}) {
		t.Errorf("without a port DNS is on %v", got)
	}
	SetDNS(DNSOptions{Port: 5353})
	if got := ports(); !slices.Equal(got, []int32{5353, 5353}) {
		t.Errorf("with port 5353 DNS is on %v", got)
	}
}

// The defaults go under what the operator sets itself: they add a proxy, a
// certificate bundle and where to run, and can never change which pods a
// selector finds or what a container was given.
func TestPodDefaultsGoUnderWhatTheOperatorSets(t *testing.T) {
	defaults := PodDefaults{
		Env:               []corev1.EnvVar{{Name: "HTTPS_PROXY", Value: "http://proxy:3128"}, {Name: "FS_SECRET_KEY", Value: "theirs"}},
		VolumeMounts:      []corev1.VolumeMount{{Name: "ca", MountPath: "/etc/ca"}},
		NodeSelector:      map[string]string{"pool": "platform"},
		Tolerations:       []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}},
		PriorityClassName: "platform",
		Annotations:       map[string]string{"team": "platform", "digest": "theirs"},
		Labels:            map[string]string{"cost": "shared", "component": "theirs"},
	}
	pod := corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "init"}},
		Containers:     []corev1.Container{{Name: "main", Env: []corev1.EnvVar{{Name: "FS_SECRET_KEY", Value: "ours"}}, VolumeMounts: []corev1.VolumeMount{{Name: "state"}}}},
	}
	got := defaults.Template(map[string]string{"component": "ours"}, map[string]string{"digest": "ours"}, pod)

	for _, c := range append(got.Spec.InitContainers, got.Spec.Containers...) {
		env := map[string]string{}
		for _, e := range c.Env {
			if _, twice := env[e.Name]; twice {
				t.Errorf("%s: %s is set twice", c.Name, e.Name)
			}
			env[e.Name] = e.Value
		}
		if env["HTTPS_PROXY"] != "http://proxy:3128" {
			t.Errorf("%s has no proxy: %v", c.Name, env)
		}
		if c.Name == "main" && env["FS_SECRET_KEY"] != "ours" {
			t.Errorf("a default replaced what the container was given: %v", env)
		}
		if !slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "ca" && m.MountPath == "/etc/ca" }) {
			t.Errorf("%s does not mount the bundle: %v", c.Name, c.VolumeMounts)
		}
	}
	if got.Spec.NodeSelector["pool"] != "platform" || len(got.Spec.Tolerations) != 1 || got.Spec.PriorityClassName != "platform" {
		t.Errorf("where the pod runs: %v, %v, %q", got.Spec.NodeSelector, got.Spec.Tolerations, got.Spec.PriorityClassName)
	}
	if got.Labels["component"] != "ours" || got.Labels["cost"] != "shared" || got.Annotations["digest"] != "ours" || got.Annotations["team"] != "platform" {
		t.Errorf("labels %v, annotations %v", got.Labels, got.Annotations)
	}

	// Without any setting, a service mesh is told to leave the pod alone:
	// a Job beside a proxy that keeps running never finishes.
	plain := PodDefaults{}.Template(nil, nil, corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}})
	if plain.Annotations["sidecar.istio.io/inject"] != "false" || plain.Labels["sidecar.istio.io/inject"] != "false" || plain.Annotations["linkerd.io/inject"] != "disabled" {
		t.Errorf("a mesh would add its proxy: labels %v, annotations %v", plain.Labels, plain.Annotations)
	}
	if len(plain.Spec.Containers[0].Env) != 0 || plain.Spec.NodeSelector != nil || plain.Spec.PriorityClassName != "" {
		t.Errorf("without defaults the pod changed: %+v", plain.Spec)
	}
}

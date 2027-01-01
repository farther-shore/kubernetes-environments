package connection

import (
	"os"
	"regexp"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func envOf(c corev1.Container) map[string]string {
	out := map[string]string{}
	for _, e := range c.Env {
		out[e.Name] = e.Value
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			out[e.Name] = "secret:" + e.ValueFrom.SecretKeyRef.Name + "/" + e.ValueFrom.SecretKeyRef.Key
		}
	}
	return out
}

// What the operator asks of the connector, in one place: if the connector's
// commands or settings change, this is the test that says so.
func TestWhatTheConnectorIsAskedToDo(t *testing.T) {
	in := connectorInput{Image: "connector:1", APIURL: "https://api.example.test"}

	relay := relayContainer(in, "farthershore-business", "api", "pr-7", "http://api:8080")
	env := envOf(relay)
	if strings.Join(relay.Args, " ") != "dev" || len(relay.Command) != 0 ||
		env["FS_SECRET_KEY"] != "secret:farthershore-business/FS_SECRET_KEY" || env["FS_BACKEND"] != "api" ||
		env["FS_ENVIRONMENT"] != "pr-7" || env["FS_TUNNEL_TARGET"] != "http://api:8080" ||
		env["FS_TUNNEL_RECONNECT_WHEN_REPLACED"] != "1" || env["FARTHERSHORE_API_URL"] != "https://api.example.test" {
		t.Errorf("relay: args %v env %v", relay.Args, env)
	}
	if relay.ReadinessProbe.HTTPGet.Path != "/readyz" || relay.LivenessProbe.HTTPGet.Path != "/healthz" || relay.ReadinessProbe.HTTPGet.Port.IntValue() != 8080 {
		t.Errorf("relay probes = %+v %+v", relay.ReadinessProbe, relay.LivenessProbe)
	}
	sc := relay.SecurityContext
	if *sc.RunAsUser != 10001 || !*sc.ReadOnlyRootFilesystem || *sc.AllowPrivilegeEscalation {
		t.Errorf("relay security = %+v", sc)
	}
	writable := false
	for _, mount := range relay.VolumeMounts {
		if mount.MountPath == "/var/lib/farthershore" && !mount.ReadOnly {
			writable = true
		}
	}
	if !writable {
		t.Errorf("the state directory must be writable: %+v", relay.VolumeMounts)
	}

	if key := keyContainer(in); strings.Join(key.Args, " ") != "connect --print-machine-key" {
		t.Errorf("key: args %v", key.Args)
	}

	enroll := enrollContainer(in, "office", "enrollment")
	env = envOf(enroll)
	if strings.Join(enroll.Args, " ") != "connect" || env["FS_TUNNEL_NETWORK"] != "office" ||
		!strings.HasSuffix(env["FS_ENROLLMENT_TOKEN_FILE"], "/enrollment") || env["FS_ENROLLMENT_TOKEN"] != "" || env["FS_SECRET_KEY"] != "" {
		t.Errorf("enroll: args %v env %v", enroll.Args, env)
	}

	replica := networkContainer(in, "office")
	env = envOf(replica)
	if strings.Join(replica.Args, " ") != "connect" || env["FS_TUNNEL_NETWORK"] != "office" ||
		env["FS_TUNNEL_CREDENTIAL_FILE"] != "/run/secrets/farthershore-connector/credential.json" ||
		env["FS_ENROLLMENT_TOKEN_FILE"] != "" || env["FS_SECRET_KEY"] != "" {
		t.Errorf("replica: args %v env %v", replica.Args, env)
	}
	readOnly := false
	for _, mount := range replica.VolumeMounts {
		if mount.Name == "credential" && mount.ReadOnly {
			readOnly = true
		}
	}
	if !readOnly {
		t.Error("the credential must be mounted read-only")
	}

	add := ruleAddContainer(in, "farthershore-business", "net_1", "api", "production", "http://api.shop.svc.cluster.local:8080")
	if got := strings.Join(add.Args, " "); got != "rules add --network net_1 --backend api --env production --target http://api.shop.svc.cluster.local:8080 --format json" ||
		envOf(add)["FS_SECRET_KEY"] != "secret:farthershore-business/FS_SECRET_KEY" {
		t.Errorf("rules add: %s env %v", got, envOf(add))
	}
	remove := ruleRemoveContainer(in, "farthershore-business", "api.json")
	if got := strings.Join(remove.Args, " "); got != "rules remove --rule-file /run/farthershore-rules/api.json" {
		t.Errorf("rules remove: %s", got)
	}
	if got := enrollCommand("net_1"); got != "farthershore networks enrollments create --network net_1 --machine-public-key machine.pub --ttl 900 --out enrollment.json" {
		t.Errorf("enroll command = %s", got)
	}
}

func TestReadingWhatTheConnectorPrints(t *testing.T) {
	envelope := `{"ok":true,"data":{"ruleId":"rule_9","networkId":"net_1","environmentVersion":3}}`
	if record, id, ok := ruleRecord("Preparing…\n" + envelope + "\n"); !ok || id != "rule_9" || record != envelope {
		t.Errorf("envelope: %q %q %v", record, id, ok)
	}
	if _, id, ok := ruleRecord("{\n  \"ruleId\": \"rule_3\"\n}\n"); !ok || id != "rule_3" {
		t.Errorf("pretty record: %q %v", id, ok)
	}
	if _, _, ok := ruleRecord("nothing useful {\"other\":1}"); ok {
		t.Error("output without a rule must not be taken for one")
	}

	pem := "-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEA\n-----END PUBLIC KEY-----"
	if got := publicKey("some notice\n" + pem + "\ntrailing"); got != pem {
		t.Errorf("public key = %q", got)
	}
	if publicKey("no key here") != "" {
		t.Error("no key must be no key")
	}
	if credentialKey(map[string][]byte{"machine-key.pem": []byte("k")}) != "" ||
		credentialKey(map[string][]byte{"credential-office.json": []byte("{}"), "machine-key.pem": []byte("k")}) != "credential-office.json" ||
		credentialKey(map[string][]byte{"credential-office.json": nil}) != "" {
		t.Error("credentialKey")
	}

	for output, want := range map[string]string{
		"Rule prepare refused (ENVIRONMENT_NOT_FOUND). x": `waiting for environment "pr-1" to exist on Farther Shore`,
		"Rule prepare refused (NETWORK_NOT_READY).":       "waiting for the network to finish being set up",
		"Rule prepare refused (NETWORK_ERROR).":           "could not be reached",
		"Rule prepare refused (IDENTITY_MISMATCH).":       `refused the rule for backend "api" in environment "pr-1" (IDENTITY_MISMATCH)`,
		"panic: something\nlast words":                    `could not be added: last words`,
		"":                                                `the rule for backend "api" could not be added`,
	} {
		if got := explainRuleFailure(output, "api", "pr-1"); !strings.Contains(got, want) {
			t.Errorf("explainRuleFailure(%q) = %q, want it to contain %q", output, got, want)
		}
	}
	if !ruleAlreadyGone("Rule removal refused (RULE_NOT_FOUND).") || ruleAlreadyGone("Rule removal refused (IDENTITY_MISMATCH).") || ruleAlreadyGone("") {
		t.Error("ruleAlreadyGone")
	}
	if got := explainEnrollFailure("Farther Shore could not be reached"); !strings.Contains(got, "could not be reached") {
		t.Error(got)
	}
	if got := explainEnrollFailure("Enrollment refused (ENROLLMENT_EXPIRED)"); !strings.Contains(got, "the enrollment was refused") {
		t.Error(got)
	}
}

func TestSharedConnectorNames(t *testing.T) {
	a, b := sharedFor("team-a", "Office Network"), sharedFor("team-a", "office-network")
	if a.name == b.name || !strings.HasPrefix(a.name, "connector-office-net-") || len(a.name+"-enroll-12345678") > 63 {
		t.Errorf("names %q and %q must differ and stay short", a.name, b.name)
	}
	if sharedFor("team-a", "Office Network").name != a.name {
		t.Error("the name of a network's connector must be stable")
	}
	// The same network name in another namespace is another connector, with
	// another name and another label for policies to select.
	other := sharedFor("team-b", "Office Network")
	if other.name == a.name || other.key == a.key || other.labels("x")[LabelNetwork] == a.labels("x")[LabelNetwork] {
		t.Errorf("two namespaces share the connector %q", a.name)
	}
	// A tenant picks its networks' names, so it could search for one that
	// gives another tenant's connector: 26 characters of base32 are 128 bits.
	if len(a.key) != 26 || !strings.HasSuffix(a.name, "-"+a.key) {
		t.Errorf("the name %q does not carry the whole key %q", a.name, a.key)
	}
	// Joining the parts must not let one tenant spell another's key.
	if sharedFor("team", "a/net").key == sharedFor("team/a", "net").key || sharedFor("ab", "c").key == sharedFor("a", "bc").key {
		t.Error("different (namespace, network) pairs give the same connector")
	}
}

// The default connector image is one fixed version, the chart's.
func TestDefaultImageIsPinnedToTheChartVersion(t *testing.T) {
	chart, err := os.ReadFile("../../chart/Chart.yaml")
	if err != nil {
		t.Fatal(err)
	}
	version := regexp.MustCompile(`(?m)^appVersion: "?([^"\n]+)"?$`).FindStringSubmatch(string(chart))
	if version == nil {
		t.Fatal("chart/Chart.yaml has no appVersion")
	}
	repository, tag, tagged := strings.Cut(DefaultImage, ":")
	if !tagged || tag == "latest" || tag != version[1] || repository != "ghcr.io/farther-shore/connector" {
		t.Errorf("DefaultImage = %q, want ghcr.io/farther-shore/connector:%s", DefaultImage, version[1])
	}
}

// What the real connector image prints for `connect --print-machine-key`
// in a pod: a JSON result over several lines, the key's line breaks escaped.
const realKeyOutput = `{
  "schema_version": 1,
  "ok": true,
  "op": "tunnels.connect",
  "data": {
    "machinePublicKey": "-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEAK0Ya/0ofbALbkX0RhSbqhzaIDf8x+c3Wyv5kzb83GhE=\n-----END PUBLIC KEY-----\n",
    "stateDir": "/var/lib/farthershore/state"
  }
}
`

func TestThePublicKeyIsReadFromTheConnectorsJSONResult(t *testing.T) {
	want := "-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEAK0Ya/0ofbALbkX0RhSbqhzaIDf8x+c3Wyv5kzb83GhE=\n-----END PUBLIC KEY-----"
	if got := publicKey(realKeyOutput); got != want {
		t.Errorf("publicKey(JSON result) = %q, want the PEM with real line breaks", got)
	}
	if got := publicKey("some log line\n" + want + "\n"); got != want {
		t.Errorf("publicKey(plain PEM) = %q", got)
	}
	// A result that cannot be decoded must not yield a key with escaped
	// line breaks in it: no enrollment could ever be created for that.
	if got := publicKey(strings.Replace(realKeyOutput, `"ok": true,`, `"ok": true,,`, 1)); got != "" {
		t.Errorf("publicKey(broken JSON) = %q, want none", got)
	}
}

// The connector makes its state directory private when it starts and stops
// if it cannot, which it can only do to a folder it owns. Kubernetes gives a
// volume to the pod's group, so the state directory has to be a folder the
// connector creates inside the volume, never the volume's own root.
func TestTheStateDirectoryIsAFolderInsideTheVolume(t *testing.T) {
	in := connectorInput{Image: "connector:1"}
	for name, c := range map[string]corev1.Container{
		"relay": relayContainer(in, "key", "api", "pr-1", "http://api"), "key": keyContainer(in),
		"enroll": enrollContainer(in, "net", "enrollment"), "network": networkContainer(in, "net"),
		"rule add": ruleAddContainer(in, "key", "net", "api", "pr-1", "http://api"), "rule remove": ruleRemoveContainer(in, "key", "rule.json"),
	} {
		mount, dir := "", ""
		for _, m := range c.VolumeMounts {
			if m.Name == "state" {
				mount = m.MountPath
			}
		}
		for _, e := range c.Env {
			if e.Name == "FS_TUNNEL_STATE_DIR" {
				dir = e.Value
			}
		}
		if mount == "" || dir == mount || !strings.HasPrefix(dir, mount+"/") {
			t.Errorf("%s: state volume at %q, FS_TUNNEL_STATE_DIR %q; want a folder inside the volume", name, mount, dir)
		}
	}
}

func TestAnUnknownOutcomeIsReportedAsUnreachable(t *testing.T) {
	out := `"message": "Rule prepare refused (OUTCOME_UNKNOWN). Verify your secret key, backend, environment, and network capacity."`
	if got := explainRuleFailure(out, "api", "pr-1"); !strings.Contains(got, "could not be reached") {
		t.Errorf("explainRuleFailure = %q", got)
	}
}

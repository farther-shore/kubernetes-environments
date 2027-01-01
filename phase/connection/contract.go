package connection

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/farther-shore/kubernetes-environments/phase"
)

// This file is the ONLY place that knows how the Farther Shore connector
// image is driven: its arguments, environment variables, files, ports and
// the text it prints. It follows the image's own contract (the "Container
// contract" section of the connector image's README). When that contract
// changes, this file changes and nothing else does.
//
// The image's entrypoint already ends in the `tunnels` command group, so
// every argument list below starts at the subcommand.

const (
	// DefaultImage is the connector image used when the operator names none.
	// It names one version, the one this operator was built against, so
	// that what runs with a network's credential only changes when the
	// operator is upgraded. The chart's appVersion is kept equal to the tag.
	//
	// Each release publishes this image under the chart's version. Whoever
	// wants it from a registry of their own copies it there and sets
	// connection.image (see explainImage and docs/connection.md).
	DefaultImage = "ghcr.io/farther-shore/connector:0.1.0"

	// connectorUser is the user and group the image runs as.
	connectorUser int64 = 10001
	// stateMount is where the connector's scratch volume is mounted: the
	// one path it writes to.
	stateMount = "/var/lib/farthershore"
	// stateDir is the connector's state directory, a folder inside the
	// volume that the connector creates itself. The connector makes its
	// state directory private (mode 0700) every time it starts and stops if
	// it cannot. It can do that only to a folder it owns, and Kubernetes
	// hands a volume to the pod's group, not to its user.
	stateDir = stateMount + "/state"
	// healthPort serves GET /healthz (running) and GET /readyz (connected).
	healthPort int32 = 8080
	// stopSeconds is how long a connector gets to finish requests in flight
	// after it is asked to stop: it drains for up to 25 seconds.
	stopSeconds int64 = 40

	// machineKeyFile is the connector's machine key in its state directory.
	machineKeyFile = "machine-key.pem"
	// credentialPattern matches the file a network connector stores its
	// credential in once it has enrolled.
	credentialPattern = "credential-*.json"
	// credentialMount is where replicas find the credential, read-only.
	credentialMount = "/run/secrets/farthershore-connector"
	credentialFile  = "credential.json"
	// enrollmentMount is where the enrollment Secret is mounted.
	enrollmentMount = "/run/secrets/farthershore-enrollment"
	// ruleMount is where saved rule records are mounted for removal.
	ruleMount = "/run/farthershore-rules"

	envAPIURL   = "FARTHERSHORE_API_URL"
	envStateDir = "FS_TUNNEL_STATE_DIR"
	envKey      = "FS_SECRET_KEY"
)

// connectorInput is what every connector container needs.
type connectorInput struct {
	Image     string
	Resources corev1.ResourceRequirements
	// APIURL overrides the platform API the connector talks to; "" keeps
	// the image's default.
	APIURL string
}

func (in connectorInput) container(name string, args []string, env []corev1.EnvVar) corev1.Container {
	env = append(env, corev1.EnvVar{Name: envStateDir, Value: stateDir})
	if in.APIURL != "" {
		env = append(env, corev1.EnvVar{Name: envAPIURL, Value: in.APIURL})
	}
	resources := in.Resources
	if len(resources.Requests) == 0 && len(resources.Limits) == 0 {
		resources = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("25m"), corev1.ResourceMemory: resource.MustParse("96Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
		}
	}
	return corev1.Container{
		Name: name, Image: in.Image, Args: args, Env: env, Resources: resources,
		SecurityContext: phase.Locked(connectorUser),
		VolumeMounts: []corev1.VolumeMount{
			{Name: "state", MountPath: stateMount},
			{Name: "tmp", MountPath: "/tmp"},
		},
	}
}

// probes are the image's suggested timings: ready every 10 seconds, alive
// every 20 with three failures allowed, a minute to start.
func probes(c *corev1.Container) {
	get := func(path string) corev1.ProbeHandler {
		return corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromInt32(healthPort)}}
	}
	c.Ports = []corev1.ContainerPort{{Name: "health", ContainerPort: healthPort, Protocol: corev1.ProtocolTCP}}
	c.StartupProbe = &corev1.Probe{ProbeHandler: get("/healthz"), PeriodSeconds: 2, FailureThreshold: 30}
	c.ReadinessProbe = &corev1.Probe{ProbeHandler: get("/readyz"), PeriodSeconds: 10, FailureThreshold: 1}
	c.LivenessProbe = &corev1.Probe{ProbeHandler: get("/healthz"), PeriodSeconds: 20, FailureThreshold: 3}
}

// volumes are the two scratch volumes every connector container mounts.
func volumes() []corev1.Volume {
	return []corev1.Volume{
		{Name: "state", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
}

// keyEnv hands a container the business's secret key from the copy of it in
// the container's own namespace.
func keyEnv(secret string) corev1.EnvVar {
	return corev1.EnvVar{Name: envKey, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: envKey,
	}}}
}

// relayContainer runs a preview relay: `dev`, configured by environment
// variables. It serves one backend of one environment that is not production.
func relayContainer(in connectorInput, keySecret, backend, environment, target string) corev1.Container {
	c := in.container("connector", []string{"dev"}, []corev1.EnvVar{
		keyEnv(keySecret),
		{Name: "FS_BACKEND", Value: backend},
		{Name: "FS_ENVIRONMENT", Value: environment},
		{Name: "FS_TUNNEL_TARGET", Value: target},
		// Another client taking the backend over must not end this one for good.
		{Name: "FS_TUNNEL_RECONNECT_WHEN_REPLACED", Value: "1"},
	})
	probes(&c)
	return c
}

// keyContainer creates the connector's machine key in its state directory
// and prints the public half: `connect --print-machine-key`. It starts
// nothing and needs no credentials. An enrollment is created for this key.
func keyContainer(in connectorInput) corev1.Container {
	return in.container("connector", []string{"connect", "--print-machine-key"}, nil)
}

// enrollContainer runs a network connector for the first time: with its
// machine key already in the state directory, it trades the mounted
// enrollment for a credential, which it stores there too. A network that
// is still being set up is retried by the connector itself.
func enrollContainer(in connectorInput, network, key string) corev1.Container {
	c := in.container("connector", []string{"connect"}, []corev1.EnvVar{
		{Name: "FS_TUNNEL_NETWORK", Value: network},
		{Name: "FS_ENROLLMENT_TOKEN_FILE", Value: enrollmentMount + "/" + key},
	})
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "enrollment", MountPath: enrollmentMount, ReadOnly: true})
	return c
}

// networkContainer runs one replica of a network connector: `connect` with
// the credential as a read-only file and a state directory of its own.
// Replicas may share a credential; they must never share a state directory.
func networkContainer(in connectorInput, network string) corev1.Container {
	c := in.container("connector", []string{"connect"}, []corev1.EnvVar{
		{Name: "FS_TUNNEL_NETWORK", Value: network},
		{Name: "FS_TUNNEL_CREDENTIAL_FILE", Value: credentialMount + "/" + credentialFile},
	})
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "credential", MountPath: credentialMount, ReadOnly: true})
	probes(&c)
	return c
}

// credentialKey returns the name of the file, among a connector's saved
// state, that holds its credential; "" when it has none.
func credentialKey(state map[string][]byte) string {
	for name, content := range state {
		if strings.HasPrefix(name, "credential-") && strings.HasSuffix(name, ".json") && len(content) > 0 {
			return name
		}
	}
	return ""
}

var pemBlock = regexp.MustCompile(`(?s)-----BEGIN PUBLIC KEY-----.*?-----END PUBLIC KEY-----`)

// publicKey finds the public key in what `connect --print-machine-key`
// printed. Run without a terminal, as in a pod, the connector prints a JSON
// result with the key under data.machinePublicKey, its line breaks escaped;
// the key is taken from there, so that it is a real PEM file again.
func publicKey(output string) string {
	if start, end := strings.Index(output, "{"), strings.LastIndex(output, "}"); start >= 0 && end > start {
		var result struct {
			Data struct {
				MachinePublicKey string `json:"machinePublicKey"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(output[start:end+1]), &result) == nil {
			if key := pemBlock.FindString(result.Data.MachinePublicKey); key != "" {
				return key
			}
		}
	}
	key := pemBlock.FindString(output)
	if strings.Contains(key, `\n`) {
		return "" // an escaped key that could not be decoded is not a key
	}
	return key
}

// enrollCommand is what a person runs, where they are signed in, to create
// an enrollment for a connector's key.
func enrollCommand(network string) string {
	return "farthershore networks enrollments create --network " + network + " --machine-public-key machine.pub --ttl 900 --out enrollment.json"
}

// ruleAddContainer attaches one rule to a network with nothing but the
// business's secret key: requests for (backend, environment) go to target.
// Signed out, --network must be the network's ID. It prints the rule as JSON.
func ruleAddContainer(in connectorInput, keySecret, network, backend, environment, target string) corev1.Container {
	return in.container("rule", []string{
		"rules", "add", "--network", network, "--backend", backend, "--env", environment, "--target", target, "--format", "json",
	}, []corev1.EnvVar{keyEnv(keySecret)})
}

// ruleRemoveContainer removes the rule whose record `rules add` printed.
// The record is mounted from a ConfigMap; file is its key there.
func ruleRemoveContainer(in connectorInput, keySecret, file string) corev1.Container {
	c := in.container("rule", []string{"rules", "remove", "--rule-file", ruleMount + "/" + file}, []corev1.EnvVar{keyEnv(keySecret)})
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "rules", MountPath: ruleMount, ReadOnly: true})
	return c
}

// ruleRecord finds, in what `rules add` printed, the JSON that describes
// the rule: either the record itself or an envelope with it under "data".
// The whole JSON line is kept, since `rules remove --rule-file` reads it.
func ruleRecord(output string) (record, ruleID string, ok bool) {
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var parsed struct {
			RuleID string `json:"ruleId"`
			Data   struct {
				RuleID string `json:"ruleId"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(line), &parsed) != nil {
			continue
		}
		if id := parsed.RuleID + parsed.Data.RuleID; id != "" {
			return line, id, true
		}
	}
	// A record printed over several lines.
	if start, end := strings.Index(output, "{"), strings.LastIndex(output, "}"); start >= 0 && end > start {
		var parsed struct {
			RuleID string `json:"ruleId"`
			Data   struct {
				RuleID string `json:"ruleId"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(output[start:end+1]), &parsed) == nil {
			if id := parsed.RuleID + parsed.Data.RuleID; id != "" {
				return output[start : end+1], id, true
			}
		}
	}
	return "", "", false
}

// ruleServing reports whether requests reach the rule that `rules add`
// described. Only a platform that says they do not yet makes it false: an
// older one does not say.
func ruleServing(record string) bool {
	var parsed struct {
		Serving *bool `json:"serving"`
		Data    struct {
			Serving *bool `json:"serving"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(record), &parsed) != nil {
		return true
	}
	for _, serving := range []*bool{parsed.Serving, parsed.Data.Serving} {
		if serving != nil && !*serving {
			return false
		}
	}
	return true
}

// The codes a rule command can fail with. The upper-case ones are the
// platform's connection error codes: platformCodes is the whole list, and a
// test compares it with the platform's own. The lower-case ones come from
// the check of the secret key, before the rule is looked at.
const (
	codeTargetRequired       = "TARGET_REQUIRED"
	codeTargetAmbiguous      = "TARGET_AMBIGUOUS"
	codeTargetUnknown        = "TARGET_UNKNOWN"
	codeEnvironmentInactive  = "ENVIRONMENT_INACTIVE"
	codeIdentityMismatch     = "IDENTITY_MISMATCH"
	codeNetworkLimitReached  = "NETWORK_LIMIT_REACHED"
	codeNetworkScopeMismatch = "NETWORK_SCOPE_MISMATCH"
	codeRuleConflict         = "RULE_CONFLICT"
	codeOutcomeUncertain     = "OUTCOME_UNCERTAIN"
	codeNetworkNotReady      = "NETWORK_NOT_READY"
	// The environment is there and the key may use it, but it has no built
	// contract: it is still being built, or its latest build failed.
	codeEnvironmentNotBuilt    = "ENVIRONMENT_NOT_BUILT"
	codeEnvironmentBuildFailed = "ENVIRONMENT_BUILD_FAILED"

	codeInvalidToken         = "invalid_token"
	codeCapabilityNotGranted = "capability_not_granted"
)

// platformCodes are the platform's connection error codes, all of them.
var platformCodes = []string{
	codeTargetRequired, codeTargetAmbiguous, codeTargetUnknown, codeEnvironmentInactive, codeIdentityMismatch,
	codeNetworkLimitReached, codeNetworkScopeMismatch, codeRuleConflict, codeOutcomeUncertain, codeNetworkNotReady,
	codeEnvironmentNotBuilt, codeEnvironmentBuildFailed,
}

// KeyOperations is what the business's secret key must be allowed to do
// for the operator to register rules with it. A key created without naming
// operations lacks `tunnel`.
const KeyOperations = "gateway_verification,metering,health,tunnel"

// refusal matches the code in "… refused (CODE)". The platform's own codes
// are upper case; those of the secret-key check are lower case.
var refusal = regexp.MustCompile(`refused \(([A-Za-z0-9_]+)\)`)

// failure is what a failed rule command said: the code it was refused with
// ("" when it named none) and one line of its own words.
type failure struct{ code, words string }

// readFailure reads what a failed `rules add` or `rules remove` printed.
// Without a terminal the connector prints a JSON envelope over several
// lines, so the last line of its output is a lone "}": the reason is in
// error.message, with the platform's code in brackets, or in error.code.
func readFailure(output string) failure {
	var out failure
	if start, end := strings.Index(output, "{"), strings.LastIndex(output, "}"); start >= 0 && end > start {
		var envelope struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(output[start:end+1]), &envelope) == nil {
			out.words = strings.TrimSpace(envelope.Error.Message)
			if match := refusal.FindStringSubmatch(envelope.Error.Message); match != nil {
				out.code = match[1]
			} else if code := envelope.Error.Code; code != "" && code != "INTERNAL_ERROR" {
				out.code = code
			}
		}
	}
	if out.code == "" {
		if match := refusal.FindStringSubmatch(output); match != nil {
			out.code = match[1]
		}
	}
	if out.words == "" {
		out.words = lastLine(output)
	}
	if len(out.words) > 300 {
		out.words = out.words[:300] + "…"
	}
	return out
}

// transient reports a failure that says nothing about the rule: the
// platform was not reached, did not say what became of the request, or has
// no built contract for the environment yet and so looked at no rule.
func (f failure) transient() bool {
	switch f.code {
	case "NETWORK_ERROR", "TIMEOUT", "OUTCOME_UNKNOWN", "RESPONSE_UNREADABLE", codeOutcomeUncertain,
		codeEnvironmentNotBuilt, codeEnvironmentBuildFailed:
		return true
	}
	return false
}

// passes reports a transient failure that ends without anybody doing
// anything. A failed build may be the builder's contract, which only a
// person can fix.
func (f failure) passes() bool {
	return f.transient() && f.code != codeEnvironmentBuildFailed
}

// refusalPrefix is what the connector puts before the platform's own words.
var refusalPrefix = regexp.MustCompile(`^.*?refused \([A-Za-z0-9_]+\)\.?\s*`)

// buildFailure is why the platform says the environment's build failed, or
// "". A connector older than the code prints its own advice about the key
// in that place, which is not the reason.
func (f failure) buildFailure() string {
	words := strings.TrimSpace(refusalPrefix.ReplaceAllString(f.words, ""))
	if words == f.words || strings.HasPrefix(words, "Verify your") {
		return ""
	}
	return words
}

// later says, for a transient failure, why the rule is tried again. An
// answer that the outcome is uncertain is an answer: the platform was
// reached.
func (f failure) later() string {
	switch f.code {
	case codeEnvironmentNotBuilt:
		return "Farther Shore has not built the environment yet, which `farthershore environments list <business>` shows; trying again"
	case codeEnvironmentBuildFailed:
		if reason := f.buildFailure(); reason != "" {
			return "Farther Shore's build of the environment failed: " + reason + " Trying again"
		}
		return "Farther Shore's build of the environment failed, which `farthershore environments list <business>` explains; trying again"
	case codeOutcomeUncertain:
		return "Farther Shore answered that it cannot say yet (" + codeOutcomeUncertain + "): the network may be busy; trying again"
	}
	return "Farther Shore could not be reached; trying again"
}

// explainKey says what is wrong with the business's secret key, or "" when
// the failure is not about the key.
func (f failure) explainKey() string {
	switch f.code {
	case codeCapabilityNotGranted:
		return "the business's secret key may not change a network's rules: it lacks the `tunnel` operation. " +
			"Create a key that has it (farthershore backends keys create <business> --backend <backend> --operations " + KeyOperations +
			") and put it in the Secret the Project names"
	case codeInvalidToken:
		return "Farther Shore does not accept the business's secret key: it was revoked or rotated. Put the current key in the Secret the Project names"
	}
	return ""
}

// explainRuleFailure turns what a failed `rules add` printed into one plain
// sentence. Whatever the reason, the rule is tried again.
func explainRuleFailure(output, backend, environment string) string {
	f := readFailure(output)
	code := f.code
	if words := f.explainKey(); words != "" {
		return words
	}
	switch {
	case code == codeTargetUnknown:
		return fmt.Sprintf("waiting for environment %q to exist on Farther Shore; if it does, check that the business has a backend %q that serves it", environment, backend)
	case strings.Contains(code, "ENVIRONMENT") && strings.Contains(code, "NOT_FOUND"), code == "TARGET_NOT_FOUND":
		return fmt.Sprintf("waiting for environment %q to exist on Farther Shore", environment)
	case code == codeEnvironmentInactive:
		return fmt.Sprintf("waiting for environment %q to be active on Farther Shore", environment)
	case code == codeEnvironmentNotBuilt:
		return fmt.Sprintf("waiting for Farther Shore to build environment %q; `farthershore environments list <business>` shows its state", environment)
	case code == codeEnvironmentBuildFailed:
		if reason := f.buildFailure(); reason != "" {
			return fmt.Sprintf("Farther Shore's build of environment %q failed: %s", environment, reason)
		}
		return fmt.Sprintf("Farther Shore's build of environment %q failed; `farthershore environments list <business>` says why. "+
			"Farther Shore tries again by itself when the problem was on its side; otherwise fix the contract and push to the environment's branch", environment)
	case strings.Contains(code, "NOT_READY"):
		return "waiting for the network to finish being set up on Farther Shore"
	case f.transient():
		return f.later()
	case code == codeRuleConflict:
		return fmt.Sprintf("backend %q in environment %q already has a rule on Farther Shore that this environment cannot take over: it points at another target, "+
			"is on another network, or was registered with another secret key. Give the environment the key that registered it. Or: %s", backend, environment, howToRemove("farthershore networks rules remove"))
	case code == codeNetworkScopeMismatch:
		return fmt.Sprintf("Farther Shore refused the rule for backend %q in environment %q (%s): the network is not there for this business, or is not serving. "+
			"Check network.id, and that the network was not deleted, is within the plan's limit and is not kept to another business", backend, environment, code)
	case code == codeNetworkLimitReached:
		return fmt.Sprintf("Farther Shore refused the rule for backend %q in environment %q (%s): the plan does not cover this network, or the network already holds the 50 rules it can. "+
			"Remove a network or a rule that is no longer used", backend, environment, code)
	case code == codeTargetAmbiguous:
		return fmt.Sprintf("Farther Shore refused the rule for backend %q in environment %q (%s): more than one backend or environment of the business goes by that name", backend, environment, code)
	case code != "":
		return fmt.Sprintf("Farther Shore refused the rule for backend %q in environment %q (%s); check that the network has a connected connector, that the environment exists, that the backend uses a private connection, and the business key", backend, environment, code)
	}
	if f.words != "" {
		return fmt.Sprintf("the rule for backend %q could not be added: %s", backend, f.words)
	}
	return fmt.Sprintf("the rule for backend %q could not be added", backend)
}

// removal is what a failed `rules remove` means for the rule.
type removal int

const (
	// removalFailed: the rule may well be there still; the reason is in the
	// output.
	removalFailed removal = iota
	// removalGone: the platform said that there is no such rule.
	removalGone
	// removalUnsure: the platform answered that the rule's identity no
	// longer matches. It gives that one answer when the rule was removed
	// already (by hand, with its environment, backend or network, or with
	// the key that created it) and also when the rule is still there but is
	// not this key's to remove. Only asking again another way can tell.
	removalUnsure
)

// ruleRemoval reads what a failed `rules remove` printed.
func ruleRemoval(output string) removal {
	code := readFailure(output).code
	switch {
	case strings.Contains(code, "NOT_FOUND"):
		return removalGone
	case code == codeIdentityMismatch, code == codeNetworkScopeMismatch:
		return removalUnsure
	}
	return removalFailed
}

// ruleAlreadyGone reports whether a failed `rules remove` failed because
// the platform said the rule no longer exists, which is what the removal
// wanted. The platform's refusal of a mismatched identity is not that: see
// removalUnsure.
func ruleAlreadyGone(output string) bool { return ruleRemoval(output) == removalGone }

// explainRemovalFailure says, in one line, why a rule could not be removed.
func explainRemovalFailure(output string) string {
	f := readFailure(output)
	switch {
	case f.explainKey() != "":
		return f.explainKey()
	case f.transient():
		return f.later()
	case f.code != "":
		return fmt.Sprintf("Farther Shore refused (%s)", f.code)
	}
	return f.words
}

// check is what running `rules add` again for a rule on record says about
// that rule. Adding is safe to repeat: for the same key, network and target
// the platform answers with the rule that is there.
type check int

const (
	// checkFailed: nothing is known; the reason is in the output.
	checkFailed check = iota
	// checkAbsent: the platform knows no such environment or backend for
	// this business, and so holds no rule for it: a rule is removed with
	// its environment and its backend.
	checkAbsent
	// checkForeign: a rule for this backend and environment exists that
	// this key did not create, or that differs in network or target.
	checkForeign
	// checkLater: the platform was not reached.
	checkLater
)

// ruleCheck reads what a failed `rules add` means for a rule on record.
func ruleCheck(output string) check {
	f := readFailure(output)
	switch {
	case f.code == codeTargetUnknown:
		return checkAbsent
	case f.code == codeRuleConflict:
		return checkForeign
	case f.transient():
		return checkLater
	}
	return checkFailed
}

// ruleOwner returns the business a rule record was printed for.
func ruleOwner(record string) string {
	var parsed struct {
		BusinessID string `json:"businessId"`
		Data       struct {
			BusinessID string `json:"businessId"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(record), &parsed) != nil {
		return ""
	}
	return parsed.BusinessID + parsed.Data.BusinessID
}

// howToRemove says what a person can do about a rule that the key the
// operator holds may not remove. Being signed in is not enough: only the key
// that registered a rule removes it, or that key's end.
func howToRemove(command string) string {
	return "remove it with the secret key that registered it (" + command + "), or, if nobody has that key any more, " +
		"revoke it where you are signed in (farthershore backends keys revoke), which removes every rule it registered"
}

// removeCommand is what a person runs, with the key that registered it, to remove
// a rule the operator cannot.
func removeCommand(network, ruleID string) string {
	return "farthershore networks rules remove --network " + network + " --rule " + ruleID
}

// listCommand is what a person runs, where they are signed in, to see the
// rules of a network, and then to remove one.
func listCommand(network string) string {
	return strings.TrimSuffix("farthershore networks rules list --network "+network, " --network ") + ", then farthershore networks rules remove"
}

// explainImage says what to do about a connector image that cannot be
// pulled. Each release publishes the image the chart names by default, so
// this is a name someone set, a private registry without a login, or a
// cluster that cannot reach the registry.
func explainImage(image, reason string) string {
	return fmt.Sprintf("the connector image %q cannot be pulled (%s). Check the chart value connection.image: "+
		"leave it empty to run the connector released with the chart, or name an image the cluster can pull. "+
		"When its registry is private, name a login for it in the chart value imagePullSecrets. "+
		"To serve it from your own registry, copy the released image there. See docs/connection.md",
		image, reason)
}

// explainEnrollFailure says why a connector could not enroll.
func explainEnrollFailure(output string) string {
	switch {
	case strings.Contains(output, "could not be reached"):
		return "Farther Shore could not be reached to enroll the connector"
	case strings.Contains(output, "still being set up"):
		return "the network was still being set up on Farther Shore when the enrollment ran out"
	}
	return "the enrollment was refused: it expired, was already used, or was created for another key"
}

// lastLine returns the last line of output that says something: a line
// that is only brackets, as a printed JSON document ends with, says nothing.
func lastLine(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	last := ""
	for i := len(lines) - 1; i >= 0 && last == ""; i-- {
		last = strings.TrimSpace(lines[i])
		if strings.Trim(last, "{}[], ") == "" {
			last = ""
		}
	}
	if len(last) > 300 {
		last = last[:300] + "…"
	}
	return last
}

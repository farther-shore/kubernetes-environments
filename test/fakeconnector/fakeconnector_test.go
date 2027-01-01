package fakeconnector_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/farther-shore/kubernetes-environments/test/fakeconnector"
	"github.com/farther-shore/kubernetes-environments/test/fakeplatform"
)

type world struct {
	t        *testing.T
	platform *fakeplatform.Server
	url      string
}

func newWorld(t *testing.T) *world {
	platform := fakeplatform.New()
	server := httptest.NewServer(platform)
	t.Cleanup(server.Close)
	return &world{t: t, platform: platform, url: server.URL}
}

// run runs the fake connector to its end and returns what it printed.
func (w *world) run(ctx context.Context, env map[string]string, args ...string) (int, string) {
	var out bytes.Buffer
	env["FARTHERSHORE_API_URL"] = w.url
	code := fakeconnector.Run(ctx, fakeconnector.Options{
		Args: args, Getenv: func(name string) string { return env[name] }, Stdout: &out, Stderr: &out, Interval: 20 * time.Millisecond,
	})
	return code, out.String()
}

func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if check() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestRelayConnectsOnceItsEnvironmentExistsAndDisconnectsOnStop(t *testing.T) {
	w := newWorld(t)
	w.platform.AddBusiness("shop", "fsk_shop")
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		code, _ := w.run(ctx, map[string]string{"FS_SECRET_KEY": "fsk_shop", "FS_BACKEND": "api", "FS_ENVIRONMENT": "pr-1", "FS_TUNNEL_TARGET": "http://api:8080"}, "dev")
		done <- code
	}()
	time.Sleep(100 * time.Millisecond)
	if relays := w.platform.State().Relays; len(relays) != 0 {
		t.Fatalf("connected to an environment that does not exist: %+v", relays)
	}
	w.platform.AddEnvironment("shop", "pr-1")
	eventually(t, "the relay to connect", func() bool {
		relays := w.platform.State().Relays
		return len(relays) == 1 && relays[0].Connected && relays[0].Target == "http://api:8080" && relays[0].Business == "shop"
	})
	stop()
	if code := <-done; code != 0 {
		t.Errorf("exit code %d after a clean stop", code)
	}
	eventually(t, "the relay to disconnect", func() bool { return !w.platform.State().Relays[0].Connected })

	if code, out := w.run(context.Background(), map[string]string{"FS_SECRET_KEY": "fsk_shop", "FS_BACKEND": "api", "FS_ENVIRONMENT": "production", "FS_TUNNEL_TARGET": "http://api:8080"}, "dev"); code == 0 {
		t.Errorf("a relay must refuse production: %s", out)
	}
}

func TestRulesBelongToTheBusinessWhoseKeyAddedThem(t *testing.T) {
	w := newWorld(t)
	w.platform.AddBusiness("shop", "fsk_shop")
	w.platform.AddBusiness("blog", "fsk_blog")
	w.platform.AddEnvironment("shop", "pr-5")
	w.platform.AddNetwork("net_1", "office")

	add := []string{"rules", "add", "--network", "net_1", "--backend", "api", "--env", "pr-5", "--target", "http://api.shop.svc.cluster.local:8080"}
	// blog has no such environment: refused with the code the operator reads.
	if code, out := w.run(context.Background(), map[string]string{"FS_SECRET_KEY": "fsk_blog"}, add...); code == 0 || !strings.Contains(out, "Rule prepare refused (") {
		t.Errorf("another business added the rule: %d %s", code, out)
	}
	code, record := w.run(context.Background(), map[string]string{"FS_SECRET_KEY": "fsk_shop"}, add...)
	if code != 0 || !strings.Contains(record, `"ruleId"`) || !strings.Contains(record, `"environmentVersion"`) {
		t.Fatalf("rules add: %d %s", code, record)
	}
	if rules := w.platform.State().Rules; len(rules) != 1 || rules[0].Business != "shop" || rules[0].Network != "net_1" {
		t.Fatalf("rules = %+v", rules)
	}

	file := filepath.Join(t.TempDir(), "rule.json")
	if err := os.WriteFile(file, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	// The record alone is not enough: the key must be the business's own.
	if code, out := w.run(context.Background(), map[string]string{"FS_SECRET_KEY": "fsk_blog"}, "rules", "remove", "--rule-file", file); code == 0 || !strings.Contains(out, "Rule removal refused (") {
		t.Errorf("another business removed the rule: %d %s", code, out)
	}
	if state := w.platform.State(); len(state.Rules) != 1 || state.Refused == 0 {
		t.Fatalf("after the wrong key: rules %d, refused %d", len(state.Rules), state.Refused)
	}
	if code, out := w.run(context.Background(), map[string]string{"FS_SECRET_KEY": "fsk_shop"}, "rules", "remove", "--rule-file", file); code != 0 {
		t.Fatalf("rules remove: %s", out)
	}
	if state := w.platform.State(); len(state.Rules) != 0 || len(state.Removed) != 1 {
		t.Errorf("after removal: %+v", state)
	}
	// Removing it again is refused the way the platform refuses it: it has
	// no "not found" of its own, only an identity that no longer matches.
	// (This used to expect a NOT_FOUND code the platform never sends.)
	if code, out := w.run(context.Background(), map[string]string{"FS_SECRET_KEY": "fsk_shop"}, "rules", "remove", "--rule-file", file); code == 0 ||
		!strings.Contains(out, "Rule removal refused (IDENTITY_MISMATCH)") || strings.Contains(out, "NOT_FOUND") {
		t.Errorf("second removal: %d %s", code, out)
	}
}

// What the connector prints and what the platform answers are the real
// thing: the paths, the codes, and a JSON document on standard output
// whose last line is a closing brace.
func TestRuleRefusalsCarryThePlatformsOwnCodes(t *testing.T) {
	w := newWorld(t)
	w.platform.AddBusiness("shop", "fsk_shop")
	w.platform.AddBusiness("blog", "fsk_blog")
	w.platform.AddEnvironment("shop", "pr-5")
	w.platform.AddNetwork("net_1", "office")
	add := func(key, target string) (int, string) {
		return w.run(context.Background(), map[string]string{"FS_SECRET_KEY": key},
			"rules", "add", "--network", "net_1", "--backend", "api", "--env", "pr-5", "--target", target)
	}
	refused := func(what string, code int, out, want string) {
		t.Helper()
		var envelope struct {
			OK    bool `json:"ok"`
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if code == 0 || json.Unmarshal([]byte(out), &envelope) != nil || envelope.OK || !strings.Contains(envelope.Error.Message, want) {
			t.Errorf("%s: %d %s, want a refusal saying %q", what, code, out, want)
		}
		if lines := strings.Split(strings.TrimSpace(out), "\n"); lines[len(lines)-1] != "}" {
			t.Errorf("%s: the last line is %q; the real connector ends its output with the closing brace", what, lines[len(lines)-1])
		}
	}
	code, out := add("fsk_blog", "http://api:8080")
	refused("unknown environment", code, out, "Rule prepare refused (TARGET_UNKNOWN)")
	code, out = add("fsk_nobody", "http://api:8080")
	refused("unknown key", code, out, "invalid_token")
	w.platform.AddKey("shop", "fsk_plain", "gateway_verification", "metering", "health")
	code, out = add("fsk_plain", "http://api:8080")
	refused("key without the tunnel operation", code, out, "capability_not_granted")

	code, record := add("fsk_shop", "http://api:8080")
	if code != 0 {
		t.Fatalf("rules add: %s", record)
	}
	// The same again answers with the same rule; another target, or
	// another key of the business, is in conflict with it.
	if code, again := add("fsk_shop", "http://api:8080"); code != 0 || len(w.platform.State().Rules) != 1 {
		t.Errorf("adding the same rule again: %d %s", code, again)
	}
	code, out = add("fsk_shop", "http://api:9090")
	refused("another target", code, out, "Rule prepare refused (RULE_CONFLICT)")
	w.platform.AddKey("shop", "fsk_shop_b", fakeplatform.DefaultOperations...)
	code, out = add("fsk_shop_b", "http://api:8080")
	refused("another key of the business", code, out, "Rule prepare refused (RULE_CONFLICT)")

	file := filepath.Join(t.TempDir(), "rule.json")
	if err := os.WriteFile(file, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	remove := func(key string) (int, string) {
		return w.run(context.Background(), map[string]string{"FS_SECRET_KEY": key}, "rules", "remove", "--rule-file", file)
	}
	// Only the key that created a rule removes it.
	code, out = remove("fsk_shop_b")
	refused("removal with another key of the business", code, out, "Rule removal refused (IDENTITY_MISMATCH)")
	if rules := w.platform.State().Rules; len(rules) != 1 {
		t.Fatalf("rules = %+v", rules)
	}
	// Rotating the key removes the rules it created.
	w.platform.RotateKey("fsk_shop", "fsk_shop_2")
	if rules := w.platform.State().Rules; len(rules) != 0 {
		t.Fatalf("rules after the key was rotated = %+v", rules)
	}
	code, out = remove("fsk_shop")
	refused("removal with the rotated key", code, out, "invalid_token")
	code, out = remove("fsk_shop_2")
	refused("removal of a rule that went with its key", code, out, "Rule removal refused (IDENTITY_MISMATCH)")
	if code, out := add("fsk_shop_2", "http://api:8080"); code != 0 || len(w.platform.State().Rules) != 1 {
		t.Errorf("adding again with the new key: %d %s", code, out)
	}
}

// A relay whose environment does not exist yet stays up: its health
// endpoint answers, it is not ready, and it keeps asking.
func TestRelayStaysUpAndNotReadyWhileItsEnvironmentIsMissing(t *testing.T) {
	w := newWorld(t)
	w.platform.AddBusiness("shop", "fsk_shop")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	_ = listener.Close()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		code, _ := w.run(ctx, map[string]string{"FS_SECRET_KEY": "fsk_shop", "FS_BACKEND": "api", "FS_ENVIRONMENT": "pr-9",
			"FS_TUNNEL_TARGET": "http://api:8080", "FS_TUNNEL_HEALTH_PORT": port}, "dev")
		done <- code
	}()
	status := func(path string) int {
		response, err := http.Get("http://127.0.0.1:" + port + path)
		if err != nil {
			return 0
		}
		_ = response.Body.Close()
		return response.StatusCode
	}
	eventually(t, "the health endpoint", func() bool { return status("/healthz") == http.StatusOK })
	// Several refusals later it is still running, and still not ready.
	time.Sleep(300 * time.Millisecond)
	select {
	case code := <-done:
		t.Fatalf("the relay exited with %d because its environment does not exist yet", code)
	default:
	}
	if got := status("/readyz"); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d while not connected, want 503", got)
	}
	w.platform.AddEnvironment("shop", "pr-9")
	eventually(t, "the relay to be ready", func() bool { return status("/readyz") == http.StatusOK })
	stop()
	if code := <-done; code != 0 {
		t.Errorf("exit code %d after a clean stop", code)
	}
}

// Waiting does not mend a key the platform refuses: that ends the relay.
func TestRelayGivesUpOnARefusedKey(t *testing.T) {
	w := newWorld(t)
	w.platform.AddBusiness("shop", "fsk_shop")
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	code, out := w.run(ctx, map[string]string{"FS_SECRET_KEY": "fsk_nobody", "FS_BACKEND": "api", "FS_ENVIRONMENT": "pr-9", "FS_TUNNEL_TARGET": "http://api:8080"}, "dev")
	if code == 0 || ctx.Err() != nil || !strings.Contains(out, "invalid_token") {
		t.Errorf("a relay with a refused key: exit %d, timed out %v: %s", code, ctx.Err() != nil, out)
	}
}

// A connector makes a key, is enrolled for that key once, and its replicas
// then run from a copy of the credential with state of their own.
func TestNetworkConnectorKeyEnrollmentAndReplicas(t *testing.T) {
	w := newWorld(t)
	w.platform.AddNetwork("net_1", "office")
	state := t.TempDir()

	code, public := w.run(context.Background(), map[string]string{"FS_TUNNEL_STATE_DIR": state}, "connect", "--print-machine-key")
	if code != 0 || !strings.Contains(public, "BEGIN PUBLIC KEY") {
		t.Fatalf("print key: %d %s", code, public)
	}
	if _, again := w.run(context.Background(), map[string]string{"FS_TUNNEL_STATE_DIR": state}, "connect", "--print-machine-key"); again != public {
		t.Error("the key must be created once and then kept")
	}
	// Like the real connector, it prints a JSON result; the key is in it.
	var printed struct {
		Data struct {
			MachinePublicKey string `json:"machinePublicKey"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(public), &printed); err != nil || !strings.HasPrefix(printed.Data.MachinePublicKey, "-----BEGIN PUBLIC KEY-----\n") {
		t.Fatalf("print key: not the connector's JSON result: %s", public)
	}
	public = strings.TrimSpace(printed.Data.MachinePublicKey)

	enroll := func(dir, token string) (int, string) {
		ctx, stop := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer stop()
		return w.run(ctx, map[string]string{"FS_TUNNEL_STATE_DIR": dir, "FS_TUNNEL_NETWORK": "office", "FS_ENROLLMENT_TOKEN": token}, "connect")
	}
	// An enrollment made for another key does not work for this one.
	w.platform.AddEnrollment("net_1", "for-another", "someone else's key", time.Minute)
	if code, out := enroll(state, "for-another"); code == 0 {
		t.Errorf("enrolled with an enrollment for another key: %s", out)
	}
	w.platform.AddEnrollment("net_1", "mine", public, time.Minute)
	if code, out := enroll(state, "mine"); code != 0 {
		t.Fatalf("enroll: %d %s", code, out)
	}
	credential := filepath.Join(state, "credential-office.json")
	if _, err := os.Stat(credential); err != nil {
		t.Fatalf("no credential was stored: %v", err)
	}
	// Single use.
	other := t.TempDir()
	_ = os.WriteFile(filepath.Join(other, "machine-key.pem"), mustRead(t, filepath.Join(state, "machine-key.pem")), 0o600)
	if code, _ := enroll(other, "mine"); code == 0 {
		t.Error("an enrollment worked twice")
	}

	// Two replicas, one credential file, separate state directories.
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan int, 2)
	for range 2 {
		dir := t.TempDir()
		go func() {
			code, _ := w.run(ctx, map[string]string{"FS_TUNNEL_STATE_DIR": dir, "FS_TUNNEL_NETWORK": "office", "FS_TUNNEL_CREDENTIAL_FILE": credential}, "connect")
			done <- code
		}()
	}
	eventually(t, "both replicas to be seen", func() bool {
		for _, c := range w.platform.State().Connectors {
			if c.Network == "net_1" && c.Replicas >= 2 {
				return true
			}
		}
		return false
	})
	// A credential the platform stopped accepting ends the replicas with an error.
	w.platform.RevokeConnectors()
	for range 2 {
		select {
		case code := <-done:
			if code == 0 {
				t.Error("a replica with a refused credential must exit with an error")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a replica kept running with a refused credential")
		}
	}
	stop()
}

func mustRead(t *testing.T, path string) []byte {
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

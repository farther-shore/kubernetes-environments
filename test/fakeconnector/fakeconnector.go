// Package fakeconnector is a stand-in for the Farther Shore connector image,
// for tests. It takes the same arguments and environment variables, keeps
// the same files, serves the same health endpoints and prints the same kind
// of output as the real connector, but talks to test/fakeplatform and
// carries no traffic.
//
// What it mirrors is exactly what phase/connection/contract.go relies on.
package fakeconnector

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Options are one run of the connector.
type Options struct {
	// Args start at the subcommand, as the image's entrypoint supplies the rest.
	Args []string
	// Getenv reads an environment variable.
	Getenv func(string) string
	Stdout io.Writer
	Stderr io.Writer
	// ReadFile reads a mounted file. Default os.ReadFile.
	ReadFile func(string) ([]byte, error)
	// Interval between signs of life. Default one second.
	Interval time.Duration
}

type refusal struct{ code string }

func (r *refusal) Error() string { return r.code }

type connector struct {
	Options
	api    string
	client *http.Client
	ready  atomic.Bool
}

// Run runs the connector until it is done or ctx ends, and returns its exit code.
func Run(ctx context.Context, opts Options) int {
	if opts.ReadFile == nil {
		opts.ReadFile = os.ReadFile
	}
	if opts.Interval <= 0 {
		opts.Interval = time.Second
	}
	c := &connector{Options: opts, client: &http.Client{Timeout: 10 * time.Second}}
	c.api = strings.TrimRight(opts.Getenv("FARTHERSHORE_API_URL"), "/")
	args := opts.Args
	var err error
	switch {
	case len(args) >= 1 && args[0] == "dev":
		err = c.relay(ctx)
	case len(args) >= 2 && args[0] == "connect" && args[1] == "--print-machine-key":
		var public string
		if public, err = c.machineKey(); err == nil {
			// Without a terminal the real connector prints a JSON result,
			// over several lines, with the key's line breaks escaped.
			raw, _ := json.MarshalIndent(map[string]any{
				"schema_version": 1, "ok": true, "op": "tunnels.connect",
				"data": map[string]string{"machinePublicKey": public + "\n", "stateDir": c.stateDir()},
			}, "", "  ")
			fmt.Fprintln(opts.Stdout, string(raw))
		}
	case len(args) >= 1 && args[0] == "connect":
		err = c.connect(ctx)
	case len(args) >= 2 && args[0] == "rules" && args[1] == "add":
		err = c.ruleAdd(ctx, flags(args[2:]))
	case len(args) >= 2 && args[0] == "rules" && args[1] == "remove":
		err = c.ruleRemove(ctx, flags(args[2:]))
	default:
		err = fmt.Errorf("unknown command %q", strings.Join(args, " "))
	}
	if err != nil {
		if len(args) >= 1 && args[0] == "rules" {
			// Without a terminal the real connector prints its result as
			// JSON, a failure included: an envelope over several lines, on
			// standard output, whose last line is a lone "}". The reason,
			// with the platform's code in brackets, is in error.message.
			raw, _ := json.MarshalIndent(map[string]any{
				"schema_version": 1, "ok": false, "op": "tunnels.rules." + args[1],
				"error": map[string]any{"code": "INTERNAL_ERROR", "message": err.Error(), "status": 0, "retryable": false},
			}, "", "  ")
			fmt.Fprintln(opts.Stdout, string(raw))
			return 1
		}
		fmt.Fprintln(opts.Stderr, "✗ "+err.Error())
		return 1
	}
	return 0
}

// result prints a successful result the way the real connector does
// without a terminal: a JSON envelope over several lines.
func (c *connector) result(op string, data map[string]any) error {
	raw, err := json.MarshalIndent(map[string]any{"schema_version": 1, "ok": true, "op": op, "data": data}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(c.Stdout, string(raw))
	return err
}

// flags reads "--name value" pairs.
func flags(args []string) map[string]string {
	out := map[string]string{}
	for i := 0; i+1 < len(args); i += 2 {
		out[strings.TrimPrefix(args[i], "--")] = args[i+1]
	}
	return out
}

func (c *connector) post(ctx context.Context, path, key string, body, into any) error {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.api+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return &refusal{"NETWORK_ERROR"}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var problem struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&problem)
		if problem.Error.Code == "" {
			problem.Error.Code = "REQUEST_FAILED"
		}
		return &refusal{problem.Error.Code}
	}
	if into == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(into)
}

func code(err error) string {
	if r, ok := err.(*refusal); ok {
		return r.code
	}
	return "ERROR"
}

// secretKey reads FS_SECRET_KEY, or the file FS_SECRET_KEY_FILE names.
func (c *connector) secretKey() (string, error) {
	if key := c.Getenv("FS_SECRET_KEY"); key != "" {
		return key, nil
	}
	if path := c.Getenv("FS_SECRET_KEY_FILE"); path != "" {
		raw, err := c.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("Secret file %s is not readable", path)
		}
		return strings.TrimPrefix(strings.TrimSpace(string(raw)), "FS_SECRET_KEY="), nil
	}
	return "", fmt.Errorf("FS_SECRET_KEY is not set")
}

// health serves /healthz (running) and /readyz (connected) and stops with ctx.
func (c *connector) health(ctx context.Context) error {
	port := c.Getenv("FS_TUNNEL_HEALTH_PORT")
	if port == "" {
		return nil
	}
	host := c.Getenv("FS_TUNNEL_HEALTH_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"ok":true}`)) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !c.ready.Load() || ctx.Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"ready":false,"missing":"connection"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ready":true}`))
	})
	listener, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return err
	}
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	go func() {
		<-ctx.Done()
		_ = server.Close()
	}()
	return nil
}

func (c *connector) sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// relay is `dev`: one backend of one preview environment, with only the
// business's secret key. Like the real relay run unattended, it serves its
// health endpoints first, not ready, and keeps asking for its first
// connection, waiting a little longer each time (up to a limit), until the
// environment exists. It never exits because the environment is not there
// yet; a key the platform refuses, which waiting cannot mend, ends it at once.
func (c *connector) relay(ctx context.Context) error {
	key, err := c.secretKey()
	if err != nil {
		return err
	}
	backend, environment, target := c.Getenv("FS_BACKEND"), c.Getenv("FS_ENVIRONMENT"), c.Getenv("FS_TUNNEL_TARGET")
	if backend == "" || environment == "" || target == "" {
		return fmt.Errorf("FS_BACKEND, FS_ENVIRONMENT and FS_TUNNEL_TARGET are required")
	}
	switch strings.ToLower(environment) {
	case "production", "prod", "live":
		return fmt.Errorf("a preview relay never serves production")
	}
	if err := c.health(ctx); err != nil {
		return err
	}
	// The last disconnect must still go out after ctx has ended.
	background := context.WithoutCancel(ctx)
	wait := 2 * c.Interval
	for ctx.Err() == nil {
		var grant struct {
			Grant string `json:"grant"`
		}
		err := c.post(ctx, "/v1/runtime/ephemeral-relay/connect-grant", key, map[string]string{
			"backend": backend, "environment": environment, "target": target,
		}, &grant)
		if err != nil {
			switch code(err) {
			case "invalid_token", "capability_not_granted":
				// Waiting does not mend a refused key: like the real
				// relay, give up at once.
				return fmt.Errorf("Preview relay refused (%s). Check the secret key", code(err))
			}
			fmt.Fprintf(c.Stderr, "relay not connected (%s); retrying\n", code(err))
			c.sleep(ctx, wait)
			wait = min(2*wait, 15*c.Interval)
			continue
		}
		wait = 2 * c.Interval
		c.ready.Store(true)
		fmt.Fprintf(c.Stderr, "relay connected: %s@%s -> %s\n", backend, environment, target)
		for c.sleep(ctx, c.Interval) {
			if err := c.post(ctx, "/fake/relay/heartbeat", "", map[string]string{"grant": grant.Grant}, nil); err != nil && code(err) == "RELAY_REPLACED" {
				c.ready.Store(false)
				if c.Getenv("FS_TUNNEL_RECONNECT_WHEN_REPLACED") != "1" {
					return fmt.Errorf("another client took this backend over")
				}
				c.sleep(ctx, 3*c.Interval)
				break
			}
		}
		if ctx.Err() != nil {
			c.ready.Store(false)
			_ = c.post(background, "/fake/relay/disconnect", "", map[string]string{"grant": grant.Grant}, nil)
		}
	}
	return nil
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

type credential struct {
	Version             int    `json:"version"`
	APIURL              string `json:"apiUrl"`
	CredentialID        string `json:"credentialId"`
	HolderToken         string `json:"holderToken"`
	ConnectorCredential string `json:"connectorCredential"`
}

func (c *connector) stateDir() string {
	if dir := c.Getenv("FS_TUNNEL_STATE_DIR"); dir != "" {
		return dir
	}
	return "/var/lib/farthershore"
}

// privateStateDir is what the real connector does before it touches its
// state: create the directory if needed and make it private. Making it
// private fails on a directory this user does not own, such as the root of
// a volume Kubernetes mounted, and the connector then stops.
func (c *connector) privateStateDir() (string, error) {
	dir := c.stateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("EPERM: operation not permitted, chmod '%s'", dir)
	}
	return dir, nil
}

// machineKey returns the public half of the connector's key, creating the
// key in the state directory on first use. The fake's "public key" is
// derived from the private file, so that it only matches that file.
func (c *connector) machineKey() (string, error) {
	dir, err := c.privateStateDir()
	if err != nil {
		return "", err
	}
	file := filepath.Join(dir, "machine-key.pem")
	private, err := os.ReadFile(file)
	if err != nil {
		random := make([]byte, 16)
		_, _ = rand.Read(random)
		private = []byte("fake machine key " + hex.EncodeToString(random) + "\n")
		if err := os.WriteFile(file, private, 0o600); err != nil {
			return "", err
		}
	}
	sum := sha256.Sum256(private)
	return "-----BEGIN PUBLIC KEY-----\n" + hex.EncodeToString(sum[:]) + "\n-----END PUBLIC KEY-----", nil
}

// connect is `connect`: a network connector. A replica reads its credential
// from FS_TUNNEL_CREDENTIAL_FILE. Without one, the first start trades an
// enrollment, made for this connector's key, for a credential and stores it.
func (c *connector) connect(ctx context.Context) error {
	dir, err := c.privateStateDir()
	if err != nil {
		return err
	}
	name := c.Getenv("FS_TUNNEL_NETWORK")
	if name == "" {
		name = "default"
	}
	file := filepath.Join(dir, "credential-"+unsafeName.ReplaceAllString(name, "_")+".json")
	var cred credential
	if path := c.Getenv("FS_TUNNEL_CREDENTIAL_FILE"); path != "" {
		raw, err := c.ReadFile(path)
		if err != nil || json.Unmarshal(raw, &cred) != nil {
			return fmt.Errorf("the credential file cannot be read")
		}
	} else if raw, err := os.ReadFile(file); err == nil {
		if err := json.Unmarshal(raw, &cred); err != nil {
			return fmt.Errorf("the stored credential cannot be read")
		}
	} else {
		token := c.Getenv("FS_ENROLLMENT_TOKEN")
		if path := c.Getenv("FS_ENROLLMENT_TOKEN_FILE"); path != "" {
			raw, err := c.ReadFile(path)
			if err != nil {
				return fmt.Errorf("the enrollment file is not readable")
			}
			token = strings.TrimSpace(string(raw))
		}
		if token == "" {
			return fmt.Errorf("no credential is stored and no enrollment was given")
		}
		if strings.HasPrefix(token, "{") {
			var enrollment struct {
				EnrollmentToken string `json:"enrollmentToken"`
			}
			_ = json.Unmarshal([]byte(token), &enrollment)
			token = enrollment.EnrollmentToken
		}
		public, err := c.machineKey()
		if err != nil {
			return err
		}
		if err := c.post(ctx, "/v1/runtime/network-enrollments/consume", "", map[string]string{"enrollmentToken": token, "machinePublicKey": public}, &cred); err != nil {
			if code(err) == "NETWORK_ERROR" {
				return fmt.Errorf("The platform could not be reached to complete the enrollment.")
			}
			return fmt.Errorf("The enrollment was refused (%s). Enrollments are single-use, expire after a few minutes and work only for the machine key they were created for.", code(err))
		}
		cred.Version, cred.APIURL = 1, c.api
		raw, _ := json.Marshal(cred)
		if err := os.WriteFile(file, append(raw, '\n'), 0o600); err != nil {
			return err
		}
		fmt.Fprintln(c.Stderr, "enrolled; credential stored")
	}
	if err := c.health(ctx); err != nil {
		return err
	}
	replica, _ := os.Hostname()
	replica += fmt.Sprintf("/%d/%p", os.Getpid(), c)
	holder := map[string]string{"credentialId": cred.CredentialID, "credential": cred.HolderToken, "replica": replica}
	for {
		err := c.post(ctx, "/v1/runtime/connectors/renew", "", holder, nil)
		if err == nil {
			err = c.post(ctx, "/v1/runtime/connectors/rules", "", holder, nil)
		}
		switch {
		case err == nil:
			c.ready.Store(true)
		case code(err) == "CREDENTIAL_REVOKED":
			return fmt.Errorf("the platform no longer accepts this connector's credential; enroll it again")
		default:
			c.ready.Store(false)
		}
		if !c.sleep(ctx, c.Interval) {
			return nil
		}
	}
}

// ruleAdd is `rules add`: it prints the rule as the JSON envelope the real
// connector prints when its output is not a terminal.
func (c *connector) ruleAdd(ctx context.Context, f map[string]string) error {
	key, err := c.secretKey()
	if err != nil {
		return err
	}
	for _, name := range []string{"network", "backend", "env", "target"} {
		if f[name] == "" {
			return fmt.Errorf("required option '--%s' not specified", name)
		}
	}
	var prepared struct {
		ID       string         `json:"id"`
		Network  string         `json:"networkId"`
		Target   string         `json:"localTargetUrl"`
		Identity map[string]any `json:"identity"`
		Serving  bool           `json:"serving"`
	}
	err = c.post(ctx, "/v1/runtime/rules/prepare", key, map[string]any{
		"networkId": f["network"], "localTargetUrl": f["target"],
		"target": map[string]string{"backend": f["backend"], "environment": f["env"]},
	}, &prepared)
	if err != nil {
		if code(err) == "capability_not_granted" {
			return fmt.Errorf("Rule prepare refused (capability_not_granted). The secret key lacks the `tunnel` operation. Create one that has it: `farthershore backends keys create <businessIdOrSlug> --backend <backendId> --operations gateway_verification,metering,health,tunnel`.")
		}
		return fmt.Errorf("Rule prepare refused (%s). Verify your secret key, backend, environment, and network capacity.", code(err))
	}
	data := map[string]any{"ruleId": prepared.ID, "networkId": prepared.Network, "localTarget": prepared.Target, "adoptedConnector": false, "serving": prepared.Serving}
	for name, value := range prepared.Identity {
		data[name] = value
	}
	return c.result("tunnels.rules.add", data)
}

// ruleRemove is `rules remove --rule-file`: the file is what ruleAdd printed.
func (c *connector) ruleRemove(ctx context.Context, f map[string]string) error {
	key, err := c.secretKey()
	if err != nil {
		return err
	}
	if f["rule-file"] == "" {
		return fmt.Errorf("Signed out, `networks rules remove` needs --rule-file <path>")
	}
	raw, err := c.ReadFile(f["rule-file"])
	if err != nil {
		return fmt.Errorf("Could not read the rule file.")
	}
	var envelope struct {
		Data map[string]any `json:"data"`
	}
	var record map[string]any
	if json.Unmarshal(raw, &envelope) == nil && envelope.Data != nil {
		record = envelope.Data
	} else if json.Unmarshal(raw, &record) != nil {
		return fmt.Errorf("The rule file is not JSON.")
	}
	id, _ := record["ruleId"].(string)
	network, _ := record["networkId"].(string)
	if id == "" {
		return fmt.Errorf("The rule file does not describe a rule.")
	}
	// The identity is what the record says, and nothing else of it.
	identity := map[string]any{}
	for _, name := range []string{"organizationId", "businessId", "backendId", "environmentId", "environmentVersion"} {
		identity[name] = record[name]
	}
	err = c.post(ctx, "/v1/runtime/rules/remove", key, map[string]any{"networkId": network, "ruleId": id, "identity": identity}, nil)
	if err != nil {
		return fmt.Errorf("Rule removal refused (%s). Verify your secret key and rule ID.", code(err))
	}
	return c.result("tunnels.rules.remove", map[string]any{"ruleId": id, "networkId": network, "removed": true})
}

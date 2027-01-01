// Package fakeplatform is a stand-in for the part of the Farther Shore API
// a connector talks to. It exists for tests: it keeps businesses,
// environments, private networks, enrollments, rules and relay connections
// in memory, enforces who may do what with them, and lets a test read the
// lot back. The fake connector in test/fakeconnector is its only client.
//
// The rule API mirrors the real one exactly, because the operator reads its
// answers: POST /v1/runtime/rules/prepare and /v1/runtime/rules/remove, the
// same statuses (401 for a key that is not accepted, 403 for one without the
// `tunnel` operation, 409 for every refusal), the same refusal codes and the
// same {"error":{"code","message"}} body. A rule belongs to the secret key
// that created it: only that key removes it, and rotating or revoking the
// key removes the rule. There is no "not found" code: removing a rule that
// is already gone is refused with IDENTITY_MISMATCH, like any other request
// whose identity no longer matches.
package fakeplatform

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// alive is how long after its last sign of life a connection still counts.
const alive = 6 * time.Second

// Rule is one registered rule: requests for a backend of an environment go
// to a target through a network.
type Rule struct {
	ID          string `json:"id"`
	Network     string `json:"network"`
	Business    string `json:"business"`
	Backend     string `json:"backend"`
	Environment string `json:"environment"`
	Target      string `json:"target"`
	// KeyID identifies the secret key that created the rule.
	KeyID string `json:"keyId"`
	// Version is the environment's version when the rule was created.
	Version int `json:"version"`
}

// The refusal codes of the rule API. They are the platform's own (the
// connection error codes of its contracts package) and no others.
const (
	CodeTargetRequired       = "TARGET_REQUIRED"
	CodeTargetUnknown        = "TARGET_UNKNOWN"
	CodeEnvironmentInactive  = "ENVIRONMENT_INACTIVE"
	CodeIdentityMismatch     = "IDENTITY_MISMATCH"
	CodeNetworkScopeMismatch = "NETWORK_SCOPE_MISMATCH"
	CodeRuleConflict         = "RULE_CONFLICT"
	// Lower case, as the secret-key check of the real API answers.
	CodeInvalidToken         = "invalid_token"
	CodeCapabilityNotGranted = "capability_not_granted"
)

// DefaultOperations are what a business's default key may do. `tunnel` is
// the one the rule API asks for.
var DefaultOperations = []string{"gateway_verification", "metering", "health", "tunnel"}

type secretKey struct {
	id, business string
	operations   map[string]bool
}

// environment is one environment of a business. Deleting and creating it
// again gives it a new version, which no older rule record matches.
type environment struct {
	version  int
	inactive bool
}

// Relay is one preview relay connection.
type Relay struct {
	Business    string `json:"business"`
	Backend     string `json:"backend"`
	Environment string `json:"environment"`
	Target      string `json:"target"`
	Connected   bool   `json:"connected"`

	grant    string
	lastSeen time.Time
}

// Connector is one enrolled network connector credential.
type Connector struct {
	Network string `json:"network"`
	// Replicas is how many processes are using the credential right now.
	Replicas int `json:"replicas"`

	secret   string
	replicas map[string]time.Time
}

// State is everything the platform knows, for tests to look at.
type State struct {
	Rules      []Rule               `json:"rules"`
	Relays     []Relay              `json:"relays"`
	Connectors map[string]Connector `json:"connectors"`
	// Removed lists the ids of rules that were removed through the rule API.
	Removed []string `json:"removed"`
	// Dropped lists the ids of rules the platform removed by itself: with
	// their key, their environment or their network, or by hand.
	Dropped []string `json:"dropped"`
	// Prepared counts the accepted requests to add a rule, including those
	// that found the rule already there.
	Prepared int `json:"prepared"`
	// Refused counts requests turned down because the key was another business's.
	Refused int `json:"refused"`
}

type enrollment struct {
	network string
	key     string
	used    bool
	expires time.Time
}

// Server is the fake platform. It is an http.Handler.
type Server struct {
	mu           sync.Mutex
	keys         map[string]*secretKey              // secret key -> what it is
	environments map[string]map[string]*environment // business -> environments by name
	versions     int
	networks     map[string]string // network id -> name
	settingUp    map[string]bool   // networks that carry no requests yet
	enrollments  map[string]*enrollment
	connectors   map[string]*Connector
	rules        map[string]*Rule
	relays       map[string]*Relay // business/backend/environment
	removed      []string
	dropped      []string
	prepared     int
	refused      int
	next         int
	mux          *http.ServeMux
}

// New returns an empty platform.
func New() *Server {
	s := &Server{
		keys: map[string]*secretKey{}, environments: map[string]map[string]*environment{}, networks: map[string]string{},
		enrollments: map[string]*enrollment{}, connectors: map[string]*Connector{}, rules: map[string]*Rule{}, relays: map[string]*Relay{},
	}
	s.routes()
	return s
}

// AddBusiness registers a business and its default secret key, which may
// change rules. Its production environment exists from the start.
func (s *Server) AddBusiness(slug, key string) { s.AddKey(slug, key, DefaultOperations...) }

// AddKey registers one more secret key of a business with the operations
// it may use. A key made without naming operations cannot change rules,
// like an extra key on the real platform.
func (s *Server) AddKey(business, key string, operations ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	allowed := map[string]bool{}
	for _, operation := range operations {
		allowed[operation] = true
	}
	s.keys[key] = &secretKey{id: s.id("key"), business: business, operations: allowed}
	s.environmentsOf(business)
}

// RevokeKey makes the platform stop accepting a key. Every rule the key
// created is removed with it.
func (s *Server) RevokeKey(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revoke(key)
}

// RotateKey replaces a key: the old one is revoked, and the rules it
// created are removed, and the new one may do what the old one could.
func (s *Server) RotateKey(old, replacement string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	known := s.keys[old]
	if known == nil {
		return
	}
	s.revoke(old)
	s.keys[replacement] = &secretKey{id: s.id("key"), business: known.business, operations: known.operations}
}

func (s *Server) revoke(key string) {
	known := s.keys[key]
	if known == nil {
		return
	}
	delete(s.keys, key)
	for id, rule := range s.rules {
		if rule.KeyID == known.id {
			s.drop(id)
		}
	}
}

// drop removes a rule the way the platform does by itself.
func (s *Server) drop(id string) {
	if _, ok := s.rules[id]; ok {
		delete(s.rules, id)
		s.dropped = append(s.dropped, id)
	}
}

// RemoveRule removes a rule on the platform's side, as a person signed in
// to the platform can.
func (s *Server) RemoveRule(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop(id)
}

func (s *Server) environmentsOf(business string) map[string]*environment {
	if s.environments[business] == nil {
		s.versions++
		s.environments[business] = map[string]*environment{"production": {version: s.versions}}
	}
	return s.environments[business]
}

// AddEnvironment creates a preview environment of a business.
func (s *Server) AddEnvironment(business, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	environments := s.environmentsOf(business)
	if environments[name] == nil {
		s.versions++
		environments[name] = &environment{version: s.versions}
	}
}

// RemoveEnvironment deletes an environment of a business. Its rules are
// removed with it.
func (s *Server) RemoveEnvironment(business, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.environmentsOf(business), name)
	for id, rule := range s.rules {
		if rule.Business == business && rule.Environment == name {
			s.drop(id)
		}
	}
}

// SetEnvironmentActive says whether an environment takes new rules.
func (s *Server) SetEnvironmentActive(business, name string, active bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if known := s.environmentsOf(business)[name]; known != nil {
		known.inactive = !active
	}
}

// AddNetwork creates a private network.
func (s *Server) AddNetwork(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.networks[id] = name
}

// SetNetworkServing says whether a network is set up: until it is, its rules
// can be registered and carry nothing.
func (s *Server) SetNetworkServing(id string, serving bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settingUp == nil {
		s.settingUp = map[string]bool{}
	}
	s.settingUp[id] = !serving
}

// RemoveNetwork deletes a private network. Its rules are removed with it.
func (s *Server) RemoveNetwork(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.networks, id)
	for ruleID, rule := range s.rules {
		if rule.Network == id {
			s.drop(ruleID)
		}
	}
}

// AddEnrollment issues a single-use enrollment for a network. It works
// only for the connector whose public key it was created for.
func (s *Server) AddEnrollment(network, token, publicKey string, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	s.enrollments[token] = &enrollment{network: network, key: strings.TrimSpace(publicKey), expires: time.Now().Add(ttl)}
}

// RevokeConnectors makes the platform stop accepting every connector
// credential, as it does when none was renewed for too long.
func (s *Server) RevokeConnectors() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, connector := range s.connectors {
		connector.secret = ""
	}
}

// State returns a copy of what the platform knows.
func (s *Server) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	out := State{Connectors: map[string]Connector{}, Removed: append([]string{}, s.removed...), Dropped: append([]string{}, s.dropped...), Prepared: s.prepared, Refused: s.refused, Rules: []Rule{}, Relays: []Relay{}}
	for _, rule := range s.rules {
		out.Rules = append(out.Rules, *rule)
	}
	sort.Slice(out.Rules, func(i, j int) bool { return out.Rules[i].ID < out.Rules[j].ID })
	for _, relay := range s.relays {
		r := *relay
		r.Connected = relay.grant != "" && now.Sub(relay.lastSeen) < alive
		out.Relays = append(out.Relays, r)
	}
	sort.Slice(out.Relays, func(i, j int) bool {
		return out.Relays[i].Business+out.Relays[i].Environment+out.Relays[i].Backend < out.Relays[j].Business+out.Relays[j].Environment+out.Relays[j].Backend
	})
	for id, connector := range s.connectors {
		c := Connector{Network: connector.Network}
		for _, seen := range connector.replicas {
			if now.Sub(seen) < alive {
				c.Replicas++
			}
		}
		out.Connectors[id] = c
	}
	return out
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

type apiError struct {
	status int
	code   string
}

func refuse(status int, code string) *apiError { return &apiError{status, code} }

func (s *Server) id(prefix string) string {
	s.next++
	return fmt.Sprintf("%s_%04d", prefix, s.next)
}

// business returns the business a request's secret key belongs to.
func (s *Server) business(r *http.Request) (string, *apiError) {
	key, problem := s.key(r, "")
	if problem != nil {
		return "", problem
	}
	return key.business, nil
}

// key returns the secret key of a request, which must carry operation
// unless that is "". The answers are the real secret-key check's.
func (s *Server) key(r *http.Request, operation string) (*secretKey, *apiError) {
	known := s.keys[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if known == nil {
		return nil, refuse(http.StatusUnauthorized, CodeInvalidToken)
	}
	if operation != "" && !known.operations[operation] {
		return nil, refuse(http.StatusForbidden, CodeCapabilityNotGranted)
	}
	return known, nil
}

func (s *Server) routes() {
	s.mux = http.NewServeMux()
	// handle decodes the body, runs fn under the lock and writes the answer.
	handle := func(pattern string, fn func(r *http.Request, body map[string]any) (any, *apiError)) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			body := map[string]any{}
			if r.Body != nil {
				_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
			}
			s.mu.Lock()
			answer, problem := fn(r, body)
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if problem != nil {
				w.WriteHeader(problem.status)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": problem.code, "message": "The request could not be authorized."}})
				return
			}
			_ = json.NewEncoder(w).Encode(answer)
		})
	}
	text := func(body map[string]any, key string) string {
		value, _ := body[key].(string)
		return value
	}

	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	s.mux.HandleFunc("GET /_admin/state", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.State())
	})
	admin := func(pattern string, fn func(body map[string]any)) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			body := map[string]any{}
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
			fn(body)
			w.WriteHeader(http.StatusNoContent)
		})
	}
	admin("POST /_admin/businesses", func(b map[string]any) { s.AddBusiness(text(b, "slug"), text(b, "key")) })
	admin("POST /_admin/environments", func(b map[string]any) { s.AddEnvironment(text(b, "business"), text(b, "name")) })
	admin("POST /_admin/networks", func(b map[string]any) { s.AddNetwork(text(b, "id"), text(b, "name")) })
	admin("POST /_admin/revoke-connectors", func(map[string]any) { s.RevokeConnectors() })
	admin("POST /_admin/keys/rotate", func(b map[string]any) { s.RotateKey(text(b, "key"), text(b, "replacement")) })
	admin("POST /_admin/keys/revoke", func(b map[string]any) { s.RevokeKey(text(b, "key")) })
	admin("POST /_admin/rules/remove", func(b map[string]any) { s.RemoveRule(text(b, "id")) })
	admin("POST /_admin/enrollments", func(b map[string]any) {
		seconds, _ := b["ttlSeconds"].(float64)
		s.AddEnrollment(text(b, "network"), text(b, "token"), text(b, "machinePublicKey"), time.Duration(seconds)*time.Second)
	})

	// --- preview relays ---
	handle("POST /v1/runtime/ephemeral-relay/connect-grant", func(r *http.Request, body map[string]any) (any, *apiError) {
		business, problem := s.business(r)
		if problem != nil {
			return nil, problem
		}
		backend, environment := text(body, "backend"), text(body, "environment")
		if s.environments[business][environment] == nil || environment == "production" {
			return nil, refuse(http.StatusNotFound, "EPHEMERAL_ENVIRONMENT_NOT_FOUND")
		}
		grant := s.id("grant")
		// One client per backend and environment: a new one replaces the old.
		s.relays[business+"/"+backend+"/"+environment] = &Relay{
			Business: business, Backend: backend, Environment: environment, Target: text(body, "target"), grant: grant, lastSeen: time.Now(),
		}
		return map[string]any{"grant": grant}, nil
	})
	relayOf := func(grant string) *Relay {
		for _, relay := range s.relays {
			if relay.grant == grant && grant != "" {
				return relay
			}
		}
		return nil
	}
	handle("POST /fake/relay/heartbeat", func(_ *http.Request, body map[string]any) (any, *apiError) {
		relay := relayOf(text(body, "grant"))
		if relay == nil {
			return nil, refuse(http.StatusConflict, "RELAY_REPLACED")
		}
		relay.lastSeen = time.Now()
		return map[string]any{}, nil
	})
	handle("POST /fake/relay/disconnect", func(_ *http.Request, body map[string]any) (any, *apiError) {
		if relay := relayOf(text(body, "grant")); relay != nil {
			relay.grant = ""
		}
		return map[string]any{}, nil
	})

	// --- network connectors ---
	handle("POST /v1/runtime/network-enrollments/consume", func(_ *http.Request, body map[string]any) (any, *apiError) {
		e := s.enrollments[text(body, "enrollmentToken")]
		switch {
		case e == nil:
			return nil, refuse(http.StatusNotFound, "ENROLLMENT_NOT_FOUND")
		case e.used:
			return nil, refuse(http.StatusGone, "ENROLLMENT_USED")
		case time.Now().After(e.expires):
			return nil, refuse(http.StatusGone, "ENROLLMENT_EXPIRED")
		case e.key != strings.TrimSpace(text(body, "machinePublicKey")):
			return nil, refuse(http.StatusForbidden, "MACHINE_KEY_MISMATCH")
		}
		e.used = true
		id, secret := s.id("cred"), s.id("holder")
		s.connectors[id] = &Connector{Network: e.network, secret: secret, replicas: map[string]time.Time{}}
		return map[string]any{
			"credentialId": id, "holderToken": secret, "connectorCredential": "fake",
			"authorityExpiresAt": time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339),
		}, nil
	})
	holder := func(body map[string]any) (*Connector, *apiError) {
		connector := s.connectors[text(body, "credentialId")]
		if connector == nil || connector.secret == "" || connector.secret != text(body, "credential") {
			return nil, refuse(http.StatusUnauthorized, "CREDENTIAL_REVOKED")
		}
		return connector, nil
	}
	handle("POST /v1/runtime/connectors/renew", func(_ *http.Request, body map[string]any) (any, *apiError) {
		connector, problem := holder(body)
		if problem != nil {
			return nil, problem
		}
		// Several replicas may hold one credential; each renews it.
		connector.replicas[text(body, "replica")] = time.Now()
		return map[string]any{"expiresInSeconds": 300, "renewAfterSeconds": 2}, nil
	})
	handle("POST /v1/runtime/connectors/rules", func(_ *http.Request, body map[string]any) (any, *apiError) {
		connector, problem := holder(body)
		if problem != nil {
			return nil, problem
		}
		rules := []Rule{}
		for _, rule := range s.rules {
			if rule.Network == connector.Network {
				rules = append(rules, *rule)
			}
		}
		return map[string]any{"rules": rules}, nil
	})

	// --- rules ---
	// Every refusal of the rule API is a 409 with one of the platform's
	// connection error codes.
	conflict := func(code string) *apiError { return refuse(http.StatusConflict, code) }
	identity := func(rule *Rule) map[string]any {
		return map[string]any{
			"organizationId": "org_fake", "businessId": rule.Business, "backendId": rule.Backend,
			"environmentId": rule.Environment, "environmentVersion": rule.Version,
		}
	}
	handle("POST /v1/runtime/rules/prepare", func(r *http.Request, body map[string]any) (any, *apiError) {
		key, problem := s.key(r, "tunnel")
		if problem != nil {
			return nil, problem
		}
		network, local := text(body, "networkId"), text(body, "localTargetUrl")
		target, _ := body["target"].(map[string]any)
		backend, name := text(target, "backend"), text(target, "environment")
		if network == "" || local == "" || backend == "" || name == "" {
			return nil, refuse(http.StatusBadRequest, CodeTargetRequired)
		}
		// The target is resolved first, within the key's own business.
		found := s.environments[key.business][name]
		switch {
		case found == nil:
			return nil, conflict(CodeTargetUnknown)
		case found.inactive:
			return nil, conflict(CodeEnvironmentInactive)
		}
		if _, ok := s.networks[network]; !ok {
			return nil, conflict(CodeNetworkScopeMismatch)
		}
		var rule *Rule
		for id, existing := range s.rules {
			if existing.Business != key.business || existing.Backend != backend || existing.Environment != name {
				continue
			}
			if existing.Version < found.version {
				s.drop(id) // left by an earlier life of the environment
				continue
			}
			rule = existing
		}
		if rule != nil && (rule.Network != network || rule.Target != local || rule.KeyID != key.id) {
			// One rule per backend and environment: another network, another
			// target or another key's rule is never taken over.
			return nil, conflict(CodeRuleConflict)
		}
		if rule == nil {
			rule = &Rule{ID: s.id("rule"), Network: network, Business: key.business, Backend: backend, Environment: name,
				Target: local, KeyID: key.id, Version: found.version}
			s.rules[rule.ID] = rule
		}
		s.prepared++
		return map[string]any{"id": rule.ID, "networkId": network, "localTargetUrl": rule.Target, "identity": identity(rule),
			"serving": !s.settingUp[network]}, nil
	})
	handle("POST /v1/runtime/rules/remove", func(r *http.Request, body map[string]any) (any, *apiError) {
		key, problem := s.key(r, "tunnel")
		if problem != nil {
			return nil, problem
		}
		id, network := text(body, "ruleId"), text(body, "networkId")
		claimed, _ := body["identity"].(map[string]any)
		if id == "" || network == "" || claimed == nil {
			return nil, refuse(http.StatusBadRequest, CodeTargetRequired)
		}
		// A business removes its own rules and nobody else's.
		if text(claimed, "businessId") != key.business {
			s.refused++
			return nil, conflict(CodeIdentityMismatch)
		}
		if _, ok := s.networks[network]; !ok {
			return nil, conflict(CodeNetworkScopeMismatch)
		}
		version, _ := claimed["environmentVersion"].(float64)
		found := s.environments[key.business][text(claimed, "environmentId")]
		if found == nil || found.version != int(version) {
			return nil, conflict(CodeIdentityMismatch)
		}
		// No live rule with this id, network, identity and creating key:
		// already removed, or another key's. The answer is the same.
		rule := s.rules[id]
		if rule == nil || rule.Network != network || rule.Business != key.business || rule.KeyID != key.id ||
			rule.Backend != text(claimed, "backendId") || rule.Environment != text(claimed, "environmentId") || rule.Version != int(version) {
			return nil, conflict(CodeIdentityMismatch)
		}
		delete(s.rules, rule.ID)
		s.removed = append(s.removed, rule.ID)
		return map[string]any{"ruleId": rule.ID, "removed": true}, nil
	})
}

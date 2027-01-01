// Package phase is the operator's extension seam. A phase is a step that
// runs for every environment after its namespace exists and before its
// workloads are deployed: attaching a private connection, binding a database branch. Phases are compiled in and registered in
// cmd/manager/main.go; the controllers never need to change. See
// docs/phases.md.
package phase

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

// Request is what a phase is asked to work on.
type Request struct {
	// Project the environment belongs to. Nil in Finalize when the project
	// was deleted before its environment.
	Project     *v1alpha1.Project
	Environment *v1alpha1.Environment
	// Namespace the environment owns. It exists during Reconcile.
	Namespace string
	Client    client.Client
	// Config is the project's spec.phases[<phase name>], or empty.
	Config runtime.RawExtension
	// State keeps what the phase must remember about this environment to
	// clean up after itself. It lives on the Environment object, so it is
	// still there when the namespace was deleted behind the operator's back.
	State State
}

// State is a phase's memory about one environment. A phase writes down
// what it is about to create outside the cluster BEFORE creating it, so
// that nothing it made can be forgotten.
type State interface {
	// Load reads what was saved into into. It reports false, and leaves
	// into alone, when nothing was saved.
	Load(into any) (bool, error)
	// Save writes value down durably before it returns. A nil value forgets.
	Save(ctx context.Context, value any) error
}

// Result is what a phase reports back.
type Result struct {
	// Ready lets the environment move on. Until every enabled phase is
	// ready, no workload is deployed.
	Ready bool
	// Message says, in plain words, what the phase is waiting for. It is
	// shown on the environment's PhasesReady condition.
	Message string
	// RequeueAfter asks to be called again after a while. A phase that is
	// ready is called again within five minutes anyway.
	RequeueAfter time.Duration
	// Failed, with Ready false, says the phase gave up rather than is
	// waiting: the commit is reported as failed instead of pending. Message
	// may then span several lines; the first line is the summary, the rest
	// (a log excerpt, say) is shown beneath it on the pull request.
	Failed bool

	// Env are plain environment variables injected into every service.
	Env map[string]string
	// SecretEnvFrom names Secrets in the environment namespace whose keys
	// become environment variables of every service. Their keys also
	// satisfy the services' secretEnv requirements.
	SecretEnvFrom []string
	// URLs maps a service name to the URL it can be reached at from outside.
	URLs map[string]string
	// Unexposed says why a public service has no URL, by service name.
	Unexposed map[string]string
}

// Phase is one extension step. Implementations must be idempotent: Reconcile
// is called on every reconcile of the environment, not once.
type Phase interface {
	// Name identifies the phase; it is also its key in spec.phases.
	Name() string
	// Enabled says whether the phase applies to this environment.
	Enabled(req Request) bool
	// Reconcile brings whatever the phase owns up to date.
	Reconcile(ctx context.Context, req Request) (Result, error)
	// Finalize releases what the phase owns outside the environment's
	// namespace (the namespace itself is deleted afterwards). It is called
	// for every registered phase, in reverse order, whether or not the phase
	// was enabled, until it returns done. It is also called, while the
	// environment lives on, when the phase was on for it and has been
	// turned off: it must then undo what the phase did inside the namespace
	// too. The request's Config may be empty in both cases.
	Finalize(ctx context.Context, req Request) (done bool, err error)
}

// Teardown is what a phase reports while an environment is being deleted.
type Teardown struct {
	// Done: nothing of this phase is left outside the namespace.
	Done bool
	// Message says what the clean-up is waiting for, in plain words.
	Message string
	// Failed, with Done false, says the clean-up cannot go on by itself.
	// The environment stays in Terminating and shows Message until a person
	// acts.
	Failed bool
	// Notes are remarks worth keeping after the environment is gone, such
	// as "gave up waiting for X after 30m". They are recorded on the
	// environment and shown on the pull request before the clean-up goes on.
	Notes []string
	// RequeueAfter asks to be called again after a while when not done.
	RequeueAfter time.Duration
}

// Finalizer is optional. A phase that implements it is asked to Teardown
// instead of Finalize, and can explain what it is waiting for.
type Finalizer interface {
	Teardown(ctx context.Context, req Request) (Teardown, error)
}

// Settler is optional. Settle is called when every service of the environment
// runs with what the last Reconcile gave it, and no pod with anything older
// is left. What Reconcile replaced (a database, a credential) can go then,
// and no sooner: until the new pods are up, the old ones still use it. It is
// called again on later reconciles and must be idempotent.
type Settler interface {
	Settle(ctx context.Context, req Request) error
}

// Registry is an ordered set of phases. Phases reconcile in registration
// order and finalize in reverse.
type Registry struct {
	phases []Phase
}

// Register adds a phase after the ones already registered. It panics on a
// duplicate name, which is a programming error.
func (r *Registry) Register(p Phase) {
	for _, existing := range r.phases {
		if existing.Name() == p.Name() {
			panic(fmt.Sprintf("phase %q is registered twice", p.Name()))
		}
	}
	r.phases = append(r.phases, p)
}

// All returns the phases in registration order.
func (r *Registry) All() []Phase {
	if r == nil {
		return nil
	}
	return append([]Phase(nil), r.phases...)
}

// Default is the registry cmd/manager uses.
var Default = &Registry{}

// Register adds a phase to the Default registry.
func Register(p Phase) { Default.Register(p) }

# Phases

A phase is a step the operator runs for every environment **after the
environment's namespace exists and before any of its services are deployed**.
Use one for anything a service needs to be there first. Two are built in:
[database](database.md) and [connection](connection.md). This page is for writing your own.

Phases are Go code compiled into the operator. Adding one does not touch the
controllers: you implement an interface and register it in
`cmd/manager/main.go`.

## The contract

```go
package phase

type Request struct {
    Project     *v1alpha1.Project     // nil in Finalize if the project was deleted first
    Environment *v1alpha1.Environment
    Namespace   string                // the environment's namespace
    Client      client.Client
    Config      runtime.RawExtension  // the project's spec.phases[<your phase's name>]
    State       State                 // what the phase remembers; use LoadState and SaveState (below)
}

type Result struct {
    Ready        bool
    Message      string
    RequeueAfter time.Duration
    Failed       bool               // gave up, rather than waiting (see below)

    Env           map[string]string  // plain env vars for every service
    SecretEnvFrom []string           // Secrets in the namespace to inject into every service
    URLs          map[string]string  // service name -> outside URL
    Unexposed     map[string]string  // service name -> why a public service has no URL
}

type Phase interface {
    Name() string
    Enabled(req Request) bool
    Reconcile(ctx context.Context, req Request) (Result, error)
    Finalize(ctx context.Context, req Request) (done bool, err error)
}

// Optional: a phase that implements Finalizer is asked to Teardown instead
// of Finalize, and can say what its clean-up is waiting for.
type Finalizer interface {
    Teardown(ctx context.Context, req Request) (Teardown, error)
}

type Teardown struct {
    Done         bool
    Message      string         // what the clean-up is waiting for
    Failed       bool           // it cannot go on by itself; a person must act
    Notes        []string       // remarks to keep on the pull request after the environment is gone
    RequeueAfter time.Duration
}
```

What the operator guarantees:

- **Order.** Phases reconcile in the order they were registered and finalize
  in the reverse order.
- **Gating.** Phases run one after another. The first enabled phase that
  returns `Ready: false` stops the chain: later phases are not called and no
  workload is created or changed. The environment's `PhasesReady` condition
  shows `phase "<name>": <your Message>`, and so does the pull request.
  Services already running from an earlier commit keep running.
- **What you return reaches the services.** `Env` is merged into every
  service's environment (a later phase wins over an earlier one; the stack
  file wins over phases). Each Secret in `SecretEnvFrom` is injected whole
  into every service, and its keys satisfy the services' `secretEnv`
  requirements. `URLs` appear in the environment's status and in the pull
  request comment, and make the `Exposed` condition true for those services.
  A phase that cannot give a public service a URL says why in `Unexposed`: the
  condition shows it, and the services are deployed all the same.
- **Waiting and failing are different.** `Ready: false` means "waiting":
  the commit's `environments/deploy` status is pending. Add `Failed: true`
  when the phase has given up until a person acts (an apply failed, a
  configuration is wrong): the status becomes a failure and the environment
  is `Degraded`. The first line of `Message` is the summary; further lines
  (a log excerpt, commands to run) are shown beneath it on the pull request.
- **Finalize before the namespace goes.** On deletion every registered phase
  is finalized, last to first, each waited for until it returns `done`. Only
  then is the namespace deleted. With `Teardown`, the environment's
  `Terminating` condition and the pull request show your `Message` while the
  clean-up runs; `Failed` keeps the environment until someone acts; `Notes`
  ("gave up waiting for X") stay on the pull request after it is gone.
- **Turning a phase off undoes it.** The operator remembers which phases
  were enabled for an environment (`status.activePhases`). When one stops
  being enabled (its block is taken out of the Project, exposure is set to
  `None`), its `Finalize` is called for the environments that live on, and
  waited for, exactly as on deletion. So `Finalize` must also remove what
  the phase put _inside_ the namespace when that matters while the
  environment lives (a route, a way in through a NetworkPolicy).

- **What a phase replaced goes last.** Pods keep using what they were
  started with until new ones have taken over. A phase that gives the
  services something new and wants to delete the old (a database branch, a
  credential) implements `Settle(ctx, req) error`: it is called once every
  service runs with what the last `Reconcile` returned.

What the operator expects of a phase:

- **Idempotent `Reconcile`.** It is called on every reconcile of the
  environment (at least every five minutes, and on every change), not once.
  Check what exists and converge.
- **Do not block.** If something takes time, start it, return
  `Ready: false` with a `Message` and a `RequeueAfter`, and look again when
  called back. Without `RequeueAfter` you are called again after 15 seconds.
- **Errors are for surprises.** Return an `error` for failures worth retrying
  with backoff (an API call failed). For a state a person must fix (bad
  configuration, a missing prerequisite) return `Ready: false` and say what to
  do in `Message`; it is shown to people who do not know Kubernetes.
- **Idempotent, tolerant `Finalize`.** It is called for _every_ registered
  phase, whether or not it was enabled, possibly many times, and possibly
  with `req.Project == nil` and an empty `req.Config`. Never rely on the
  project still existing, and never rely on the environment's namespace
  still holding what you left there: someone may have deleted it by hand.
  Keep whatever you need to clean up with `SaveState` (below), which writes
  it on the Environment itself, or make it derivable from
  `req.Environment`. Return `true` when there is nothing left to release.
- **Write down what you are about to create, then create it.** If your
  phase creates something outside the cluster, `SaveState` the intent
  first. A crash, or an answer that never arrives, between the two then
  leaves a record to clean up from instead of an orphan nobody knows about.
  The other way round when you clean up: `SaveState` that it is gone before
  you remove whatever proves it (a finished Job, say), or the clean-up may
  run twice.
- **Stay in your lane.** Write to the environment's namespace and to systems
  your phase owns. Do not change the `Environment` or `Project`; the
  controllers own them.
- **Apply, with your own field owner.** Use `phase.Apply(ctx, req.Client, obj,
client.FieldOwner("kubernetes-environments-<name>"))`. The operator's own
  objects use the owner `kubernetes-environments`; a distinct owner lets both
  write to the same object without undoing each other.

## Reading and caching

`req.Client` is the manager's client. It serves `Deployment`, `Service`,
`CronJob`, `Job`, `HorizontalPodAutoscaler`, `PodDisruptionBudget`,
`NetworkPolicy` and `Namespace` from a cache **that only holds objects
labelled `app.kubernetes.io/managed-by=kubernetes-environments`** (so label
what you create: `phase.Labels` does it); `Secret`, `ConfigMap`, `Pod` and
`EndpointSlice` reads go straight to the API server. Reading any other kind
through it starts a cluster-wide watch of that kind. For kinds that may not
be installed (as the gateway phase does for `HTTPRoute`), or that you only
write, prefer `Apply`, `Delete` and `DeleteAllOf`, which never start a watch.

The operator's ClusterRole (`chart/templates/rbac.yaml`) lists exactly what
the built-in code needs. **A phase that touches another kind must add its own
rule there.**

## Configuration

A project configures a phase under `spec.phases`, keyed by the phase's name.
The content is free-form and handed to the phase as raw JSON:

```yaml
spec:
  phases:
    wait-for-configmap:
      name: release-notes
```

The usual `Enabled` is "the project configured me":

```go
func (Phase) Enabled(req phase.Request) bool { return len(req.Config.Raw) > 0 }
```

A phase can also key off typed fields of the project, as the built-in
exposure phase does with `spec.exposure.mode`.

## A complete example

`phase/example` is a whole phase in about fifty lines: it makes an
environment wait for a ConfigMap and hands that ConfigMap's data to every
service. It is not registered in the shipped operator; the integration tests
register it to prove gating, ordering and that results reach the workloads
(`internal/controller/controller_test.go`,
`TestPhasesGateWorkloadsAndFinalizeInReverseOrder`).

```go
func (Phase) Reconcile(ctx context.Context, req phase.Request) (phase.Result, error) {
    var cfg Config
    if err := json.Unmarshal(req.Config.Raw, &cfg); err != nil || cfg.Name == "" {
        return phase.Result{Message: `spec.phases["wait-for-configmap"] needs a "name"`}, nil
    }
    var cm corev1.ConfigMap
    err := req.Client.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: cfg.Name}, &cm)
    if apierrors.IsNotFound(err) {
        return phase.Result{
            Message:      fmt.Sprintf("waiting for ConfigMap %q in namespace %q", cfg.Name, req.Namespace),
            RequeueAfter: 10 * time.Second,
        }, nil
    }
    if err != nil {
        return phase.Result{}, err
    }
    return phase.Result{Ready: true, Env: cm.Data}, nil
}
```

## Helpers

Package `phase` has what the built-in phases share, so that yours need not
write it again:

| Helper                                                   | For                                                                                                                                                                                                                                                     |
| -------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `DecodeConfig`                                           | Reading `req.Config` strictly: an unknown field is an error naming it.                                                                                                                                                                                  |
| `DataFor`, `Render`                                      | Filling `{{.Environment}}`, `{{.PullRequest}}`, ... into settings; a name that does not exist is an error.                                                                                                                                              |
| `Labels`, `Own`                                          | Labels for what you create, and making the Environment its owner so that a change wakes you up.                                                                                                                                                         |
| `SecretData`, `ConfigMapData`, `Digest`                  | Reading Secrets and ConfigMaps (missing is `nil`, not an error) and noticing changes.                                                                                                                                                                   |
| `LoadState`, `SaveState`                                 | Remembering something between calls. It is kept on the Environment (`status.phaseState.<phase>`), outside the namespace, and has been stored when `SaveState` returns. Keep it small and free of secrets: anyone who can read Environments can read it. |
| `SmallResources`, `DNSEgress`                            | Resource requests and limits for helper containers, and the rule that lets a pod ask the cluster's DNS and nothing else on port 53. Every pod you run should have resources.                                                                            |
| `GetJob`, `DeleteJob`, `LastWords`, `Output`, `PodsGone` | Running something in a short-lived pod and reading how it ended.                                                                                                                                                                                        |
| `Locked`, `Egress`, `APIServer`                          | A locked-down security context and outbound rules for pods you run.                                                                                                                                                                                     |

## Registering

```go
// cmd/manager/main.go, in the order they run in
phase.Register(database.New(...))
phase.Register(connection.New(...))
phase.Register(gateway.Phase{})
phase.Register(myphase.New(...))  // yours
```

**Why this order.** Each step may need what the one before produced: the
private connection must not send traffic to an environment whose database
is not there yet, and the outside URL comes last. Clean-up runs the other
way: traffic stops first, then the database branch goes.

`phase.Register` panics on a duplicate name. Tests build their own
`phase.Registry` and pass it in `controller.Config.Phases`, so a phase can be
tested against a local control plane without a cluster; see
`internal/controller/suite_test.go`.

## The built-in phases

[database](database.md) and [connection](connection.md) each have their
own page. Cloud resources your own Terraform or OpenTofu creates need no
phase: see [infrastructure](infrastructure.md).

### `exposure-gateway`

`phase/gateway` is enabled by `spec.exposure.mode: Gateway`. For every
`public: true` web service it applies an `HTTPRoute`
(`gateway.networking.k8s.io/v1`, written as unstructured data so the Gateway
API is not a build or install dependency), removes routes of services that
are no longer public, adds a NetworkPolicy letting the Gateway's namespace
reach those services, and returns their URLs. If the Gateway API is not
installed it reports that as its `Message` instead of failing.

## Known limits

- Phases see the stack as written (`req.Environment.Spec.Stack`), with
  templates not yet filled in. Names, ports, types and `public` are literal
  and safe to use.
- `SecretEnvFrom` Secrets are injected into every service of the environment.
  For per-service secrets, write a Secret named like the service; the
  operator wires the keys the service lists in `secretEnv`.

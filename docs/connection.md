# Private connection (`connection` phase)

Farther Shore sends your customers' requests to your backends. When a backend
runs inside this cluster and has no public address, the **Farther Shore
connector** carries those requests in: it runs next to your services, opens an
outbound connection to Farther Shore, and passes each request on to the right
Service. Nothing in the cluster has to accept connections from outside.

This phase runs the connector for every environment and tells Farther Shore
which Service serves which backend.

```yaml
spec:
  business:
    slug: shop
    secretKeyRef: { name: shop-farthershore } # holds FS_SECRET_KEY
    previewSecretKeyRef: { name: shop-farthershore-previews } # the key previews use
  phases:
    connection:
      backends:
        - { backend: api, service: api } # Farther Shore backend "api" -> stack service "api"
      network:
        name: office
        id: net_8fK2... # from: farthershore networks list
        enrollmentTokenSecretRef: { name: office-enrollment }
```

## Two ways to connect

|               | `relay`                                                                        | `network`                                                                                                                |
| ------------- | ------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------ |
| Default for   | previews                                                                       | production                                                                                                               |
| What runs     | one small connector per mapped backend, **inside the environment's namespace** | **one connector per network and Project namespace**, two replicas, in the operator's `environments-connectors` namespace |
| What it needs | only the secret key named for previews (`previewSecretKeyRef`)                 | the secret key, and one enrollment the first time (see below)                                                            |
| Meant for     | short-lived previews; one client per backend and environment                   | production traffic                                                                                                       |

Set `production.mode` and `previews.mode` to `network`, `relay` or `none` to
change the defaults. `production.mode: relay` is refused: a relay never serves
production.

## Every setting

| Field                              | Meaning                                                                                                                                                                                                                                                                                                                                    |
| ---------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `backends`                         | Required. A list of `{backend, service, port}`: the backend's slug on Farther Shore, the name of a **web** service in the stack file, and the port to connect to. `port` defaults to the service's `port` in the stack file; name another only when the service's containers also listen there (see _A backend on another port_).          |
| `production.mode`, `previews.mode` | `network`, `relay` or `none`. Defaults: `network` for production, `relay` for previews. An environment in `spec.environments` connects the way production does.                                                                                                                                                                            |
| `environmentTemplate`              | What a preview is called on Farther Shore. Default `pr-{{.PullRequest}}`. Values: `.PullRequest`, `.Branch`, `.Environment`, `.Commit`, `.ShortCommit`, `.Project`. Production is always `production` and an environment in `spec.environments` has its name there (`staging`); a preview whose name comes out as one of those is refused. |
| `network.name`                     | Required for network mode. Every environment of the Projects **in one namespace** that names the same network shares one connector. Projects in another namespace get their own (see _Who shares a connector_).                                                                                                                            |
| `network.id`                       | The network's ID. Rules are registered against it. Default: `network.name`.                                                                                                                                                                                                                                                                |
| `network.enrollmentTokenSecretRef` | `{name, key}` of a Secret **in the Project's namespace** holding an enrollment. `key` defaults to `enrollment`. Used once, when the network has no working connector on this cluster.                                                                                                                                                      |

**What a connector runs as is not a Project setting.** The connector image,
the number of replicas of a shared connector and each connector container's
resources are set once for the cluster, by whoever installs the operator
(`connection.image`, `connection.replicas`, `connection.resources` in the
chart's values). A connector holds a credential of the private network, so a
Project cannot swap its image; `image`, `resources` and `network.replicas`
in a Project are refused as unknown fields. The image is one version, never
`latest`: see _The connector image_ below.

The Project must also have `spec.business` (see the README): the connector and
the rule commands use the business's secret key, which the operator copies
from the Project's namespace into each environment as the Secret
`farthershore-business`.

**The key must be allowed to change rules.** A secret key is created for a
set of operations, and registering a rule needs the `tunnel` operation, which
a key created without naming operations does not have. Create the keys the
Project names like this, where you are signed in:

```sh
farthershore backends keys create <business> --backend <backend> \
  --operations gateway_verification,metering,health,tunnel
```

A key without it is refused, and the phase says so: `the business's secret
key may not change a network's rules: it lacks the tunnel operation`.

**Previews use a key of their own.** A preview runs the code of a pull
request, so it is never given production's key. Create a second one that
cannot act for production, with `--for non-production`:

```sh
farthershore backends keys create <business> --backend <backend> \
  --for non-production --operations gateway_verification,metering,health,tunnel
```

Name it in `spec.business.previewSecretKeyRef`; without it a preview's
connection fails with a message that says so (or set `previews.mode: none`).
Without `--for`, a key works for every environment, production included.

## The connector image

Every connector on the cluster, and every short-lived pod that registers or
removes a rule, runs one image: the Farther Shore connector. It is released
together with the chart, for `linux/amd64` and `linux/arm64`. When you set no
`connection.image`, the operator runs
`ghcr.io/farther-shore/connector:<chart appVersion>`, the connector of the
same release as the chart. There is nothing to build and nothing to set.

The image is published at `ghcr.io/farther-shore/connector`. It is built from
Farther Shore's own source, not from the operator's, so there is no build of
it to run here.

**Serving it from your own registry.** Only if you want to, for example when
your cluster may not pull from `ghcr.io`. Copy the released image, both
architectures, under a name in a registry your cluster can pull from:

```sh
docker buildx imagetools create \
  --tag registry.example.com/farthershore-connector:0.1.0 \
  ghcr.io/farther-shore/connector:0.1.0
```

Then set the chart's `connection.image` to that name:

```sh
helm upgrade --install kubernetes-environments oci://ghcr.io/farther-shore/charts/kubernetes-environments \
  --version <version> -n environments-system --reset-then-reuse-values \
  --set connection.image=registry.example.com/farthershore-connector:0.1.0
```

Use a tag that names one build, not `latest`: what runs with a network's
credential should only change when you change this value.

If your registry is private, store a login for it next to the operator and name
it in the chart's `imagePullSecrets`:

```sh
kubectl create secret docker-registry my-registry -n environments-system \
  --docker-server=registry.example.com --docker-username=<user> --docker-password=<token>
helm upgrade kubernetes-environments oci://ghcr.io/farther-shore/charts/kubernetes-environments \
  --version <version> -n environments-system --reset-then-reuse-values \
  --set 'imagePullSecrets[0].name=my-registry'
```

The operator copies it to the connectors' namespace
(`environments-connectors`) and to the environments' namespaces, and pulls the
images of its own pods with it, never those of your services. A Project's
`spec.imagePullSecrets` is for the services only.

When the image cannot be pulled, the phase fails with a message that names
it, and records the same as a warning event on the Environment:

```text
the connector image "ghcr.io/farther-shore/connector:0.1.0" cannot be pulled (ImagePullBackOff). ...
```

## Who shares a connector

A namespace that holds Projects is one tenant (see
[security.md](security.md)). Projects in the **same** namespace that name the
same network share one connector. Projects in **different** namespaces never
do: each namespace gets its own connector for the network, with its own key
and its own enrollment, and

- that connector may connect only to the environments of its own
  namespace's Projects;
- an environment's Services admit only their own namespace's connector.

So one team cannot reach another team's services through a network both
happen to name, and cannot change what the other's connector runs.

**The environment must already exist on Farther Shore.** The operator does not
create it. Until it does, the phase waits and tries again.

## What the operator does

### Relay (previews)

1. Creates a Deployment `connector-<backend>` in the environment's namespace,
   running the connector's `dev` command with:

   | Variable                            | Value                                                         |
   | ----------------------------------- | ------------------------------------------------------------- |
   | `FS_SECRET_KEY`                     | from the Secret `farthershore-business` in the same namespace |
   | `FS_BACKEND`                        | the backend's slug                                            |
   | `FS_ENVIRONMENT`                    | the preview's name on Farther Shore (`pr-12`)                 |
   | `FS_TUNNEL_TARGET`                  | `http://<service>:<port>`                                     |
   | `FS_TUNNEL_RECONNECT_WHEN_REPLACED` | `1`                                                           |

2. Is ready when every connector's readiness check passes, which the connector
   reports once it is connected.
3. When the preview is deleted: removes the Deployments and waits until their
   pods have stopped, so that nothing is cut off mid-request, before the
   namespace is deleted.

### Network (production)

1. **Makes sure the network's shared connector runs** (the first environment
   to need it triggers the steps under _Enrolling_ below). It is a Deployment
   named `connector-<network>-<hash>` in `environments-connectors` with at
   least two replicas, spread over nodes and zones where possible, a disruption budget
   that keeps one running, and roll-outs that never stop a replica before its
   replacement is connected. The hash is of the Project's namespace and the
   network, so two namespaces never end up with the same one.
2. **Admits the connector, and only the connector**, to each mapped Service:
   a NetworkPolicy `allow-connector-<service>` in the environment's namespace.
3. **Registers a rule** per backend: requests for (backend, environment) go to
   `http://<service>.<namespace>.svc.cluster.local:<port>`. This is a
   short-lived pod running the connector's
   `rules add --network <id> --backend <b> --env <e> --target <url> --format json`
   with nothing but the business's secret key. What the operator is about
   to register is written on the Environment itself (`status.phaseState`)
   **before** the pod is created, and what the pod prints is kept there too,
   so the rule can still be removed if the operator restarts in between, or
   if the environment's namespace is deleted by hand.
4. Is ready when every rule is registered, Farther Shore says that requests
   reach it, and the shared connector has a connected replica. A new network
   takes a few seconds to set up; until then the environment waits and says
   so. **It keeps checking.** Nothing tells the operator when
   a rule goes away on Farther Shore, so about every ten minutes it registers
   each rule again, which for a rule that is still there changes nothing and
   answers with the same rule. A rule that went missing is back after that
   check. If Farther Shore refuses, the environment stops being ready and
   the message says why; if Farther Shore merely cannot be reached, the
   environment stays as it is and the check is repeated.
5. When the environment is deleted: removes its rules first
   (`rules remove --rule-file <what rules add printed>`, again with only the
   secret key) and waits for that; then stops counting the environment as a
   user of the network. **When the last user is gone, the shared connector and
   its saved state are removed** and their pods waited for.

**Removing a rule that is already gone.** Farther Shore removes a rule
together with its environment, its backend, its network, or the secret key
that created it. Asked to remove such a rule, it answers that the rule's
identity no longer matches (`IDENTITY_MISMATCH`), which is also its answer
for a rule that exists but was created with another key. The operator tells
the two apart by registering the same rule once more with the key it holds:

- Farther Shore knows no such environment or backend: there is no rule left,
  and the deletion goes on.
- The rule is accepted: the earlier one was gone. The operator removes the
  one it just registered, and the deletion goes on.
- Farther Shore answers that another rule is in the way (`RULE_CONFLICT`): a
  rule exists that this key did not create. The operator leaves it alone,
  and the deletion waits with a message that says how to remove it: with the
  key that created it, or by revoking that key.

A Project only ever registers and removes rules with **its own** business's
key. A network belongs to one business, so two Projects of one namespace
with different businesses each name their own network and get a connector
each; neither can touch the other's rules.

Turning the phase off, or setting a mode to `none`, does for existing
environments what deleting them would: rules removed, connectors stopped,
the way in closed.

Changing `network.name` moves every environment to a connector for the new
network, which needs its own enrollment. The old network's connector is
removed once no environment uses it any more.

### When the secret key changes

A rule belongs to the secret key that created it. Only that key removes it,
and **rotating or revoking the key removes every rule it created.** After
you rotate a key:

1. Put the new key in the Secret the Project names. The operator copies it
   into the environments and, because the key differs from the one each rule
   was registered with, registers every rule again at once.
2. Until then the old key is refused. At its next check the operator reports
   `Farther Shore does not accept the business's secret key: it was revoked
or rotated`, and the environment is not ready: its rules are gone, so
   requests for its backends are not delivered.

Rotate with the new key at hand, and update the Secret straight away.

If the Secret is given a key of **another business**, rules registered for
the first business stay on Farther Shore, and this key cannot remove them.
The operator says so in a warning event on the Environment. Remove them with
the key that created them, or revoke that key.

### A backend on another port

A backend is reached through the Service of its stack service, which has the
service's own `port`. When `backends[].port` names another port, the operator
adds that port to the Service (named `connection-<port>`, target port the
same number) and admits the connector on it, so the rule's target can be
reached. The service's containers must listen there. A backend mapped to a
`worker` or `cron` service, or to a service that is not in the stack file,
has no address at all and is refused as invalid configuration.

## Enrolling a network's connector (once per namespace and network)

A connector proves who it is with a key it creates itself. Farther Shore lets
it join a network when someone who is signed in creates an **enrollment** for
that key. The operator does everything it can and tells you the one thing it
cannot do:

1. The operator has the connector create its key and publishes the **public**
   half in the ConfigMap `connector-<network>-<hash>-key`.
2. The environment's `PhasesReady` condition (and the pull request) then shows
   exactly this, with your names filled in:

   ```text
   network "office": the connector on this cluster needs an enrollment
   1. Save the public key of this cluster's connector:
      kubectl -n environments-connectors get configmap connector-office-<hash>-key -o jsonpath='{.data.machine\.pub}' > machine.pub
   2. Where you are signed in to Farther Shore, create an enrollment for that key:
      farthershore networks enrollments create --network net_8fK2... --machine-public-key machine.pub --ttl 900 --out enrollment.json
   3. Within 15 minutes, put it in the Secret the Project names:
      kubectl -n environments-system create secret generic office-enrollment --from-file=enrollment=enrollment.json --dry-run=client -o yaml | kubectl apply -f -
   ```

3. As soon as the Secret is there, the operator runs the connector once with
   the enrollment. The connector receives a credential; the operator saves it
   and starts the replicas, each reading that credential from a read-only file
   and keeping its own private state directory.

Good to know:

- An enrollment works **once**, **only for the key it was created for**, and
  expires (15 minutes with `--ttl 900`). Create it after the operator has
  published the key, not before. Delete the Secret afterwards if you like; it
  is not read again.
- The public key is not a secret. It is kept beside the private key (as an
  annotation of the state Secret) and the ConfigMap is a copy for you to
  read: delete the ConfigMap and the operator writes it again, with the same
  key, without touching the credential. The private key and the credential stay in
  the Secret `connector-<network>-<hash>-state` in `environments-connectors`,
  which only the operator and the two set-up pods can read. They are never
  copied into an environment, never logged, and never shown in a status,
  event or pull request.
- A second Project **of the same namespace** joining the same network needs
  no enrollment. A Project in another namespace gets a connector of its own
  and enrolls it the same way.

### Enrolling again

A connector that was away comes back by itself, however long that was: a
restart, a node replacement, blocked outbound traffic or a cluster that was
shut down for weeks. Nothing to do.

It must be enrolled again only when its credential was **revoked** (someone ran
`farthershore networks revoke`, or the network was deleted and made again), or
when it had been gone for 30 days while a connector outside this cluster kept
serving the same network. The operator then marks the phase **failed**, records
a warning event on the Environment, and shows:

```text
network "office": the connector's credential is no longer accepted, so it must be enrolled again: it was revoked, or another connector replaced it while this one was gone for 30 days
```

followed by the same three steps. The connector keeps its key, so step 1
gives the same public key as before. Create a new enrollment and put it in
the same Secret; the operator notices that it is a new one and enrolls.

**The rules come back with the connector.** Rules that a revocation stopped
are kept on Farther Shore and serve again as soon as a connector of the
network is enrolled; you do not register them again, and neither does the
operator have to. Its regular check confirms them.

## Messages you may see

| Message                                                                                                                                  | What to do                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| ---------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `the Project has no spec.business: a private connection needs the business's secret key`                                                 | Add `spec.business` to the Project.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `waiting for the business's secret key`                                                                                                  | The Secret named in `spec.business.secretKeyRef` (for a preview: `previewSecretKeyRef`) does not exist in the Project's namespace, or has no `FS_SECRET_KEY`.                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `previews are never given the business's production secret key, and the Project names no key for them: ...`                              | Set `spec.business.previewSecretKeyRef`, or `previews.mode: none`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `invalid configuration: ...`                                                                                                             | The text says which field. Unknown fields are refused, so typos show up here.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `waiting for the connector of backend "api" to connect to environment "pr-12" on Farther Shore; ...`                                     | Relay. Usually the preview environment does not exist on Farther Shore yet, or the backend there does not use a private connection. It keeps trying.                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `waiting for environment "pr-12" to exist on Farther Shore; if it does, check that the business has a backend "api" that serves it`      | Network mode. Create the environment there; the rule is tried again.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `waiting for environment "pr-12" to be active on Farther Shore`                                                                          | The environment exists and is not active yet, or was stopped.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `waiting for the network to finish being set up on Farther Shore`                                                                        | Nothing to do; a new network takes a short while.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `waiting for Farther Shore to build environment "pr-12"; ...`                                                                            | The environment exists and its contract is still being built there. Nothing to do; `farthershore environments list <business>` shows its state.                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `Farther Shore's build of environment "pr-12" failed: ...`                                                                               | The environment has no contract to serve. The text says why. A failure on Farther Shore's side is built again by itself a few times; one in the contract needs a fix pushed to the environment's branch. The rule is tried again either way.                                                                                                                                                                                                                                                                                                                                                          |
| `Farther Shore refused the rule for backend "api" in environment "production" (CODE); ...`                                               | Check that the environment exists, that the backend uses a private connection, and that the key is this business's. It keeps trying.                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `the business's secret key may not change a network's rules: it lacks the tunnel operation. ...`                                         | Create a key with `--operations gateway_verification,metering,health,tunnel` and put it in the Secret the Project names.                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `Farther Shore does not accept the business's secret key: it was revoked or rotated. ...`                                                | Put the current key in the Secret the Project names. See _When the secret key changes_.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `backend "api" in environment "production" already has a rule on Farther Shore that this environment cannot take over: ...`              | Another rule for the same backend and environment exists: on another network, for another target, or created with another key. Give the environment the key that created it. Or remove the rule with that key (`farthershore networks rules list --network <id>`, then `rules remove`), or revoke the key.                                                                                                                                                                                                                                                                                            |
| `Farther Shore refused the rule ... (NETWORK_SCOPE_MISMATCH): the network is not there for this business, or is not serving. ...`        | Check `network.id`, that the network still exists and is within your plan's limit, and that it is not kept to another business.                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `the connector image "..." cannot be pulled (ImagePullBackOff). ...`                                                                     | Check `connection.image`: leave it empty for the released image, or name one the cluster can pull, with `imagePullSecrets` when its registry is private. See _The connector image_.                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `invalid configuration: backend "api": service "jobs" is a worker service, which has no address to connect to; ...`                      | Map the backend to a web service.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `network "office": the connector on this cluster needs an enrollment`                                                                    | Follow the three steps shown.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `network "office": the enrollment was refused: it expired, was already used, or was created for another key; a new enrollment is needed` | Create a new enrollment (steps 1 to 3) and replace the Secret.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `network "office": the connector's credential is no longer accepted, ...`                                                                | See _Enrolling again_.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `waiting for the connector of network "office" to connect to Farther Shore`                                                              | The replicas are starting. If it stays, look at their logs: `kubectl -n environments-connectors logs deploy/connector-office-<hash>`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `waiting for the environment's connectors to stop` (while deleting)                                                                      | Nothing to do; a connector gets 40 seconds to finish requests in flight.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `the rule of backend "api" could not be removed from the network: ...`                                                                   | The text says why. Most often a rule exists that the environment's key did not create: remove it with the command shown, or give the environment the key that created it. The environment waits until the rule is gone. To go on anyway, set the annotation `environments.farthershore.com/skip-connection-cleanup` on the Environment; the rule may then still exist on Farther Shore, and the pull request says so. A rule that is gone already does not block anything, unless its whole network was deleted: Farther Shore then cannot say what became of the rule, and the annotation is needed. |

## What the connector pods may do

- They run as a non-root user with a read-only filesystem and no Linux
  capabilities, and carry no Kubernetes credentials. The two exceptions are the
  set-up pods of a shared connector (key and enrollment), which may write one
  Secret: that connector's state.
- Outbound, they may reach the cluster's DNS, public addresses on port 443,
  and the environments of their own namespace's Projects. A shared connector
  may also reach public addresses on port 7844 (UDP and TCP), where it opens
  its tunnel: a firewall in front of the cluster has to allow both ports. Everything else inside
  the cluster is closed. If your Farther Shore
  traffic must leave through something inside your network, allow it with the
  chart's `networkPolicy.extraEgress`.
- Inbound, they accept nothing except health checks.
- They are kept out of a service mesh (`sidecar.istio.io/inject: "false"`,
  `linkerd.io/inject: disabled`): a job with a mesh's proxy beside it never
  finishes.
- A proxy, your own certificate authority, and the nodes they run on are set
  once for all of them with the chart's `podDefaults`. See
  [locked-down-networks.md](locked-down-networks.md).

## Limits and choices

- The shared connector is keyed by the **Project's namespace and the network
  name**. Two Projects of one namespace naming the same network must mean
  the same network.
- Every connector container has resource requests and limits.
- The business's secret key needs the `tunnel` operation, and a rule lives
  and dies with the key that created it (see _When the secret key changes_).
- The connector image is released with the chart. Set `connection.image`
  only to serve it from your own registry (see _The connector image_).
- Rules need `network.id` when the network's name differs from its ID.
- Short-lived pods with a helper container beside the connector need
  Kubernetes 1.29 or newer.
- The operator does not create networks, environments or backends on Farther
  Shore, and never signs in: it only ever holds a business's secret key.

# Locked down networks

For clusters inside a private network: several connected networks, a firewall
that lists what may leave, an outgoing proxy, your own certificate authority,
a service mesh, a private Git server and registry. This page says what the
operator needs from such a network, which setting covers each case, and what
is not supported yet.

One rule holds throughout. **The stack file comes from a pull request, so it
can never widen what a service reaches, who it runs as or where it runs.**
Everything on this page is set by an administrator: in the chart's values, or
in the Project where you allowed that.

## What connects where

Nothing connects **into** the cluster. Every connection below is opened from
inside.

| From                          | To                                                                    | Port                  | Notes                                                                                                                                                   |
| ----------------------------- | --------------------------------------------------------------------- | --------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------- |
| The operator                  | The Kubernetes API                                                    | 443 or 6443           | Inside the cluster. `networkPolicy.operator.apiServerPorts` if yours differs.                                                                           |
| The operator                  | The Git host: `api.github.com`, or your GitHub Enterprise Server host | 443                   | Only the API. It reads files through the API and downloads no archives, so no second host is needed.                                                    |
| The operator                  | A database provider's API, if you use the `database` phase            | 443                   | `console.neon.tech` or `api.supabase.com` by default; otherwise the `apiURL` of your DatabaseBinding.                                                   |
| Every connector               | The Farther Shore API, `core.farthershore.com`                        | 443                   | HTTPS.                                                                                                                                                  |
| A preview's connector         | Farther Shore's relay                                                 | 443                   | One long-lived WebSocket over HTTPS. Ask support for the hostname to allow.                                                                             |
| Production's shared connector | Farther Shore's tunnel entry points                                   | 7844, **UDP and TCP** | See the requirement below. Ask support for the hostnames and address ranges to allow.                                                                   |
| The cluster's nodes           | The image registry, or your mirror of it                              | 443                   | `ghcr.io` for the operator and the connector; your own registry for your services. See [Private Git and registries](#private-git-and-registries).       |
| Your services                 | Whatever you allow                                                    |                       | Public addresses by default (`networkPolicy.allowInternetEgress`). Nothing private until you say so: see [Private destinations](#private-destinations). |

**Requirement for production.** The shared connector's tunnel on port 7844
is not HTTP. It cannot go through an HTTP proxy, and it does not work
through a firewall that opens TLS connections to inspect them. The cluster
needs a direct way out on 7844, UDP and TCP, for the connectors' namespace
(`environments-connectors`). There is no setting that changes this.

**Previews need only 443.** A cluster that runs previews and no production
(see [Many clusters](#many-clusters-and-many-previews)) never opens 7844.

To see what a cluster actually asks for, read the rules the operator wrote:

```sh
kubectl get networkpolicy -A -l app.kubernetes.io/managed-by=kubernetes-environments
```

## Private destinations

A service can talk to the other services of its environment, ask the
cluster's DNS, and reach public addresses. Private addresses are closed: a
database in a connected network, a private endpoint of your cloud, an
outgoing proxy, another namespace of the cluster. Open the ones your services
need.

**For every environment**, in the chart's values:

```yaml
networkPolicy:
  environments:
    extraEgress:
      - { cidr: 10.40.0.10/32, ports: [3128] } # the outgoing proxy
      - { cidr: 10.50.0.0/24, ports: [443] } # private endpoints of your cloud
      - { namespace: kafka, ports: [9092] } # a namespace of this cluster
```

**For some environments of one Project**, in the Project. This is where
production's database belongs, because a preview runs the code of a pull
request and should not reach it:

```yaml
spec:
  egress:
    - cidr: 10.20.4.7/32 # production's database, in a connected network
      ports: [5432]
      # no "environments": production only
    - cidr: 10.30.4.7/32 # the test database
      ports: [5432]
      environments: [staging, preview]
```

Each entry names an address range (`cidr`) or a namespace of the cluster,
never both, and optionally ports. The ports are TCP. Without `ports`, every
port is open. `environments` works as it does for secrets: `production`,
`preview`, or a name from `spec.environments`; without it, production only.

A Project's `egress` is followed only when the chart has
`trustedProjects: true`. It is off by default, because whoever may create a
Project could otherwise open the way to anything in your network, such as
the address your cloud hands node credentials out on (`169.254.169.254`).
Turn it on where only administrators create Projects. While it is off, a
Project that sets `egress` is not followed at all and its `Synced` condition
says why.

An entry opens the way in the cluster's network rules only. The connected
network, its routes and its firewall are yours.

## Proxy and private certificate authorities

Three kinds of pods make outgoing connections, and each is set separately.

**The operator.** It honours the usual proxy variables. Give them to it with
`extraEnv`, mount your certificates with `extraVolumes` and
`extraVolumeMounts`, and let it reach the proxy:

```yaml
extraEnv:
  - { name: HTTPS_PROXY, value: "http://proxy.internal:3128" }
  # The Kubernetes API must not go through the proxy. Name the cluster's
  # service range here: the operator reaches the API by its address.
  - { name: NO_PROXY, value: "10.96.0.0/12,.svc,.cluster.local" }
  # A folder of certificates to trust besides the public ones.
  - { name: SSL_CERT_DIR, value: /etc/company-ca }
extraVolumes:
  - { name: company-ca, configMap: { name: company-ca } }
extraVolumeMounts:
  - { name: company-ca, mountPath: /etc/company-ca, readOnly: true }
networkPolicy:
  operator:
    extraEgress:
      - { cidr: 10.40.0.10/32, ports: [3128] }
```

Create the ConfigMap `company-ca` in the release namespace, with your
certificates as `.crt` files in PEM form. `podLabels` adds labels to the
operator's pod if your network rules select by label.

The operator refuses to send a token to a private address
(`apiURLs.allowedHosts` lists the exceptions). Through a proxy it cannot see
which address a name leads to, so that check then rests on the proxy: let it
reach only what the operator needs.

**The pods the operator runs**: connectors and the short jobs beside them.
They get one set of defaults:

```yaml
podDefaults:
  env:
    - { name: NODE_EXTRA_CA_CERTS, value: /etc/company-ca/ca.crt }
  volumes:
    - { name: company-ca, configMap: { name: company-ca } }
  volumeMounts:
    - { name: company-ca, mountPath: /etc/company-ca, readOnly: true }
  nodeSelector: { pool: platform }
  tolerations: [{ key: dedicated, operator: Exists }]
  priorityClassName: platform
  annotations: {}
  labels: {}
```

The ConfigMap or Secret a volume names is created once, in the release
namespace. The operator copies it to wherever such a pod runs and keeps the
copy up to date. A default never replaces what the operator sets itself on
these pods.

The connectors trust the certificates in `NODE_EXTRA_CA_CERTS` in addition to
the public ones, which is what a firewall that inspects port 443 needs.
Whether a connector's own connections go through an HTTP proxy when
`HTTPS_PROXY` is set has not been tested. Until it has, let the connectors'
namespace and the preview namespaces reach the Farther Shore hosts in the
table directly on 443, or ask support before you rely on a proxy there. If
your connections to Farther Shore leave through an address inside your
network, open it for these pods with `networkPolicy.extraEgress`.

**Your services.** The operator sets nothing on them. Put proxy variables
under `env` in the stack file, ship your certificates in the image, and open
the proxy's address under [Private destinations](#private-destinations).

## Network rules on each platform

The operator writes standard Kubernetes NetworkPolicies. Whether they do
anything depends on the cluster.

| Platform                 | What to check                                                                                                                                                                                                                                                                                                       |
| ------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Google Kubernetes Engine | Create the cluster with Dataplane V2 (`--enable-dataplane-v2`), or with network policy enforcement turned on. The DNS cache on each node is allowed without a setting.                                                                                                                                              |
| Amazon EKS               | The VPC CNI enforces policies only when its network policy agent is on (`enableNetworkPolicy` in the add-on's configuration). Without it, or without another plugin that enforces them, nothing is isolated.                                                                                                        |
| Azure Kubernetes Service | Enforced only when the cluster was created with a network policy engine. A cluster without one isolates nothing.                                                                                                                                                                                                    |
| OpenShift                | DNS runs elsewhere and on another port: set `networkPolicy.dns.namespace=openshift-dns`, `networkPolicy.dns.podLabels` to `dns.operator.openshift.io/daemonset-dns: default`, and `networkPolicy.dns.port=5353`. See also [Admission and access rules](#admission-and-access-rules).                                |
| A DNS cache on each node | Allowed without a setting when it runs as pods labelled `k8s-app: node-local-dns`. If yours answers on an address that no pod label describes, set `networkPolicy.dns.anyDestination=true`.                                                                                                                         |
| Cilium                   | An address range in a rule does not match the cluster's own nodes or, on many installations, the Kubernetes API. The two set-up jobs of a shared connector reach the API by its address, so they can be blocked. If enrolling hangs, allow node addresses in CIDR rules (Cilium's `policy-cidr-match-mode: nodes`). |

Check these after installing, from a throwaway preview: a service should
reach a public address and one of its own environment's services, and should
not reach a service of another environment.

**Pods or services with public addresses.** "Private" here means the
standard private ranges (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16,
100.64.0.0/10) and the link-local range. A cluster that gives its pods or
services addresses outside these looks public to the rules: with
`networkPolicy.allowInternetEgress` on, environments could reach each other
and anything else in that range. On such a cluster turn
`allowInternetEgress` off and list what services may reach, or add a policy
of your own that closes your ranges.

## Service mesh

The pods the operator runs (connectors and their jobs) are kept **out of the
mesh**. They carry `sidecar.istio.io/inject: "false"` and
`linkerd.io/inject: disabled`. A job with a mesh's proxy beside it never
finishes, and a connector must open its own connections. `podDefaults` can
change these labels and annotations if your mesh needs others.

Environment namespaces are not in a mesh unless you put them there, with
`namespaces.labels` or a Project's `spec.namespace`. Running your services in
the mesh is **not a tested setup**. If you try it, the hop from the connector
to your service is where it shows:

- The connector calls your service in plain HTTP from outside the mesh. A
  mesh that accepts only its own encrypted traffic refuses that. Let the
  mapped service's port accept plain traffic too (Istio: `PERMISSIVE` for
  that port).
- The proxies beside your services must reach the mesh's control plane,
  which the environment's network rules close. Open it, for example
  `networkPolicy.environments.extraEgress: [{ namespace: istio-system, ports: [15012] }]`.
- The environment's network rules still decide what a service may reach. The
  mesh's own rules come on top; they do not replace them.

## Private Git and registries

**Git.** GitHub and GitHub Enterprise Server are supported. For a server
inside your network, name its API in the Project and allow it:

```yaml
# Project
spec:
  repository:
    apiURL: https://github.internal.example.com/api/v3
```

```yaml
# chart values
apiURLs:
  allowedHosts: [github.internal.example.com]
```

If its certificate comes from your own authority, see
[Proxy and private certificate authorities](#proxy-and-private-certificate-authorities).
The operator signs in with a token. GitLab, Bitbucket and other Git hosts are
not supported, and neither is signing in as a GitHub App.

**Images of your services.** Either:

- a registry login per environment: `spec.imagePullSecrets` in the Project
  (see _Private images_ in the README), or
- the nodes pull with their own identity, as most clouds allow for their own
  registry. Then there is nothing to set here.

A login that expires after a few hours, as some cloud registries hand out,
needs something of yours that renews the Secret next to the Project. The
operator copies a changed Secret on; it does not renew it.

**Images of the operator and the connector.** Both are released at
`ghcr.io/farther-shore`. If the cluster may not pull from there, copy both
to your registry and name them: `image.repository` and `image.tag` for the
operator, `connection.image` for the connector
([connection.md](connection.md#the-connector-image) has the commands). The
chart's `imagePullSecrets` holds the login for both.

## Cloud identity and scheduling for each service

**Not supported yet.** Today every service of a stack runs the same way, and
none of it can be changed:

- under the namespace's default service account, with no Kubernetes
  credentials mounted, so a service cannot be given a cloud identity (IAM
  roles for service accounts, workload identity);
- on any node: no node selector, no tolerations, no affinity, no priority
  class;
- as one container with one port.

These are fixed because the stack file comes from a pull request: a setting
there that picks an identity or a node pool would let a pull request pick
production's.

What works today:

- **Access to cloud resources**: hand the service a key or a connection
  string as a secret value (`secretEnv`), from a Secret your infrastructure
  code writes. See [infrastructure.md](infrastructure.md).
- **Node pools**: a default for a whole namespace can be set by an
  annotation on it, where the cluster has that turned on (the
  `PodNodeSelector` admission plugin, or OpenShift's
  `openshift.io/node-selector`). Set the annotation with `namespaces.annotations`.

## Admission and access rules

**Why the operator's access is cluster-wide.** It creates a namespace for
every environment, and a namespace that does not exist yet cannot be named in
a narrower rule. Its ClusterRole lists only the kinds it manages:

| It may                                                                     | Because                                                                                                                |
| -------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------- |
| Read Projects and DatabaseBindings; write their status                     | They are its instructions.                                                                                             |
| Create, change and delete Environments                                     | One for each environment it runs.                                                                                      |
| Create, label and delete namespaces                                        | One for each environment.                                                                                              |
| Read and write Secrets                                                     | It reads tokens and keys next to the Project, and copies the shared secrets and logins into each environment.          |
| Manage Services, Deployments, CronJobs, autoscalers and disruption budgets | Your services.                                                                                                         |
| Manage NetworkPolicies and ResourceQuotas                                  | The isolation and the quota of each environment.                                                                       |
| Create and delete HTTPRoutes                                               | Public services, when a Project uses a Gateway.                                                                        |
| Manage Jobs; read pods and their logs                                      | The short jobs of a connection, and their last lines on the pull request.                                              |
| Read and write ConfigMaps                                                  | What a phase remembers between runs.                                                                                   |
| Create service accounts, Roles and RoleBindings                            | The set-up jobs of a shared connector may each write one named Secret. The operator can grant only what it has itself. |
| Read EndpointSlices                                                        | To find the Kubernetes API's address for those jobs.                                                                   |
| Use Leases in the connectors' namespace                                    | One operator at a time sets up a shared connector.                                                                     |
| Write events                                                               | Warnings on an Environment.                                                                                            |

It cannot read or change nodes, cluster roles, admission settings or custom
resources of other tools. Narrowing it to chosen namespaces is not possible
today.

**Installing the definitions separately.** If the people who may install
cluster-wide definitions are not the people who install applications:

```sh
helm show crds oci://ghcr.io/farther-shore/charts/kubernetes-environments --version <version> \
  | kubectl apply --server-side -f -
helm install kubernetes-environments oci://ghcr.io/farther-shore/charts/kubernetes-environments \
  --version <version> -n environments-system --create-namespace --skip-crds --values <your values>
```

The chart still creates one ClusterRole, its binding and, unless you turn
`admissionPolicy.enabled` off, one admission rule that lets only the
operator create Environments.

**Kubernetes 1.30 is the minimum**, for that admission rule.

**Pod security.** The operator labels each environment's namespace with the
_baseline_ level, and the connectors' namespace with _restricted_. Your
services therefore cannot run privileged, use the host's network or mount
the host's files. A cluster that enforces _restricted_ everywhere, with its
own admission rules, will refuse services whose image runs as root: the
operator does not force a user on them.

**OpenShift.** Not tested. The operator's pod and the pods it runs ask for a
fixed non-root user (65532), which OpenShift's default rules for pods refuse.
Their service accounts need a rule that allows any non-root user
(`nonroot-v2`).

**Labels on namespaces.** Policy engines and cost reports often select by
label:

```yaml
namespaces:
  labels: { cost-centre: previews }
  annotations: {}
```

A Project adds its own with `spec.namespace` (`labels`, `annotations`) when
`trustedProjects` is on. The operator's own labels cannot be replaced, the
pod security level among them. Labels that something else adds to a
namespace afterwards are left alone, and one you remove from the settings
stays on the namespaces that already have it.

## Many clusters and many previews

**Previews in one cluster, production in another.** Give each cluster a
Project for the same repository. In the previews' cluster:

```yaml
metadata:
  name: shop-previews # a different name in each cluster
spec:
  production:
    enabled: false
```

That cluster then runs no production, and tells pull requests nothing about
what they would change in one. In production's cluster, set
`previews.enabled: false`. Turning `production.enabled` off later does not
delete a production that already runs: delete that Environment yourself.

Use **a different Project name in each cluster**. The comment on a pull
request belongs to a Project by its namespace and name, so two clusters with
the same name would overwrite each other's comment. Commit statuses have the
same names in every cluster (`environments/deploy`, `environments/promotion`).
With previews in one and production in the other they do not meet, because
only the previews' cluster reports on pull requests. Two clusters that both
run previews of one repository would overwrite each other's statuses; that is
not supported.

**A limit on previews.** `spec.previews.max` caps how many previews a
Project runs at once:

```yaml
spec:
  previews:
    max: 20
```

The rule is first come, first served. A preview that exists keeps its place
until its pull request is closed or it is removed for another reason. A pull
request that finds every place taken gets a comment saying so and a pending
`environments/deploy` status, and waits. When a place comes free it goes to
the waiting pull request with the lowest number. Lowering the limit removes
nothing. `previews.ttlAfterLastCommit` frees the places of pull requests
nobody works on.

**Connectors.** A shared connector's replicas are spread over nodes and
zones where the cluster has room; when it has not, they still run.

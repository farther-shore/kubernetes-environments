# Security: who is trusted with what

Read this before you let anyone you do not fully trust open pull requests
against a repository the operator follows, and before several teams share
one cluster.

## The short version

- **A preview environment runs the code of a pull request.** Whatever you
  give previews (secrets, a database, cloud credentials) you give to whoever
  can get a pull request deployed.
- **Production's secrets do not reach previews unless you say so**: one by
  one, or all at once with `previews.reference: production`.
- **A namespace that holds Projects is one tenant.** Projects in the same
  namespace trust each other. Projects in different namespaces are kept apart.
- **Only the operator creates Environments.** People create Projects.

## Whose pull requests get an environment

`spec.previews.authors` decides:

| Value                     | Who gets a preview without anyone approving                                                                         |
| ------------------------- | ------------------------------------------------------------------------------------------------------------------- |
| `collaborators` (default) | Pull requests whose author GitHub calls an owner, a member of the organisation or a collaborator of the repository. |
| `anyone`                  | Every pull request. Use it only for repositories where every possible author is trusted.                            |

A pull request from anyone else gets **no environment**. The operator
comments on it, saying that a maintainer has to add a label (by default
`safe-to-preview`; `spec.previews.approvalLabel` changes it, and
`requireLabel` is used when you set that and no `approvalLabel`).

**An approval covers one commit.** When a maintainer adds the label, the
operator records the commit it was added for and deploys that commit. If the
author then pushes again, the environment **stays on the approved commit**
and the pull request says that the new commit is waiting. To approve the new
commit, a maintainer removes the label and adds it again. The label being
there already when a commit appears approves nothing.

What this cannot do: the label lives on the Git host, which does not tie it
to a commit. The operator looks every poll interval (10 seconds by default).
Read the code as it is when you add the label; if the author pushes in the
seconds between your reading and your labelling, the comment on the pull
request names the commit that was approved, and it is the one to check.

GitHub's word "member" means the whole organisation, including people who may
only read this repository. If some of them should not have their code run in
your cluster, set `requireLabel` as well: then no pull request gets a preview
before someone who may label has labelled it. That label is not tied to one
commit for collaborators: later pushes are deployed too.

**Bots** (Dependabot, Renovate, coding agents) are treated like anyone else
who needs an approval, whatever `authors` says. `previews.bots: true` gives
their pull requests a preview by themselves: what a bot proposes, such as a
new version of a dependency, then runs in your cluster before anyone has read
it. A bot's pull request from a fork needs the approval even then, unless
`authors` is `anyone`.

**Forks** are off by default (`previews.allowForks: false`): their pull
requests get nothing. With `allowForks: true` a fork's pull request is
treated like any outsider's (it needs the approval above unless `authors` is
`anyone`), and in addition it **takes nothing from the reference
environment** (`previews.reference`).

The operator's report on the pull request is the comment written by the
account whose token it uses. Someone can imitate it in a comment of their
own; the operator ignores such comments, and so should you: look at who wrote
it.

On GitHub, adding a label needs the _triage_ role or more on the repository.
Whoever has it can approve, so give that role only to people you would let
deploy a preview. An automation that adds labels by itself must never add the
approval label.

## What a preview receives

| Thing                                                               | Does a preview get it?                                                                                                                                                                                                    |
| ------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| A shared secret from `spec.secrets`                                 | Only if the entry says `environments: [production, preview]` (or just `preview`). Or if its reference environment (`previews.reference`) gets it, unless the pull request is from a fork. The default is production only. |
| The business's secret key                                           | Never production's. A preview gets the key you name in `spec.business.previewSecretKeyRef`, or none. Without one, the connection phase tells you what to set instead of using production's key.                           |
| A value a person put into the reference environment                 | Only with `previews.reference`, only a key that a service of the preview lists in `secretEnv`, never `FS_SECRET_KEY`, and never in a fork's preview.                                                                      |
| Logins for private images (`spec.imagePullSecrets`)                 | Only if the entry lists `preview` or the reference environment. The code cannot read the login, but a pull request's stack file can then run any image it may pull.                                                       |
| The operator's own registry logins (the chart's `imagePullSecrets`) | Not to the services: no pod of theirs is pulled with it, and a stack file cannot ask for it. A copy is in the environment's namespace when a connector needs it there.                                                    |
| A database                                                          | Its own branch or database, depending on the binding (below).                                                                                                                                                             |
| Database provider tokens, the credential of a shared connector      | Never. They stay with the operator.                                                                                                                                                                                       |
| The repository token                                                | Never. It stays with the operator, next to the Project.                                                                                                                                                                   |

Two consequences worth saying out loud:

1. **A database branch is a copy.** Depending on the provider, a preview
   branch may contain a copy of production data. A Neon branch starts as a
   copy of its parent branch, data included. Code from a pull request can
   read all of it. Branch previews from a parent that holds no real customer
   data (`previews.parent` of the DatabaseBinding), or accept that preview authors can read
   production data.
2. **Everything a service can read, the pull request can read.** A stack
   file comes from the pull request too: it can add a service that lists any
   `secretEnv` name. Scoping by `secretEnv` keeps honest services tidy; it
   does not keep a secret from a pull request that previews can have. That
   goes for a **reference environment** as well: with `previews.reference:
staging`, whoever can get a pull request deployed can read every value
   staging has for its services. Keep test values there. Forks take nothing.

A stack file cannot reach the operator's own Secrets. Services may not be
named like one (`connector`, anything beginning with
`connection-`, `connector-`, `image-pull-` or `reference-`, and the name of the business key's Secret are
refused with a message), and a Secret the operator or a phase wrote, under
whatever name, is never used as "the Secret named like the service".

**An environment you list in `spec.environments`**, such as staging, runs the
code of its branch, so of whoever may push there. It is treated like a
preview in this table: it gets a shared secret or login only if the entry
names it, the key of previews, and never
anything that is production's.

## Tenants: one namespace, one organisation

A **namespace that holds Projects is one tenant**.

- Projects in the **same namespace** trust each other. They are assumed to
  belong to one organisation. They can name the same Secrets, and when they
  name the same private network they share one connector.
- Projects in **different namespaces** are kept apart. Two namespaces
  that name the same private network get a connector each, enrolled
  separately; a connector can reach only the environments of its own
  namespace's Projects, and only that connector is let in to them.
- A Project's Secrets are read only from the Project's own namespace.
- Connectors of all tenants run side by side in the operator's own
  namespace. The operator changes, uses and removes only those that carry
  the tenant's own label.

So: give each team (or each customer, if you host for others) its own
namespace for Projects and Secrets, and use Kubernetes access rules (RBAC) to
say who may create Projects in it. Whoever can create a Project in a
namespace can use every Secret of that namespace through it.

Two settings of a Project reach past its own environments, so they are off
until the chart says `trustedProjects: true`: `spec.egress`, which opens
private addresses and other namespaces to the Project's services, and
`spec.namespace`, which labels and annotates the environments' namespaces
(a label can put a namespace into a service mesh or under another team's
rules). Turn it on only where everyone who may create a Project is trusted
with the whole network. While it is off, a Project that sets either is not
followed and says why. The operator's own labels, the pod security level
among them, cannot be replaced either way. The stack file can set neither.

What tenants do share is the cluster itself: nodes, the network plugin, the
operator. The operator does not protect against a container escape or a
noisy neighbour. For tenants that distrust each other at that level, use
separate clusters.

They also share the **hostnames of a Gateway** they may all attach to. A
Project chooses its own hostname templates, and when two routes ask for the
same hostname the Gateway gives it to the older one. The operator cannot say
whose a hostname is. So give each tenant a listener of its own, with its own
`hostname` and with `allowedRoutes.namespaces` selecting the label
`environments.farthershore.com/project-namespace: <the tenant's namespace>`,
which the operator puts on every environment's namespace. The README has an
example (_The Gateway_).

## Environments are the operator's

An `Environment` says which Project it belongs to, and the operator copies
that Project's secrets into the environment's namespace. If anyone could
create an Environment by hand, they could name someone else's Project and
receive its secrets.

The chart therefore installs an **admission policy** (on by default,
`admissionPolicy.enabled`): only the operator may create Environments or
change their `spec`. Everyone else may still:

- delete an Environment (if Kubernetes access rules let them);
- set annotations, such as `environments.farthershore.com/suspend`.

In addition, the fields that say what an Environment belongs to
(`projectRef`, `kind`, `name`, `pullRequest`, `fork`) can never be changed after it
is created, by anyone.

If you turn the policy off (it needs Kubernetes 1.30), treat permission to
create or update Environments as permission to read every Project's secrets,
and give it to nobody.

**Namespaces.** An environment's namespace receives secrets, so the operator
uses only the one it created itself. It records that namespace's unique ID
on the Environment. A namespace somebody else made under the same name, with
whatever labels, is neither used nor deleted.

### After restoring a cluster

A restored namespace has a new ID, even when everything in it is the same. So
after a restore from a backup, environments report `namespace "shop-production"
already exists and is not the one on record for this environment`. What runs
in them keeps running; the operator only stops updating it. **Do not delete
the namespace**, and least of all production's.

First check that the namespace is what you restored, and not one that
somebody else made. If you are not sure, stop here:

```sh
kubectl get namespace shop-production --show-labels
kubectl get all -n shop-production
```

Then hand it back to the operator, by writing its ID down as the one on
record. This puts the project's secrets into that namespace, so it takes an
administrator (permission to change `environments/status`):

```sh
kubectl patch environment shop-production --subresource=status --type=merge \
  -p "{\"status\":{\"namespaceUID\":\"$(kubectl get namespace shop-production -o jsonpath='{.metadata.uid}')\"}}"
```

**An Environment that is being deleted** waits for the same reason when it
still has something to clean up outside the cluster. Handing the namespace
back lets the deletion go on, and **deletes that namespace** with it. If the
namespace has to stay, let the Environment go without the clean-up instead.
First note what is on record, because you then have to remove it by hand
(database branches):

```sh
kubectl get environment shop-pr-12 -o jsonpath='{.status.phaseState}'
kubectl patch environment shop-pr-12 --subresource=status --type=merge \
  -p '{"status":{"phaseState":null}}'
```

The namespace stays; copies of secrets that the operator had put into it may
be removed.

Some backup tools leave out the `status` of objects. The operator then no
longer knows what it had created outside the cluster for the previews that
were open; check your database provider and cloud account for leftovers once
those pull requests are closed.

## Where the operator sends its tokens

The operator holds repository tokens and database provider tokens, and sends
them to the API URLs that Projects and DatabaseBindings name. Left alone,
someone who can create a Project could point `repository.apiURL` at an
address inside your cluster and have the operator call it, token attached.

By default it refuses any API URL that is not `https`, that carries a user
name, a query or a fragment, or that points at a private, loopback,
link-local or in-cluster address. It checks the address again when it
connects (so a name that resolves to an inside address is refused too), and
never follows a redirect to another host with a token. A self-hosted Git
server inside your network needs `apiURLs.allowedHosts` in the chart's
values. The operator's own pod may only connect to DNS, the Kubernetes API
and port 443 (`networkPolicy.operator`).

## Limits you should know about

- **Network isolation is your network plugin's.** The operator writes
  NetworkPolicies; a plugin that does not enforce them isolates nothing.
  Policies block the private address ranges; a cluster whose pods or
  services use public addresses needs its own policy on top. Some plugins
  let a pod reach the node it runs on regardless.
- **A shared secret never replaces a Secret a person made.** When
  `spec.secrets` names a copy like a Secret that is already in the
  environment's namespace and is not the operator's copy, the operator
  leaves it alone and reports the clash under `SecretsMissing`.
- **Log redaction is best effort.** When a run fails, its last lines are
  shown on the pull request with known secret values removed, including
  their base64 and URL-encoded forms. A value that was transformed in
  another way (split over lines, hashed, reversed, compressed) is not
  recognised. Do not print secrets.
- **Service containers** run without privilege escalation, with no Linux
  capabilities and with the runtime's default system call filter. They are
  not forced to run as a non-root user, because many images only start as
  the user they were built for. `relaxedSecurity: true` on a service in the
  stack file removes these defaults for that service; the namespace's Pod
  Security _baseline_ level still applies.
- **Metrics** are off by default. When on, they are served over HTTPS and
  only to callers the cluster allows to read them.
- **Templates** in stack files and hostnames are limited in size and in what
  they can do (no loops), so a pull request cannot make the operator use
  unbounded memory or time. A stack file may be at most 256 KiB.

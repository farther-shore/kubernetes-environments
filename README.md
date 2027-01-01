# Environments operator

Give a Git repository:

- one **production** environment, built from the newest release, and
- one **preview** environment for every open pull request, and
- if you want them, other long-lived ones, such as **staging**,

each described by a small file that lives **in the branch itself**. A pull
request that adds a service gets that service in its own preview. Merging or
closing the pull request deletes the preview. Publishing a GitHub release
rolls production out; if you would rather have every merge do that, it is one
setting.

It runs inside your Kubernetes cluster and asks GitHub for changes every few
seconds. Nothing has to reach into the cluster: no cluster credentials in CI,
no webhook to expose. Many repositories can share one cluster; each
environment lives in its own namespace, with network rules that keep it from
talking to the others.

> **A preview environment runs the code of a pull request.** Before you use
> this with a repository that people you do not fully trust can open pull
> requests against, or share a cluster between teams, read
> [docs/security.md](docs/security.md): who gets a preview, what a preview
> is given, and what is kept apart from what.

A repository can run any number of services; the stack file lists them. For a
cluster inside a private network (connected networks, a firewall that lists
what may leave, a proxy, your own certificate authority, a service mesh), see
[docs/locked-down-networks.md](docs/locked-down-networks.md).

Licence: [MIT](LICENSE).

## What you need: a repo, a token, a key

|             | What                                                                 | For                                                                                                                                             |
| ----------- | -------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------- |
| **A repo**  | A GitHub repository with a `deploy/stack.yaml` on its default branch | It says which services to run.                                                                                                                  |
| **A token** | A GitHub token for that repository                                   | Reading the repository, commenting on pull requests, setting commit statuses.                                                                   |
| **A key**   | Your Farther Shore business's secret key (`FS_SECRET_KEY`)           | Optional. Only for [private connections](docs/connection.md) (the key then needs the `tunnel` operation) and for services that ask for the key. |

Then one command installs the operator and sets the repository up. The chart
and the images it runs come from GitHub's container registry, so there is
nothing to build and no need for a copy of this repository:

```sh
export GITHUB_TOKEN=github_pat_...   # the token
export FS_SECRET_KEY=                # the key; leave it empty if you have none

helm install kubernetes-environments oci://ghcr.io/farther-shore/charts/kubernetes-environments \
  --version <version> \
  --namespace environments-system --create-namespace \
  --set project.create=true \
  --set project.repository.owner=acme \
  --set project.repository.name=shop \
  --set project.token="$GITHUB_TOKEN" \
  --set project.business.key="$FS_SECRET_KEY"
```

`<version>` is the release to install, such as `0.1.0`. The chart, the
operator's image and the connector image are released together under that one
version, for `linux/amd64` and `linux/arm64`.

The key given this way is production's. Previews get one only if you name it:
`--set project.business.previewKey=<a key made for non-production>`, or a
Secret of your own (see [below](#several-repositories-several-businesses)).

**With a Farther Shore business, one command prepares all of this.** Where you
are signed in, `farthershore kubernetes setup <business> --repo acme/shop`
makes both keys, writes them with the repository and the business to a
private values file, and prints the `helm install` that uses it.

**What then happens on a pull request**, without anyone doing anything:

1. within seconds a preview environment `shop-pr-<number>`
   appears, in a namespace of its own (for pull requests of the repository's
   owners, members and collaborators; anyone else's waits for a maintainer's
   label, see [docs/security.md](docs/security.md));
2. if the Project asks for them, the preview first gets its own database
   and its private connection (see _phases_ below);
3. the services start, at the pull request's commit;
4. the pull request gets one comment (state, URLs, what it would change in
   production) and two commit statuses;
5. every new commit updates the preview; merging deletes the preview,
   together with everything that was created for it. Production does not
   move until you publish a release (see
   [How production is released](#how-production-is-released)).

## How it works, in one minute

You describe your services in `deploy/stack.yaml`:

```yaml
apiVersion: environments.farthershore.com/v1alpha1
kind: Stack
services:
  - name: web
    image: "ghcr.io/acme/shop-web:{{ .Commit }}"
    port: 8080
    public: true
    env:
      API_URL: "{{ .Services.api.URL }}"
  - name: api
    image: "ghcr.io/acme/shop-api:{{ .Commit }}"
    port: 9000
    secretEnv: [DATABASE_URL]
```

You tell the operator about the repository once, with a `Project`. From then
on, for the newest release and for every open pull request, the operator:

1. reads the stack file **at that commit**,
2. creates a namespace (`shop-production`, `shop-pr-12`, ...),
3. runs each service there,
4. writes one comment on the pull request with the state of its preview, its
   URLs, and **what it would change in production**, and
5. sets two commit statuses: `environments/deploy` and `environments/promotion`.

Your CI still builds and pushes the images. The operator only decides which
images run where.

## Five-minute quickstart

You need a Kubernetes cluster (1.30 or newer), `kubectl` and `helm` (3.14 or
newer). To try it on your laptop, [kind](https://kind.sigs.k8s.io) gives you a
cluster with `kind create cluster`.

**1. Create a GitHub token** for the repository.
[This link](https://github.com/settings/personal-access-tokens/new?name=kubernetes-environments&contents=read&pull_requests=write&statuses=write)
opens the form for a fine-grained token with the permissions filled in
(_Contents: read_, _Pull requests: read and write_, _Commit statuses: read and
write_). Under _Repository access_, choose _Only select repositories_ and pick
the repository.

**2. Add `deploy/stack.yaml`** to the repository's default branch (see the
example above; any image the cluster can pull works). If your images are
private, which is how GitHub's registry (`ghcr.io`) starts them out, see
[Private images](#private-images) as well.

**3. Install the operator and your first project** with the `helm install`
command at the top of this page. To run an image you built yourself instead of
the released one, see [Building it yourself](#building-it-yourself).

**4. Watch it work:**

```sh
kubectl get projects -n environments-system
kubectl get environments            # one line per environment
kubectl get pods -n shop-production
```

Open a pull request and, within seconds, `shop-pr-<number>`
appears and the pull request gets a comment.

**5. Release production.** `shop-production` appears with the repository's
first published release. Until then the Project says that production is
waiting for it:

```sh
gh release create v0.1.0 --repo acme/shop --generate-notes
```

Or publish one under _Releases_ on GitHub. To have production follow the
branch instead, add `--set project.production.trigger=Push` to the
`helm install`.

Something not happening? `kubectl describe environment shop-pr-12` and
`kubectl describe project shop -n environments-system` say, in plain words,
what the operator is waiting for.

## The stack file

`deploy/stack.yaml` by default; the path is configurable per project. The file
is read strictly: an unknown field, a repeated field or a wrong type is an
error naming the line, shown on the pull request as a failed
`environments/deploy` status. A preview whose newest commit has a broken stack
file keeps running its last good commit, and one pull request's broken file
never holds up another's environment.

The file is checked for everything the cluster would refuse (a repeated
name, a schedule that is not a schedule, a limit below its request) before
anything is deployed. It may be at most 256 KiB and name at most 100
services. A service cannot take a name the operator uses for its own
objects (`connector`, or one beginning with `connection-`, `connector-`,
`image-pull-` or `reference-`); the error says so.

| Field             | Meaning                                                                                                                                                                     |
| ----------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `name`            | Required. Lowercase letters, digits and dashes. Other services reach it at `http://<name>:<port>`.                                                                          |
| `type`            | `web` (default): listens on a port. `worker`: runs continuously, no port. `cron`: runs on a schedule.                                                                       |
| `image`           | Required. A template (see below).                                                                                                                                           |
| `command`, `args` | Override the image's command and arguments.                                                                                                                                 |
| `port`            | Required for `web`.                                                                                                                                                         |
| `public`          | `web` only. Ask for an outside URL (needs exposure, see below).                                                                                                             |
| `env`             | Plain environment variables. Values are templates.                                                                                                                          |
| `secretEnv`       | Names of environment variables that must come from a Secret (see _Secrets_).                                                                                                |
| `replicas`        | Copies to run in production (default 1). Previews use the project's `previews.overrides.replicas`.                                                                          |
| `watchPaths`      | The files this service is made from, as in a `.gitignore` file: `["apps/api/**", "!**/*.md"]`. Previews only (see _What a preview runs_). Without it, every change counts.  |
| `resources`       | `requests` and `limits`, as in Kubernetes: `{requests: {cpu: 100m, memory: 128Mi}}`.                                                                                        |
| `healthPath`      | `web` only. An HTTP path that answers 2xx when the service is healthy. Without it the operator checks that the port accepts connections.                                    |
| `schedule`        | Required for `cron`, e.g. `"0 3 * * *"`.                                                                                                                                    |
| `autoscaling`     | Production only: `{min: 2, max: 6, targetCPU: 70}`. Needs `resources.requests.cpu`. Switching a running service from `replicas` to `autoscaling` keeps the replicas it has. |
| `relaxedSecurity` | `true` runs the container without the defaults below. Only for images that cannot run with them.                                                                            |

**How containers run.** Unless a service sets `relaxedSecurity: true`, its
container cannot gain privileges, has no Linux capabilities and runs under
the runtime's default system call filter. It is not forced to run as a
non-root user. A `cron` service that could not start within five minutes of
its time is skipped rather than started late.

**Templates.** `image` and `env` values are Go templates with these values:

| Value                           | Example                                                                                                               |
| ------------------------------- | --------------------------------------------------------------------------------------------------------------------- |
| `{{ .Commit }}`                 | `4f2a...` (the full commit SHA)                                                                                       |
| `{{ .ShortCommit }}`            | `4f2a9c1`                                                                                                             |
| `{{ .Environment }}`            | `shop-pr-12`                                                                                                          |
| `{{ .Kind }}`                   | `Production`, `Preview`, or `Persistent` for one you list in `spec.environments`                                      |
| `{{ .PullRequest }}`            | `12` (0 outside previews)                                                                                             |
| `{{ .Services.api.URL }}`       | `http://api:9000` (`env` only; web services only)                                                                     |
| `{{ .Services.web.PublicURL }}` | `https://web-shop-pr-12.preview.example.com`, the outside URL in the same environment; empty without one (`env` only) |

For a service whose name contains a dash, write
`{{ (index .Services "my-api").URL }}`. Quote values that YAML could read as
something else (`"yes"`, `"1.0"`).

Templates here are deliberately small: values, `if`/`else`, comparisons
(`eq`, `ne`, `lt`, `and`, `or`, `not`, ...), `index` and `len`. There are no
loops and no formatting functions, and a value that comes out longer than
32 KiB is an error. A file from a pull request can therefore not make the
operator work for long or use much memory.

## What a preview runs

A preview is made from the stack file of its pull request, so it has the same
services as production. These settings change what a preview runs; none of
them changes production.

**A push redeploys only what it changes.** Give a service `watchPaths` and a
push that touches none of those files leaves it running on the commit it has.
The comment on the pull request says so. Patterns follow the rules of a
`.gitignore` file, start at the top of the repository, and the last one that
matches decides, so put a `!` pattern after the one it takes back. A change
to the service's entry in the stack file always reaches it, and another
`image` there moves it to the new commit. Everything is redeployed when the operator cannot be sure: after a force push, when more
than 300 files changed, or when the service was not ready.

**Focused previews.** With `previews.focused: true` in the Project, a pull
request deploys only:

1. the services it affects: it changes a file under their `watchPaths` (any
   file, for a service without them) or their entry in the stack file; and
2. the services those refer to with `{{ .Services.<name>.URL }}` or
   `.PublicURL`, and the ones these refer to in turn.

The comment lists the services that were skipped. Add the label
`deploy/<service>` to the pull request to deploy one anyway. An address
written out by hand (`http://api:9000`) is not seen as a reference; use the
template. A private connection to a skipped service is left out as well.

**Settings for previews.** A block `environments` at the end of the stack file
changes services in previews:

```yaml
environments:
  pr: # every preview
    services:
      - name: web
        replicas: 1
        env: { LOG_LEVEL: debug } # added to the service's own env
  shop-pr-12: # this preview only; wins over "pr"
    services:
      - name: web
        image: ghcr.io/acme/shop-web:debug
```

A service here can set `image`, `command`, `args`, `env`, `secretEnv`,
`replicas`, `resources`, `healthPath` and `schedule`. What it sets wins over
the Project's `previews.overrides`, which win over the service itself.

**Whose pull requests.** Those of people outside the repository and those of
bots (Dependabot, Renovate, coding agents) wait for a maintainer's approval.
`previews.bots: true` gives the bots' ones a preview by themselves.

Your CI has to build an image for every service of the commit a preview runs,
also for a service the commit does not change: a focused preview may need it
because another service refers to it.

## Long-lived environments, such as staging

List the ones you want in the Project, each with the branch it follows:

```yaml
spec:
  environments:
    - { name: staging, branch: staging }
```

`shop-staging` then runs the newest commit of the branch `staging`, with the
stack file it finds there. It runs services **as production does** (copies,
autoscaling, exposure), and is given **nothing that is production's**: not its
secrets, key or database.

| It needs                | Where that comes from                                                                                                          |
| ----------------------- | ------------------------------------------------------------------------------------------------------------------------------ |
| secret values           | shared secrets that name it (`environments: [staging]`), or its own (see _Secrets_)                                            |
| a business key          | `business.previewSecretKeyRef`, the one key for everything but production                                                      |
| a database              | a branch or a Secret of its own ([docs/database.md](docs/database.md#long-lived-environments))                                 |
| infrastructure          | what your own Terraform or OpenTofu created for it, handed over in a Secret ([docs/infrastructure.md](docs/infrastructure.md)) |
| a private connection    | the same way as production, for the environment called `staging` on Farther Shore, which you create there                      |
| values that only differ | a template in the stack file: `{{ if eq .Environment "shop-staging" }}...{{ end }}`                                            |

The state of the newest commit is on it as `environments/deploy/staging`. A
pull request **from** the branch `staging`, to production, gets no preview,
because its code already runs; its comment still says what it will change in
production.

Up to ten environments can be listed. A name is letters and digits, starts
with a letter, and is not `production` or `preview`. **Taking one off the
list deletes it**, with its namespace and the secrets you put there. Its
database branch holds data and is left for you to remove, and so is any
infrastructure you created for it.

## How production is released

What rolls production out is the Project's `production.trigger`:

```yaml
spec:
  production:
    branch: main
    trigger: Release # the default; or Push
```

| `trigger`           | Production runs                                         | Merging a pull request                        |
| ------------------- | ------------------------------------------------------- | --------------------------------------------- |
| `Release` (default) | the commit of the repository's newest published release | deletes its preview; production does not move |
| `Push`              | the newest commit of `production.branch`                | deletes its preview and rolls production out  |

**With `Release`**, you roll production out by publishing a release on
GitHub: under _Releases_, or with `gh release create v1.2.0`. The operator
sees it at its next poll and brings production to the commit the release's
tag points at. The newest release is the one GitHub marks _Latest_. A draft
and a prerelease do not count, so you can prepare one without touching
production. The token needs nothing more for this:
_Contents: read_ covers releases.

- **Before the first release there is no production environment.** That is
  not a failure: `kubectl describe project shop -n environments-system` says
  that production is waiting for the first release. Previews work meanwhile.
- **Between releases** the Project says which release production runs and,
  when the branch has moved on, that its newer commits go out with the next
  release.
- Deleting the newest release makes the one before it the newest again, and
  production goes back to that one's commit.
- Changing `trigger` on a Project that is running counts from the next poll.
  Going from `Push` to `Release` before anything was released leaves
  production on the commit it runs.

**With `Push`** there is no step after the merge: production always runs the
commit at the head of the production branch.

Either way:

- Rollouts never take a healthy copy away before its replacement is ready,
  and a web service keeps answering for five seconds after it is told to
  stop, so requests already on their way to it are not lost.
- A pull request's comment shows what it will change in production, compared
  with what production runs now: services added, removed and changed, field
  by field. With `Release` it says that this goes out with the next release,
  not with the merge.
- If the pull request's services need secret values that production does not
  have yet, the comment says which, and the `environments/promotion` status
  fails. Make that status required in your branch protection and a merge can
  no longer break production for want of a secret.
- A merged or closed pull request's preview and namespace are deleted.
- **Removing a service** from the stack file does not delete it from
  production by default (`removalPolicy: Retain`). It keeps running, labelled
  `environments.farthershore.com/orphaned=true` and listed in
  `status.orphanedServices`, until a person deletes it. Set
  `production.removalPolicy: Delete` to have it removed automatically.
  Previews always delete removed services.

## Secrets

A service lists the secret values it needs in `secretEnv`. The operator looks
for each name, as a key, in:

1. a Secret named like the service, in the environment's namespace, then
2. the project's shared secrets, in order, then
3. for a preview, what its **reference environment** has (below).

Shared secrets are how you supply a value once for every environment. Create a
Secret next to the Project and list it:

```sh
kubectl create secret generic shop-keys -n environments-system \
  --from-literal=DATABASE_URL=postgres://...
```

```yaml
spec:
  secrets:
    - name: shop-keys # name of the copy in each environment
      secretRef: { name: shop-keys }
      environments: [production] # the default: previews do not get it
    - name: shop-test-keys
      secretRef: { name: shop-test-keys }
      environments: [production, preview]
```

**Sharing a secret with previews is something you say explicitly.** A shared
secret goes to production only unless its `environments` list names
`preview`. A preview runs the code of a pull request, and that code can read
anything the preview is given. Give previews test keys, not production's.

**A reference environment for previews.** Instead of listing `preview` on
every secret, say once which environment previews take their values from:

```yaml
spec:
  previews:
    reference: staging # an entry of spec.environments, or production
```

A preview then finds every value it is not given itself where staging has
it: in the shared secrets that name `staging`, and in the Secrets you made
for staging's services, one for each service that needs values of its own,
named like the service. To set values for staging and for every preview at
once, for a stack with the services `web` and `worker`:

```sh
kubectl -n shop-staging create secret generic web --from-literal=STRIPE_KEY=sk_test_...
kubectl -n shop-staging create secret generic worker --from-literal=QUEUE_URL=https://...
```

A Secret named like a service is yours. If a shared secret is given a name
that such a Secret already has, the operator leaves yours as it is, does not
make the copy, and the environment's `SecretsMissing` condition says which
name to change.

- Only values are taken, and only those a service of the preview lists in
  `secretEnv`. Which services run comes from the pull request, as always.
- A value a preview has itself wins, so one pull request can try another.
- The business key and the database are never taken: a preview has its
  own.
- Pull requests from **forks** take nothing.
- `reference: production` works too, and hands production's values to the
  code of every pull request. Use staging if you can.

From a shared secret, a service's container gets the keys the service names
in `secretEnv`. That keeps services tidy; it is not a wall. Every service of
an environment also receives what the database phase hands out
(`DATABASE_URL`), and a stack file in a pull request can add a
service that names any key the preview has.

If a value is missing, that one service is not deployed (anything of it
already running is left alone), the environment shows `SecretsMissing` with
the exact names, and the pull request says so. When a secret value changes,
the services using it are restarted within a few minutes.

Plain settings that are not secret do not belong here: write them under `env`
in the stack file, where a pull request can change them.

## Private images

If a service's image is private, the cluster needs a login to pull it.
Images pushed to `ghcr.io` are private until you change that. Without a
login the service stays at `0 of 1 replicas available`, and
`kubectl get pods -n shop-production` shows `ImagePullBackOff`.

**1.** Make a token that may read packages. For `ghcr.io` that is a GitHub
_classic_ personal access token with only the `read:packages` scope.

**2.** Store it as a registry login, next to the Project:

```sh
kubectl create secret docker-registry ghcr -n environments-system \
  --docker-server=ghcr.io \
  --docker-username=<your GitHub user name> \
  --docker-password=<the token>
```

**3.** Name it in the Project:

```yaml
spec:
  imagePullSecrets:
    - name: ghcr
      environments: [production, preview] # without this line: production only
```

The operator copies the login into those environments and every service
there is pulled with it. Services cannot read it. Listing `preview` does mean
that a pull request's stack file can run any image the login may pull, so use
an account that can read only what it has to.

## Several repositories, several businesses

One operator serves as many repositories as you like: one `Project` each.

**A namespace that holds Projects is one tenant.** Projects in the same
namespace are taken to belong to one organisation and trust each other.
The operator keeps Projects in different namespaces apart:

- every environment has its own namespace, with network rules that stop
  environments reaching each other, whichever Project they belong to;
- a Project's Secrets (repository token, business key, database tokens, cloud
  credentials) are read **only from the Project's own namespace** and copied
  only into that Project's environments. Whoever may create a Project in a
  namespace can use that namespace's Secrets through it; nobody else can;
- a private network's connector is shared only by Projects of one namespace.

Give each team a namespace for its Projects and its Secrets, and Kubernetes
access rules decide who can use them. What all tenants do share is the
cluster: its nodes, its network plugin, the operator, and the hostnames of a
Gateway they all may use. See [docs/security.md](docs/security.md).

**The business.** A Project can say which Farther Shore business it belongs
to:

```yaml
spec:
  business:
    slug: shop
    secretKeyRef: { name: shop-farthershore } # a Secret in the Project's namespace; key FS_SECRET_KEY
    previewSecretKeyRef: { name: shop-farthershore-previews } # optional: the key previews get
```

```sh
kubectl -n environments-system create secret generic shop-farthershore \
  --from-literal=FS_SECRET_KEY=<the business's secret key>
```

The key is used for the Project's private connection (below), and a service
that lists `FS_SECRET_KEY` under `secretEnv` in the stack file receives it.
Nothing else does.

**Only production gets production's key.** Previews and the environments you
list get the key named by
`previewSecretKeyRef` (make one that can do only what a preview should), or
none: a preview that needs a key then says what to set.

Two Projects may follow the **same repository** (say, one per region). Each
keeps its own environments and its own comment on the pull request; the
commit statuses of the second are named `environments/deploy (<namespace>/<name>)`
so that they do not overwrite the first's.

## What an environment can wait for: phases

Before an environment's services start, the operator can get two things
ready for it. Each is optional, each is one block under `spec.phases` of the
Project, and each has a page with every setting and every message:

| Phase        | Gives every environment                                    | Page                                     |
| ------------ | ---------------------------------------------------------- | ---------------------------------------- |
| `database`   | its own database (a branch per preview), as `DATABASE_URL` | [docs/database.md](docs/database.md)     |
| `connection` | a private connection from Farther Shore to its services    | [docs/connection.md](docs/connection.md) |

They run in that order, then exposure; nothing is deployed until all are
ready, and the pull request says what is being waited for. When an
environment is deleted they are undone in reverse. Taking a phase out of the
Project undoes it too, for the environments that already exist: a preview's
database branch is deleted and its connection removed. Complete, ready-to-edit files for everything
below are in [`examples/`](examples).

### A database per preview with Neon

```yaml
apiVersion: environments.farthershore.com/v1alpha1
kind: DatabaseBinding
metadata: { name: orders, namespace: environments-system }
spec:
  provider: neon
  credentialsSecretRef: { name: neon-api-key } # Secret with the key "token"
  neon: { projectID: quiet-forest-123456, database: app, role: app }
  previews: { create: true } # create preview/shop-pr-<n>, delete it with the preview
---
# in the Project:
spec:
  phases:
    database:
      bindingRef: { name: orders }
```

Production uses the `main` branch. Every service gets `DATABASE_URL` (pooled)
and `DATABASE_URL_UNPOOLED`. A preview's branch starts as a copy of its
parent, **data included**: see [docs/security.md](docs/security.md).

### A database per preview with Supabase

```yaml
apiVersion: environments.farthershore.com/v1alpha1
kind: DatabaseBinding
metadata: { name: app, namespace: environments-system }
spec:
  provider: supabase
  credentialsSecretRef: { name: supabase-access-token }
  supabase: { projectRef: abcdefghijklmnopqrst }
  production:
    secretRef: { name: supabase-production } # you create it: DATABASE_URL, SUPABASE_URL, ...
```

Supabase's Git integration creates a branch per pull request; the operator
waits for it and hands its `DATABASE_URL`, `SUPABASE_URL` and
`SUPABASE_JWT_SECRET` to the preview.

### Infrastructure: queues, buckets and the like

There is no phase for these. The operator **never runs your Terraform or
OpenTofu**: you apply it yourself, from your laptop or from CI, and it
writes what it created into a Secret. Each service then asks for the values
it needs, by name, and gets those and no others:

```yaml
# deploy/stack.yaml
services:
  - name: api
    secretEnv: [QUEUE_URL, UPLOADS_BUCKET]
  - name: worker
    type: worker
    secretEnv: [QUEUE_URL]
---
# in the Project: one Secret for each piece of infrastructure code
spec:
  secrets:
    - name: queue-production
      secretRef: { name: shop-queue-production } # written by your terraform apply
      environments: [production]
    - name: storage-production
      secretRef: { name: shop-storage-production }
      environments: [production]
```

A service whose value is not there yet waits by itself, and is restarted
when a value changes. [docs/infrastructure.md](docs/infrastructure.md) has
the three usual set-ups, with the Terraform and the CI workflow to copy:
production and staging, previews that share staging's infrastructure, and a
resource of its own for one pull request.

### A private connection: production and previews

```yaml
spec:
  business:
    slug: shop
    secretKeyRef: { name: shop-farthershore }
  phases:
    connection:
      backends:
        - { backend: api, service: api } # Farther Shore backend -> service in the stack file
      network:
        name: office
        id: net_8fK2... # farthershore networks list
        enrollmentTokenSecretRef: { name: office-enrollment }
```

Two things have to be in place first (both in
[docs/connection.md](docs/connection.md)):

- **The connector image.** It is released with the chart, as
  `ghcr.io/farther-shore/connector:<version>`, and used when
  `connection.image` is empty. There is nothing to set unless you serve it
  from a registry of your own.

- **Secret keys with the `tunnel` operation.** A key created without naming
  operations cannot register a rule:

  ```sh
  farthershore backends keys create <business> --backend <backend> \
    --operations gateway_verification,metering,health,tunnel
  ```

  Create the previews' key with `--for non-production` as well, so that a
  pull request's code never holds a key that works in production.

Each **preview** gets a small Farther Shore connector of its own, which needs
nothing but the previews' secret key (`business.previewSecretKeyRef`).
**Production** goes through one shared
connector for the network (two replicas). The first time, that connector has
to be enrolled, which takes one command from someone signed in to Farther
Shore; the Environment's status shows the exact command to run. See
[docs/connection.md](docs/connection.md).

### Several businesses in one cluster

A private network belongs to **one business**, and each business has one.
Farther Shore refuses a rule for one business on another business's network,
so every Project names its own business's network:

```yaml
# Project "shop", business "shop"
spec:
  business:
    secretKeyRef: { name: shop-farthershore }
  phases:
    connection:
      backends: [{ backend: api, service: api }]
      network:
        name: shop
        id: net_8fK2...
        enrollmentTokenSecretRef: { name: shop-enrollment }
---
# Project "blog", business "blog"
spec:
  business:
    secretKeyRef: { name: blog-farthershore }
  phases:
    connection:
      backends: [{ backend: web, service: web }]
      network:
        name: blog
        id: net_3hQ7...
        enrollmentTokenSecretRef: { name: blog-enrollment }
```

Each network gets a connector of its own, enrolled once. Each Project
registers and removes its own rules with its own key and cannot touch the
other's. A connector is removed when the last environment using its network
is gone. [`examples/several-businesses.yaml`](examples/several-businesses.yaml)
is the whole of it.

Two Projects of the **same business** in one namespace (two repositories
serving two of its backends, say) name the same network and share its one
connector; only one of them needs the enrollment.

A connector is never shared **across namespaces**. Projects in two
namespaces that name the same network get a connector each, enrolled
separately, and each connector can reach only its own namespace's
environments. Which image, how many replicas and what resources a connector
runs with is set once for the cluster (`connection.*` in the chart's
values), not by a Project.

## Project settings

```yaml
apiVersion: environments.farthershore.com/v1alpha1
kind: Project
metadata:
  # Lower-case letters, digits and dashes: namespaces are named after it.
  name: shop # environments are named shop-production, shop-staging, shop-pr-<n>
  namespace: environments-system
spec:
  repository:
    owner: acme
    name: shop
    apiURL: https://api.github.com # default; change for GitHub Enterprise Server
    credentialsSecretRef: { name: shop-token, key: token }
  production:
    enabled: true # default; false on a cluster that only runs previews
    branch: main # default
    trigger: Release # default: production runs the newest published release; or Push: the head of the branch
    removalPolicy: Retain # default; or Delete
  environments: # optional; see "Long-lived environments, such as staging"
    - { name: staging, branch: staging }
  stackFile: deploy/stack.yaml # default
  pollInterval: 10s # default; minimum 1s
  previews:
    enabled: true # default
    max: 20 # optional: at most this many previews at once; the next pull request waits
    reference: staging # optional: where previews take missing secret values from
    requireLabel: preview # only pull requests with this label get a preview
    authors: collaborators # default: whose pull requests get a preview unasked; or anyone
    approvalLabel: safe-to-preview # default: a maintainer adds it to approve one commit of anyone else's
    pauseLabel: hold # while present, the preview stays on its commit
    ttlAfterLastCommit: 72h # delete the preview when the newest commit is older; a new commit brings it back
    focused: false # default; true deploys only what a pull request affects
    bots: false # default; true gives pull requests opened by bots a preview unasked
    allowForks: false # default; forks always need the approval and take nothing from the reference
    overrides:
      replicas: 1 # default
      resources: { requests: { cpu: 50m, memory: 64Mi } } # replaces every service's resources in previews
      resourceQuota: { pods: "20", requests.cpu: "2" } # cap for each preview namespace
  exposure:
    mode: None # default; or Gateway
    gateway:
      parentRef: { name: public, namespace: gateways }
      hostnameTemplate: "{{.Service}}-{{.Environment}}.preview.example.com"
      productionHostnameTemplate: "{{.Service}}.example.com"
  secrets:
    - name: shop-keys
      secretRef: { name: shop-keys }
      environments: [production] # default; add preview, or a name from spec.environments
  imagePullSecrets: # optional; see "Private images"
    - name: ghcr
      environments: [production, preview]
  business: # optional; see "Several repositories, several businesses"
    slug: shop
    secretKeyRef: { name: shop-farthershore }
    previewSecretKeyRef: { name: shop-farthershore-previews } # optional
  phases: {} # optional; see "What an environment can wait for"
  # The two below need trustedProjects=true in the chart; see docs/locked-down-networks.md.
  egress: # optional: private places the services may connect to
    - { cidr: 10.20.4.7/32, ports: [5432] } # production only, unless "environments" says otherwise
    - { namespace: kafka, ports: [9092], environments: [production, preview] }
  namespace: # optional: labels and annotations for the environments' namespaces
    labels: { cost-centre: shop }
```

**A cluster that only runs previews.** `production.enabled: false` creates no
production and tells pull requests nothing about one. **A limit on
previews.** With `previews.max`, a pull request that finds every place taken
waits, and says so; places go to the lowest pull request number first. Both
are explained in
[docs/locked-down-networks.md](docs/locked-down-networks.md#many-clusters-and-many-previews).

**Exposure.** With `mode: None` services are reachable only inside their
environment. With `mode: Gateway` every `public: true` web service gets a
[Gateway API](https://gateway-api.sigs.k8s.io) `HTTPRoute` attached to the
Gateway you name, with a hostname from the template, and the Gateway's
namespace is allowed to reach it. Hostname templates can use `.Service`,
`.Environment`, `.Project`, `.Kind` and `.PullRequest`. `hostnameTemplate` is
for every environment but production and has to give each a hostname of its
own, so use `.Environment` in it.
URLs are reported as `https://`.
Setting the mode back to `None` removes the routes and closes the way in
from the Gateway, for the environments that already exist too.

**The Gateway.** You provide it, with its DNS wildcards and certificates. A
Gateway accepts routes only from its own namespace unless you say otherwise,
and the operator's routes are in the environments' namespaces, so
`allowedRoutes` is **required**:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: { name: public, namespace: gateways }
spec:
  gatewayClassName: <your gateway class>
  listeners:
    - name: previews
      hostname: "*.preview.example.com"
      port: 443
      protocol: HTTPS
      tls: { certificateRefs: [{ name: preview-example-com }] }
      allowedRoutes: &environments
        namespaces:
          from: Selector
          selector:
            matchLabels:
              # The namespace your Projects are in.
              environments.farthershore.com/project-namespace: environments-system
    - name: production
      hostname: "*.example.com"
      port: 443
      protocol: HTTPS
      tls: { certificateRefs: [{ name: example-com }] }
      allowedRoutes: *environments
```

The operator puts that label on every environment's namespace. If Projects
live in several namespaces, give each its own listener with its own
`hostname`; otherwise one team can take a hostname another uses (see
[docs/security.md](docs/security.md)). When the Gateway refuses a route, the
service has no URL and the Environment's `Exposed` condition says why; the
deploy itself goes on.

**A quota for previews.** `resourceQuota` counts every pod of the preview's
namespace, and that includes the operator's own: connectors and rule jobs. A quota
on `limits.cpu` makes the cluster refuse any pod without a CPU limit, so
also set one for your services and in the chart's `connection.resources`.

**API URLs.** `repository.apiURL` (and a DatabaseBinding's `apiURL`) must be
a public `https` address. The operator sends its tokens there, so it refuses
addresses inside the cluster or a private network unless the chart's
`apiURLs.allowedHosts` lists them.

**Projects in other namespaces.** A Project can live in any namespace. Outside
the operator's own namespace its environments carry a short hash of that
namespace in their name (`shop-3fa9c1-pr-12`), so two teams can both have a
project called `shop`.

**Handy commands**

```sh
# poll the Git host now instead of waiting for the interval
kubectl annotate project shop -n environments-system --overwrite \
  environments.farthershore.com/sync-requested="$(date +%s)"

# stop the operator from touching one environment, and let it go on again
kubectl annotate environment shop-production environments.farthershore.com/suspend=true
kubectl annotate environment shop-production environments.farthershore.com/suspend-
```

**Environments are made by the operator, never by hand.** You create and
change Projects; the operator writes the Environments. The chart installs a
rule that refuses anyone else creating an Environment or changing its
`spec`. You can still look at them, delete one, and set the annotation
above.

## Isolation between environments

Every environment namespace gets:

- a **NetworkPolicy**: pods can talk to pods of the same environment, send
  DNS queries to the cluster's DNS and (unless you turn it off with
  `networkPolicy.allowInternetEgress=false`) reach public internet
  addresses. Other namespaces and the private address ranges, where a
  cluster's pods and services normally live, are not allowed, except the
  places an administrator opened: `networkPolicy.environments.extraEgress`
  for every environment, a Project's `spec.egress` for the environments it
  names ([docs/locked-down-networks.md](docs/locked-down-networks.md#private-destinations)).
  The stack file cannot open anything. How well that
  holds is up to your network plugin: one that does not enforce
  NetworkPolicy isolates nothing, a cluster that gives pods or services
  public addresses needs a policy of its own on top, and some plugins let a
  pod reach the node it runs on whatever the policy says. On Google
  Kubernetes Engine, create the cluster with `--enable-dataplane-v2`, which
  enforces NetworkPolicy;
- the Pod Security **baseline** level, so a stack cannot run privileged pods;
- pods **without Kubernetes API credentials**;
- for previews, an optional **ResourceQuota**.

The few pods the operator itself runs for a phase (a connector, a rule
job) are locked down further: non-root, read-only filesystem,
no capabilities, resource requests and limits, and outbound access to DNS
and public addresses only. A private connection's connector is the one thing
outside an environment that may reach its services: only the services you
mapped, and only the connector of that Project's own namespace.

The operator never adopts a namespace it did not create, whatever its labels
say: it remembers the identity of the one it made. If `shop-production`
already exists, the environment reports that and does nothing. The same
happens after restoring a cluster from a backup; do not delete the namespace
then, but see [After restoring a cluster](docs/security.md#after-restoring-a-cluster).

## What the operator owns, and what your infrastructure code owns

| The operator owns                                                                                        | You (or your infrastructure-as-code) own                                                                        |
| -------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------- |
| `Environment` objects and one namespace per environment                                                  | The cluster, its nodes and its network plugin                                                                   |
| Deployments, Services, CronJobs, autoscalers and disruption budgets for the services in the stack file   | Building and pushing images                                                                                     |
| The namespace's NetworkPolicy, quota and copies of shared secrets                                        | The Secrets holding real values, and the repository token                                                       |
| `HTTPRoute`s for public services (Gateway mode)                                                          | The Gateway, DNS records and TLS certificates                                                                   |
| Pull request comments and the two commit statuses                                                        | Branch protection rules (e.g. requiring `environments/promotion`)                                               |
| A database branch per preview, **if** you turned `previews.create` on (and only the branches it created) | The database project, production's database, and branches something else creates                                |
| Giving each service the values it lists in `secretEnv`                                                   | Your infrastructure code, running it, its state and cloud credentials, and the Secrets it writes its results to |
| Connector pods, and the rules that send a backend's traffic to a Service                                 | The business, its backends, environments and networks on Farther Shore; the enrollment of a shared connector    |

Everything the operator creates is labelled
`app.kubernetes.io/managed-by=kubernetes-environments` and applied with
server-side apply under its own field owner, so it will not fight other tools
over fields it does not set. **Do not** put things you care about into an
environment namespace by hand: deleting the environment deletes the namespace.

Deleting a `Project` deletes its previews. Its production environment, and
those in `spec.environments`, are deleted too with `removalPolicy: Delete`.
With `Retain`, the default, they are left running, and stay as they are until
you remove them
(`kubectl delete environment shop-production`). While its Project exists,
deleting the production environment only makes the operator build it again.

**A preview is deleted only when its pull request is really closed.** A pull
request that is merely missing from one answer of the Git host (an outage, a
list cut short) is asked about by number first, and when that question
cannot be answered the environment stays. What a phase created outside the
cluster (a database branch, a connection's rule) is written down on the
Environment itself, so it is still cleaned up if someone deletes the
environment's namespace by hand.

## Installing and upgrading

`helm install` installs the chart's CRDs before anything else, which is what
lets the same command create your first Project. Helm never updates CRDs on
`helm upgrade`, so when a new chart version changes them, apply them first:

```sh
helm show crds oci://ghcr.io/farther-shore/charts/kubernetes-environments --version <version> \
  | kubectl apply --server-side -f -
helm upgrade kubernetes-environments oci://ghcr.io/farther-shore/charts/kubernetes-environments \
  --version <version> -n environments-system --reset-then-reuse-values
```

A released version is never changed. A fix is a new version.

`--reset-then-reuse-values` (Helm 3.14 or newer) keeps what you set and takes
the new chart's defaults for the rest. Plain `--reuse-values` would leave out
every value the new version added.

Chart values worth knowing (all explained in `chart/values.yaml`):

| Value                                                         | What                                                                                                                                                                             |
| ------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `image.*`, `resources`, `leaderElection`                      | The operator itself.                                                                                                                                                             |
| `imagePullSecrets`                                            | Registry logins, in the release namespace, for the operator's image and everything it runs itself.                                                                               |
| `defaultPollInterval`, `concurrency.*`                        | How often and how much at once.                                                                                                                                                  |
| `admissionPolicy.enabled`                                     | Only the operator may create Environments (on; needs Kubernetes 1.30).                                                                                                           |
| `apiURLs.allowedHosts`, `apiURLs.allowInsecure`               | Which non-public API URLs Projects may name (none).                                                                                                                              |
| `networkPolicy.allowInternetEgress`, `.extraEgress`, `.dns.*` | What environment pods and the operator's short-lived pods may reach.                                                                                                             |
| `networkPolicy.environments.extraEgress`                      | Private places the services of every environment may connect to (none).                                                                                                          |
| `trustedProjects`                                             | Whether a Project may set `spec.egress` and `spec.namespace` (off).                                                                                                              |
| `namespaces.labels`, `namespaces.annotations`                 | Labels and annotations for every environment's namespace.                                                                                                                        |
| `extraEnv`, `extraVolumes`, `extraVolumeMounts`, `podLabels`  | A proxy, your own certificates and labels for the operator's pod.                                                                                                                |
| `podDefaults`                                                 | The same, and where they run, for the connectors and the short jobs beside them ([docs/locked-down-networks.md](docs/locked-down-networks.md)).                                  |
| `networkPolicy.operator.*`                                    | What the operator's own pod may reach (DNS, the Kubernetes API, https).                                                                                                          |
| `connection.image`, `.replicas`, `.resources`, `.namespace`   | The connectors. Leave `connection.image` empty to run the connector image released with the chart. Set it only for your own registry ([docs/connection.md](docs/connection.md)). |
| `metrics.enabled`                                             | Prometheus metrics, off by default. When on: HTTPS on the `<release>-metrics` Service, readable only with a token bound to the `<release>-metrics-reader` ClusterRole.           |
| `project.*`                                                   | The first Project.                                                                                                                                                               |

### Installing with infrastructure as code

The same install, kept in code. Both start from the values file that
`farthershore kubernetes setup` writes, or from one you write yourself.

| With                  | Copy                                             | Where the keys are                                 |
| --------------------- | ------------------------------------------------ | -------------------------------------------------- |
| Terraform or OpenTofu | [`examples/terraform`](examples/terraform)       | In the values file and in state: keep both private |
| Flux                  | [`examples/gitops/flux.yaml`](examples/gitops)   | In Secrets you create; nothing secret in Git       |
| Argo CD               | [`examples/gitops/argocd.yaml`](examples/gitops) | In Secrets you create; nothing secret in Git       |

Each folder's README says how to install, upgrade and uninstall that way.

**Uninstalling.** `helm uninstall` removes the operator and **keeps** a
Project the chart created, with its environments, so that removing or
reinstalling the chart never deletes production as a side effect.

To remove **everything, production included**, do it while the operator is
still running: it is the one that cleans up. In this order:

```sh
# 1. For every Project (kubectl get projects -A): say that production may
#    go too, then delete the Project. This waits until its previews and
#    production are gone.
kubectl patch project shop -n environments-system --type merge \
  -p '{"spec":{"production":{"removalPolicy":"Delete"}}}'
kubectl delete project shop -n environments-system

# 2. Environments that a Project deleted earlier left running.
kubectl delete environments --all

# 3. Only when "kubectl get environments" shows nothing:
helm uninstall kubernetes-environments -n environments-system
kubectl delete -f chart/crds/
```

Without the first command production is kept, which is what `Retain` is for.
Do not skip ahead: an Environment can only be deleted while the operator
runs, so with the operator gone the last command waits for ever. If that
happened, install the chart again and start from step 1.

The operator runs as a non-root user with a read-only filesystem and no Linux
capabilities. Its permissions are cluster-wide, because it creates
namespaces, and are listed verb by verb, with the reason for each, in
`chart/templates/rbac.yaml`. The operator image also contains a small helper
program that its short-lived pods run (saving a connector's enrollment).

## Building it yourself

You do not need to: every release serves the chart and both images. Build
only to run your own change, from a copy of this source, in the folder this
file is in.

For a kind cluster:

```sh
make docker-build IMG=kubernetes-environments:dev
kind load docker-image kubernetes-environments:dev
helm install kubernetes-environments ./chart \
  --namespace environments-system --create-namespace \
  --set image.repository=kubernetes-environments --set image.tag=dev
```

Add the `project.*` settings from the top of this page to create a Project
with it.

For any other cluster, build under a name in your own registry and push it.
The image is built for the kind of processor your own machine has. On an
Apple Silicon Mac that is ARM, and most cloud clusters are not, so build for
them instead:

```sh
docker build --platform linux/amd64 -t registry.example.com/kubernetes-environments:dev .
docker push registry.example.com/kubernetes-environments:dev
```

Then install with `--set image.repository=registry.example.com/kubernetes-environments --set image.tag=dev`.
If that registry is private, create a login for it in the operator's namespace
first and name it with `--set 'imagePullSecrets[0].name=my-registry'`:

```sh
kubectl create namespace environments-system
kubectl create secret docker-registry my-registry -n environments-system \
  --docker-server=registry.example.com --docker-username=<user> --docker-password=<token>
```

Everything the operator runs itself (connectors and their helpers) is
pulled with that login too. Your services are not; see
[Private images](#private-images) for those.

This builds the operator only. The connector image is published at
`ghcr.io/farther-shore/connector` and is built from Farther Shore's own
source, not from this folder; see _The connector image_ in
[docs/connection.md](docs/connection.md).

## Extending it

Anything that must happen for an environment before its services start is a
**phase**. The ones above are built in; your own plug in the same way,
without changes to the controllers. See [docs/phases.md](docs/phases.md).

## Developing

```sh
make generate manifests   # after changing api/
make lint                 # go vet and gofmt
make test                 # unit tests and integration tests against a local control plane (about 12 minutes)
make e2e                  # the whole thing on a throwaway kind cluster
```

Farther Shore develops the operator in its own repository and releases it
from there. A release publishes the operator image, the connector image and
the chart under one version, then copies this source to
[`farther-shore/kubernetes-environments`](https://github.com/farther-shore/kubernetes-environments)
and tags it `v<version>`. `release.json`, and `version` and `appVersion` in `chart/Chart.yaml`,
must all say the version; a test fails when they differ.

| Path                                                                     | What                                                                                                                   |
| ------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------- |
| `api/v1alpha1`                                                           | The `Project`, `Environment`, `DatabaseBinding` and `Stack` types                                                      |
| `internal/stack`, `internal/safetemplate`                                | Parsing, validating, templating and comparing stack files; the limited templates                                       |
| `internal/netguard`                                                      | Which addresses the operator will send a token to                                                                      |
| `internal/metricsauth`                                                   | Who may read the metrics                                                                                               |
| `internal/source`                                                        | The Git host interface and its GitHub implementation                                                                   |
| `internal/controller`                                                    | The Project and Environment controllers                                                                                |
| `phase`                                                                  | The extension seam and helpers for writing phases; `phase/example` is a worked example                                 |
| `phase/database`, `phase/connection`, `phase/gateway`                    | The built-in phases. Everything the operator knows about the connector's commands is in `phase/connection/contract.go` |
| `internal/dbprovider`                                                    | The Neon and Supabase API clients                                                                                      |
| `internal/helper`, `cmd/helper`                                          | The helper program the operator's short-lived pods run                                                                 |
| `chart`                                                                  | The Helm chart, CRDs included                                                                                          |
| `test/fakegit`, `test/fakedb`, `test/fakeplatform`, `test/fakeconnector` | Fakes the tests use instead of the Git host, the database providers, the Farther Shore API and the connector           |
| `examples`                                                               | Ready-to-edit Projects for each phase                                                                                  |
| `test/e2e`, `hack/e2e.sh`                                                | The end-to-end test                                                                                                    |

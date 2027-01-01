# Databases (`database` phase)

Every environment should talk to **its own** database: production to the real
one, each preview to a copy that can be thrown away. Providers such as Neon
and Supabase call such a copy a _branch_.

This phase finds (or creates) the branch that belongs to an environment and
writes its connection details into a Secret in the environment's namespace.
Every service of the stack then gets those values as environment variables.
Until the Secret exists, nothing of the environment is deployed.

You describe the database once, in a `DatabaseBinding` next to the Project,
and point the Project at it:

```yaml
apiVersion: environments.farthershore.com/v1alpha1
kind: DatabaseBinding
metadata: { name: orders, namespace: environments-system }
spec:
  provider: neon
  credentialsSecretRef: { name: neon-api-key } # key "token" by default
  neon: { projectID: quiet-forest-123456, database: app, role: app }
  previews: { create: true }
---
# in the Project
spec:
  phases:
    database:
      bindingRef: { name: orders }
```

A Project finds bindings, and a binding finds its Secrets, **only in their own
namespace**. A Project in another namespace cannot use this binding.

## Phase settings (`spec.phases.database`)

| Field             | Meaning                                                                                                                                                                                                       |
| ----------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `bindingRef.name` | The `DatabaseBinding` to use.                                                                                                                                                                                 |
| `bindings`        | More bindings, for services with more than one database: `[{name: analytics, prefix: ANALYTICS_}]`. `prefix` is put in front of every variable name of that binding. Each binding needs its own `secretName`. |

## `DatabaseBinding` settings

| Field                                          | Meaning                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| ---------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `provider`                                     | `neon`, `supabase` or `static`.                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `credentialsSecretRef`                         | `{name, key}` of a Secret in the binding's namespace holding the provider's API token (`key` defaults to `token`). Not used by `static`.                                                                                                                                                                                                                                                                                                                       |
| `secretName`                                   | Name of the Secret written into each environment. Default `database`. The phase writes this Secret whole and only ever writes one it made itself: a Secret of that name made by a person, or a project secret of that name, is left alone and the phase fails with a message that names it.                                                                                                                                                                    |
| `keys`                                         | Rename the variables: `{url: POSTGRES_URL, directURL: "-"}`. The names on the left are fixed: `url`, `directURL`, `supabaseURL`, `jwtSecret`. `"-"` leaves one out.                                                                                                                                                                                                                                                                                            |
| `neon.projectID`, `neon.database`, `neon.role` | Which Neon project, and the database and role inside every branch. Changing the project moves every preview to a new branch there; the branches the operator created in the earlier project are deleted there once the new ones are ready (see _Changing where the branches are_).                                                                                                                                                                             |
| `supabase.projectRef`                          | The main Supabase project's reference (the id in its URL).                                                                                                                                                                                                                                                                                                                                                                                                     |
| `production.branch`                            | Neon: the branch production uses. Default `main`.                                                                                                                                                                                                                                                                                                                                                                                                              |
| `production.pooled`, `previews.pooled`         | Neon: use the pooled connection string as `DATABASE_URL`. Default `true`.                                                                                                                                                                                                                                                                                                                                                                                      |
| `production.secretRef`                         | A Secret in the binding's namespace copied as it is. **Required for `supabase` and `static`.**                                                                                                                                                                                                                                                                                                                                                                 |
| `previews.branchTemplate`                      | The provider branch of a preview. Neon default `preview/{{.Environment}}` (the environment's name, such as `shop-pr-12`); Supabase, which matches on the Git branch, `{{.Branch}}`. Values: `.Environment`, `.Project`, `.PullRequest`, `.Branch`, `.Commit`. Projects that share a provider project need names that differ between them (see _Neon_). A preview whose name comes out as production's branch, or as the provider's default branch, is refused. |
| `previews.create`                              | `true`: the operator creates the branch when it does not exist and deletes it with the preview. Default `false`: the operator waits for the branch something else creates (the provider's own Git integration, your CI) and never deletes it.                                                                                                                                                                                                                  |
| `previews.parent`                              | Neon: the branch a created branch starts from. Default: the project's default branch.                                                                                                                                                                                                                                                                                                                                                                          |
| `previews.secretRef`                           | `static` only: a Secret copied into every preview.                                                                                                                                                                                                                                                                                                                                                                                                             |
| `environments`                                 | The database of each long-lived environment of the Project: `[{name: staging, branch: staging}]`, or `secretRef` for a Secret copied as it is, with any provider. See _Long-lived environments_.                                                                                                                                                                                                                                                               |

## What each provider gives your services

| Provider              | Variables (defaults)                                                                |
| --------------------- | ----------------------------------------------------------------------------------- |
| `neon`                | `DATABASE_URL` (pooled) and `DATABASE_URL_UNPOOLED` (direct; use it for migrations) |
| `supabase` previews   | `DATABASE_URL`, `SUPABASE_URL`, `SUPABASE_JWT_SECRET` of the preview's branch       |
| `supabase` production | whatever is in `production.secretRef`                                               |
| `static`              | whatever is in the Secret you name                                                  |

### Neon

```yaml
spec:
  provider: neon
  credentialsSecretRef: { name: neon-api-key }
  neon: { projectID: quiet-forest-123456, database: app, role: app }
  production: { branch: main }
  previews:
    create: true # or leave false and let Neon's Git integration create branches
    branchTemplate: "preview/{{.Environment}}" # the default
```

**One Neon project for several Projects.** A preview's branch is named after
its environment (`preview/shop-pr-12`), which no other preview in the
cluster has, so Projects can keep their previews in one Neon project. If you
set `branchTemplate` yourself, keep the Project in the name
(`{{.Environment}}` or `{{.Project}}`): pull requests of two repositories
have the same numbers, and `preview/pr-{{.PullRequest}}` would give both
Projects' pull request 12 **the same database**, which the first of them to
close then deletes. The operator adopts a branch that already exists under
the wanted name without asking whose it is; that is how it works with
branches your CI or the provider's Git integration creates.

A preview that already has its branch under the earlier default,
`preview/pr-<n>`, keeps it until it is deleted.

Create the token Secret with
`kubectl create secret generic neon-api-key -n environments-system --from-literal=token=<Neon API key>`.

### Supabase

```yaml
spec:
  provider: supabase
  credentialsSecretRef: { name: supabase-access-token }
  supabase: { projectRef: abcdefghijklmnopqrst }
  production:
    secretRef: { name: supabase-production } # you fill this in: DATABASE_URL, SUPABASE_URL, ...
```

Supabase creates a branch for a pull request itself once its Git integration
is on; the operator finds that branch by pull request number (or Git branch)
and waits until it is healthy. A branch that carries another pull request's
number is never taken, whatever its Git branch is called. A pull request
from a **fork** is found by its number only: the fork's author chooses the
name of its Git branch, so with `previews.create` the operator creates and
looks for `fork/pr-<n>/<branch>` instead of the bare name. A main project's database password cannot be
read back from Supabase, which is why production's values come from a Secret
you create.

### Static

No provider API at all: one Secret for production, one shared by every
preview.

```yaml
spec:
  provider: static
  production: { secretRef: { name: db-production } }
  previews: { secretRef: { name: db-previews } }
```

### Long-lived environments

An environment in the Project's `spec.environments`, such as staging, keeps
its data, so **you** create its database once and the operator only uses it.
It never creates that branch, and never deletes it, also not when the
environment goes.

```yaml
spec:
  environments:
    - { name: staging, branch: staging } # or secretRef: { name: db-staging }
```

| Provider   | Without an entry                                              |
| ---------- | ------------------------------------------------------------- |
| `neon`     | the Neon branch called like the environment (`staging`)       |
| `supabase` | the Supabase branch of the Git branch the environment follows |
| `static`   | nothing: the phase says to add a `secretRef`                  |

Production's branch is refused, and so is a preview whose branch would be
that of such an environment. To have previews start with staging's data
instead of production's, set `previews.parent: staging` (Neon).

## Behaviour

- **Not there yet is not a failure.** While a branch does not exist or is
  still being set up, the phase is not ready, says so in plain words, and asks
  again: every few seconds while the provider is busy, every 30 seconds while
  it waits for a branch something else creates, and less often (up to every
  5 minutes) once that has gone on for a long time.
- **Rotation.** The operator re-reads the connection details every few
  minutes and whenever the environment changes. When they change, the Secret
  is updated and the services are restarted with the new values, one replica
  at a time.
- **Rate limits and outages.** Every request has a timeout. When the provider
  says "slow down", the operator waits as long as it was told to. When the
  provider cannot be reached, a Secret that already exists stays as it is.
- **Secrecy.** Connection strings, passwords and tokens are written to the
  Secret and nowhere else: not to logs, statuses, events or pull requests.
- **A preview branch is a copy, data included.** Depending on the provider,
  a preview branch may contain a copy of production data: a Neon branch
  starts with everything its parent branch holds. A preview runs the code of
  a pull request, which can read all of it. Set `previews.parent` to a branch
  without real customer data if pull request authors should not see
  production's. See [security.md](security.md).
- **Nothing is created without a record.** Before the operator asks the
  provider for a branch it writes down, on the Environment, that it is about
  to. If the provider creates the branch but the answer never arrives, or
  the operator is restarted in between, the branch is still known to be the
  operator's and is deleted with the preview. If the provider clearly refuses,
  the record is taken back: a branch of that name that somebody creates
  later is theirs, and is not deleted. The record survives the
  environment's namespace being deleted by hand.
- **Changing `branchTemplate`** gives existing previews another branch. The
  branches the operator had created for them under the old name are deleted
  once the new ones are in use.
- **Where the provider's API is.** `apiURL` must be a public `https`
  address unless the chart's `apiURLs.allowedHosts` lists it: the operator
  sends the provider token there.
- **Deleting a preview deletes only what the operator created.** A branch it
  created (`previews.create: true`) is deleted with the preview, and also
  when the `database` phase is taken out of the Project. A branch
  something else created is left alone, and so is production's, always. If a
  created branch cannot be deleted (the binding or its token is gone, the
  provider refuses), the preview is still deleted and the pull request says
  which branch to delete by hand.

## Changing where the branches are

The operator remembers, for each branch it created, the provider and the
project it created it in. When you change `neon.projectID` or
`supabase.projectRef`, every preview gets a branch in the new project, and
the branch the operator created in the earlier project is deleted **there**,
with the binding's token, once the preview has its new one (or when the
preview is deleted, whichever comes first).

If that is not possible, because the token cannot reach the earlier project
any more, or because `provider` itself was changed, the branch is reported
instead of forgotten: at once as a warning event on the Environment
(`DatabaseBranchLeft`), and on the pull request when the preview is deleted.
Delete it at the provider.

## Messages you may see

| Message                                                                                                                                                                                                                                                                                   | What to do                                                                                                                                                                                        |
| ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `waiting for DatabaseBinding "orders" in namespace "environments-system"`                                                                                                                                                                                                                 | Create the binding in the Project's namespace.                                                                                                                                                    |
| `waiting for Secret "neon-api-key" in namespace "..." to hold the provider's API token under the key "token"`                                                                                                                                                                             | Create the Secret, or fix `credentialsSecretRef`.                                                                                                                                                 |
| `waiting for Neon branch "preview/shop-pr-12"`                                                                                                                                                                                                                                            | `previews.create` is off and nothing has created the branch yet.                                                                                                                                  |
| `Neon is still setting up branch "preview/shop-pr-12"`, `waiting for Neon to finish setting up branch "preview/shop-pr-12"`                                                                                                                                                               | Nothing to do.                                                                                                                                                                                    |
| `waiting for Supabase branch for pull request #12`                                                                                                                                                                                                                                        | Supabase's Git integration has not created the branch yet (or is off).                                                                                                                            |
| `Supabase branch for pull request #12 is not available yet`, `Supabase has not given out connection details for the branch for pull request #12 yet`                                                                                                                                      | Nothing to do; the branch is being set up.                                                                                                                                                        |
| `waiting for Secret "db-production" in namespace "..."`                                                                                                                                                                                                                                   | Create the Secret named in `secretRef`.                                                                                                                                                           |
| `Neon project "..." was not found: check the project id and that the API key may use it`                                                                                                                                                                                                  | As it says.                                                                                                                                                                                       |
| `database "orders": the provider refused the request: ...`                                                                                                                                                                                                                                | Usually a wrong or expired token. Tried again every two minutes.                                                                                                                                  |
| `database "orders": the provider could not be reached; trying again`                                                                                                                                                                                                                      | Nothing to do unless it stays.                                                                                                                                                                    |
| `DatabaseBinding "orders": apiURL "..." cannot be used: ...`                                                                                                                                                                                                                              | The address is not a public `https` one. Fix it, or allow the host in the chart's `apiURLs.allowedHosts`.                                                                                         |
| `database "orders": the preview's branch would be "main", which is production's; ...`                                                                                                                                                                                                     | Choose a `previews.branchTemplate` that only previews can match. The author of a pull request chooses its Git branch's name, so `{{.Branch}}` alone is not safe with Neon; `{{.Environment}}` is. |
| `invalid configuration: DatabaseBindings "a" and "b" both write Secret "database"; set spec.secretName on one of them`                                                                                                                                                                    | As it says.                                                                                                                                                                                       |
| `Database branch "preview/shop-pr-12" in neon project "quiet-forest-123456", which the operator created for this environment, was not deleted: ... Delete it by hand.` (on the pull request after deletion; as a warning event on the Environment when the binding was pointed elsewhere) | Delete the branch at the provider.                                                                                                                                                                |
| `database "orders": Secret "database" in namespace "shop-pr-12" was not written by the operator's database phase and is left as it is. ...`                                                                                                                                               | Something else owns a Secret of that name. Set `spec.secretName` of the binding to another name, or remove that Secret.                                                                           |
| `invalid configuration: DatabaseBinding "orders" writes Secret "database", which is also the name of a project secret; ...`                                                                                                                                                               | Rename one of the two.                                                                                                                                                                            |

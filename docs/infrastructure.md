# Infrastructure your own Terraform or OpenTofu creates

Services usually need things that live outside the cluster: a queue, a
bucket, a cache. **The operator never creates those and never runs your
infrastructure code.** You write the code and apply it yourself, from your
laptop or from CI, the way you already do. The only thing the operator has
to learn is the result: the addresses and names your services need.

Those are handed over in Kubernetes **Secrets**, and each service says which
values it wants. There is nothing to turn on in the Project for this: it is
how [secrets](../README.md#secrets) work for every value.

Nothing here assumes one service, one folder of infrastructure code or one
Secret. The examples use a repository with three services and two separate
pieces of infrastructure code, to show how they are kept apart:

| Service  | Needs                                  |
| -------- | -------------------------------------- |
| `api`    | the queue's address, the upload bucket |
| `worker` | the queue's address                    |
| `web`    | nothing                                |

Every `terraform` command works the same with `tofu`.

## How a value reaches a service

1. Your infrastructure code writes what it created into a Secret, one key
   per value (`QUEUE_URL`, `UPLOADS_BUCKET`).
2. In the stack file, each service lists the names it wants in `secretEnv`:

   ```yaml
   # deploy/stack.yaml
   services:
     - name: api
       image: "ghcr.io/acme/shop-api:{{ .Commit }}"
       port: 9000
       secretEnv: [QUEUE_URL, UPLOADS_BUCKET]
     - name: worker
       type: worker
       image: "ghcr.io/acme/shop-worker:{{ .Commit }}"
       secretEnv: [QUEUE_URL]
     - name: web
       image: "ghcr.io/acme/shop-web:{{ .Commit }}"
       port: 8080
   ```

3. The operator gives each service's container exactly the names it listed.
   `worker` does not get `UPLOADS_BUCKET`, and `web` gets nothing.

A Secret can be in one of two places. The operator looks in them in this
order and takes the first value it finds:

| Where the Secret is                                                                  | Who gets it                                                    | Use it for                                   |
| ------------------------------------------------------------------------------------ | -------------------------------------------------------------- | -------------------------------------------- |
| In an environment's own namespace, **named like the service** (`api`, `worker`)      | That one service, in that one environment                      | Something made for one environment only      |
| Next to the Project, and listed under `spec.secrets` with the environments it is for | Every service of those environments that lists one of its keys | Production, staging, and what previews share |

There can be as many listed Secrets as you like: one for each folder of
infrastructure code, one for each team. When two of them hold the same key,
the one listed first wins, so give keys distinct names.

**What happens while a value is missing.** The service that asks for it is
not started; the other services are. The environment shows `SecretsMissing`
with the exact names, the pull request says the same, and the operator looks
again every 30 seconds. So the order does not matter: apply your
infrastructure before or after the environment appears.

**What happens when a value changes.** The services that use it are
restarted with the new value within about five minutes. Nothing else is.

## Recipe 1: production and staging

Each piece of infrastructure code writes one Secret **next to the Project**
(in the namespace the Project is in, `environments-system` in these
examples), with the `kubernetes_secret_v1` resource:

```hcl
# infra/queue/outputs.tf: the queue, applied once for each environment
variable "environment" {
  description = "production or staging"
  type        = string
}

resource "kubernetes_secret_v1" "outputs" {
  metadata {
    name      = "shop-queue-${var.environment}"
    namespace = "environments-system" # where the Project is
  }

  data = {
    QUEUE_URL = aws_sqs_queue.orders.url
  }
}
```

```hcl
# infra/storage/outputs.tf: the buckets, another folder with its own state
resource "kubernetes_secret_v1" "outputs" {
  metadata {
    name      = "shop-storage-${var.environment}"
    namespace = "environments-system"
  }

  data = {
    UPLOADS_BUCKET = google_storage_bucket.uploads.name
  }
}
```

The folder names are yours; the operator never reads them. Apply each for
each environment, from a laptop or from CI:

```sh
cd infra/queue
terraform workspace select -or-create production
terraform apply -var environment=production
```

Then say once, in the Project, which environment gets which Secret:

```yaml
spec:
  environments:
    - { name: staging, branch: staging }
  secrets:
    - name: queue-production # the name of the copy inside the environment
      secretRef: { name: shop-queue-production }
      environments: [production]
    - name: storage-production
      secretRef: { name: shop-storage-production }
      environments: [production]
    - name: queue-staging
      secretRef: { name: shop-queue-staging }
      environments: [staging]
    - name: storage-staging
      secretRef: { name: shop-storage-staging }
      environments: [staging]
```

A complete Project is in
[`examples/infrastructure.yaml`](../examples/infrastructure.yaml), and the
Terraform side in
[`examples/terraform/outputs-secret.tf.example`](../examples/terraform/outputs-secret.tf.example).

Things worth knowing:

- Whoever runs `terraform apply` needs to reach the cluster, and may write
  Secrets in the Project's namespace. It needs no access to the
  environments' namespaces.
- Terraform keeps what it wrote in its state, so the state holds these
  values. Keep it somewhere private.
- A listed Secret goes to production only unless its `environments` says
  otherwise. Production's is never given to staging or to a preview.
- Do not name a copy like one of your services, or like something the
  operator keeps (`connector`, or a name beginning with `connector-`,
  `connection-`, `image-pull-` or `reference-`).

## Recipe 2: previews that share staging's infrastructure

This is the common case, and it needs **nothing per pull request**. Say that
previews take their values from staging:

```yaml
spec:
  previews:
    reference: staging
```

Every preview then finds `QUEUE_URL` and `UPLOADS_BUCKET` where staging has
them, and its services get the names they list, as in staging. Nothing runs
when a pull request opens or closes, and nothing is left behind.

Two things follow from sharing:

- The code of every pull request that gets a preview can read staging's
  values and use staging's queue and bucket. Keep nothing in staging that
  the authors of pull requests may not touch.
- Pull requests from **forks** take nothing from staging. Their services
  that ask for a value wait for it.

Without a staging environment, list `preview` on a Secret made for previews
instead: `environments: [preview]` hands it to every preview.

## Recipe 3: something of its own for one pull request

When a pull request needs a resource of its own (its own bucket, say), your
CI creates it when the pull request opens and destroys it when it closes.
The operator has no part in that; CI only has to leave the values where the
preview finds them.

**Where.** A preview lives in a namespace named after the Project and the
pull request's number: `shop-pr-12` for Project `shop` and pull request 12.
(If the Project is in another namespace than the operator, the name has a
short extra part; `kubectl get environments` shows the real one.) In that
namespace, a Secret **named like a service** gives that service its values.
A value found there wins over staging's, so the pull request gets its own
bucket and still shares everything else.

**The namespace is the operator's.** It appears a few seconds after the pull
request opens. Wait for it; never create it yourself, because the operator
does not take over a namespace it did not make.

A sketch for GitHub Actions, with one Terraform workspace per pull request:

```yaml
# .github/workflows/preview-infrastructure.yml
name: Preview infrastructure
on:
  pull_request:
    types: [opened, reopened, synchronize, closed]

# One run at a time for each pull request, so an apply and a destroy never overlap.
concurrency: preview-infrastructure-${{ github.event.number }}

env:
  NAMESPACE: shop-pr-${{ github.event.number }}
  WORKSPACE: pr-${{ github.event.number }}

jobs:
  apply:
    # Not for forks: they get no cloud or cluster credentials.
    if: github.event.action != 'closed' && github.event.pull_request.head.repo.full_name == github.repository
    runs-on: ubuntu-latest
    defaults:
      run:
        working-directory: infra/preview-storage # any folder of yours
    steps:
      - uses: actions/checkout@v4
      - uses: hashicorp/setup-terraform@v3
        with:
          terraform_wrapper: false
      # ... sign in to your cloud and to the cluster here ...
      - run: terraform init
      - run: terraform workspace select -or-create "$WORKSPACE"
      - run: terraform apply -auto-approve -var name="$NAMESPACE"
      - name: Hand the values to the services that need them
        run: |
          bucket="$(terraform output -raw uploads_bucket)"
          kubectl wait --for=create "namespace/$NAMESPACE" --timeout=180s
          # Only api uses the bucket. A second service would get its own
          # Secret, named like it, with the values it needs.
          kubectl -n "$NAMESPACE" create secret generic api \
            --from-literal=UPLOADS_BUCKET="$bucket" \
            --dry-run=client -o yaml | kubectl apply -f -

  destroy:
    if: github.event.action == 'closed' && github.event.pull_request.head.repo.full_name == github.repository
    runs-on: ubuntu-latest
    defaults:
      run:
        working-directory: infra/preview-storage
    steps:
      - uses: actions/checkout@v4
      - uses: hashicorp/setup-terraform@v3
      # ... sign in to your cloud here ...
      - run: terraform init
      - run: terraform workspace select -or-create "$WORKSPACE"
      - run: terraform destroy -auto-approve -var name="$NAMESPACE"
      - run: terraform workspace select default && terraform workspace delete "$WORKSPACE"
```

What to expect:

- **The Secret arrives after the preview started.** That is fine. With a
  reference environment, `api` first runs with staging's bucket, and is
  restarted with its own within about five minutes of the Secret appearing.
  Without one, `api` waits (the pull request says for which names) and
  starts within 30 seconds of the Secret appearing. `worker` and `web` are
  not held up either way.
- **Closing the pull request.** The operator deletes the preview's namespace,
  and the Secret with it. Your `destroy` job removes the cloud resource. The
  two do not depend on each other and can happen in either order.
- **A preview that was not created** (a pull request waiting for a
  maintainer's label, or one without the label the Project requires) has no
  namespace, so the `kubectl wait` step fails after its timeout. Give the
  job the same condition as the Project if you use one.
- **CI needs cluster access here**, which the operator itself does not need.
  Give it an account that may only write Secrets in preview namespaces.
- `kubectl wait --for=create` needs kubectl 1.31 or newer, and
  `workspace select -or-create` Terraform 1.4 or OpenTofu 1.6 or newer.

## What the operator does not do

- It does not run `plan`, `apply` or `destroy`, and holds no cloud
  credentials and no state.
- It does not destroy anything when an environment is deleted. What your
  code created is yours to remove.
- It does not wait for your pipeline before deleting a preview.

## Messages

| You see                                                                              | It means                                                                                                       |
| ------------------------------------------------------------------------------------ | -------------------------------------------------------------------------------------------------------------- |
| `service "api" needs QUEUE_URL: add them to a Secret named "api" in namespace "..."` | No Secret the environment has holds that key yet. Apply the infrastructure, or list its Secret in the Project. |
| `project secret "...": Secret "..." does not exist in namespace "..."`               | A Secret listed under `spec.secrets` is not there yet. The operator looks again every 30 seconds.              |
| `the name is one the operator uses for its own Secrets`                              | Give the entry under `spec.secrets` another `name`.                                                            |

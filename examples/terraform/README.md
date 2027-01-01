# Installing with Terraform or OpenTofu

Installs the operator and a repository's first Project with the `helm`
provider. Copy this folder into your infrastructure repository. Every
`terraform` command below works the same with `tofu`.

| File                                                     | What it is                                                                   |
| -------------------------------------------------------- | ---------------------------------------------------------------------------- |
| [`main.tf`](main.tf)                                     | The providers and the chart, with the chart values people change most        |
| [`variables.tf`](variables.tf)                           | What you pass in                                                             |
| [`database.tf.example`](database.tf.example)             | Optional: a [database per preview](../../docs/database.md)                   |
| [`database-binding.yaml`](database-binding.yaml)         | The DatabaseBinding that `database.tf.example` applies                       |
| [`outputs-secret.tf.example`](outputs-secret.tf.example) | For your **own** infrastructure code: hands what it created to your services |

## What you need

- Terraform 1.6 or newer, or OpenTofu 1.6 or newer.
- A kubeconfig that reaches the cluster (Kubernetes 1.30 or newer).
- A GitHub token for the repository, with the permissions the
  [main README](../../README.md#five-minute-quickstart) lists.
- The values file that `farthershore kubernetes setup` writes
  (`kubernetes-environments.values.yaml`), next to these files. Without a
  Farther Shore business, write one yourself:

  ```yaml
  project:
    create: true
    repository: { owner: acme, name: shop }
  ```

## Install

```sh
export TF_VAR_github_token=github_pat_...
terraform init
terraform plan -var chart_version=<version>
terraform apply -var chart_version=<version>
```

`<version>` is the release to install, such as `0.1.0`. Put it in a
`terraform.tfvars` file to stop repeating it, together with anything else in
`variables.tf` you want to change:

```hcl
chart_version      = "0.1.0"
production_trigger = "Push"
preview_label      = "preview"
```

Chart values that have no variable go in `local.values` in `main.tf`, in the
shape of the chart's [`values.yaml`](../../chart/values.yaml). A value set
there wins over the same value in the values file.

`terraform init` writes `.terraform.lock.hcl`, which records the provider
versions it chose. This folder ships none, so that you start from current
providers; commit yours.

## What is kept in state

Terraform stores the chart values it applied, so the **state holds the
business's two secret keys and the GitHub token** (and the database
provider's API key, with `database.tf`). Marking them sensitive only keeps
them out of what `plan` prints. Use a state backend that is private and
encrypted, and never commit a state file.

The values file is read at every `plan`, so it has to stay available: keep
it where you keep other secrets, and out of Git. `*.values.yaml`,
`*.tfstate*` and `.terraform/` belong in `.gitignore`.

## A database per preview

Terraform can only plan a `DatabaseBinding` once the cluster knows the kind,
which the chart installs. After the first `apply`:

1. rename `database.tf.example` to `database.tf` and edit the names marked
   `# <-` in `database-binding.yaml`;
2. turn on the `phases` line in `main.tf`;
3. `export TF_VAR_neon_api_key=...` and apply again.

## Your own infrastructure: queues, buckets and the like

The operator never runs Terraform. What your own code creates reaches your
services through a Secret that the same code writes:
[`outputs-secret.tf.example`](outputs-secret.tf.example) is that Secret, to
copy into each folder of your infrastructure code. List each Secret in the
Project (`spec.secrets`, under `project.spec` in `main.tf`), and every
service gets the values it names in the stack file.
[docs/infrastructure.md](../../docs/infrastructure.md) has the whole
recipe, also for previews.

## Upgrading

Helm never updates CRDs on an upgrade, so apply the new version's first,
then change the version:

```sh
helm show crds oci://ghcr.io/farther-shore/charts/kubernetes-environments --version <version> \
  | kubectl apply --server-side -f -
terraform apply -var chart_version=<version>
```

## Uninstalling

```sh
terraform destroy -var chart_version=<version>
```

This removes the operator and **keeps** the Project with its environments,
as `helm uninstall` does. To remove those too, follow the first two steps
under _Uninstalling_ in the [main README](../../README.md#installing-and-upgrading)
while the operator still runs, and destroy afterwards. With `database.tf`,
do that first in any case: a preview deleted after its binding is gone
leaves its database branch behind.

# Examples

Each file is complete: edit the names marked `# <-`, create the Secrets the
comments at the top ask for, and `kubectl apply -f <file>`.

| File                                                 | What it sets up                                                                 |
| ---------------------------------------------------- | ------------------------------------------------------------------------------- |
| [`neon.yaml`](neon.yaml)                             | A Neon database branch per preview                                              |
| [`staging.yaml`](staging.yaml)                       | A staging environment that previews take their secret values from               |
| [`supabase.yaml`](supabase.yaml)                     | A Supabase branch per preview                                                   |
| [`infrastructure.yaml`](infrastructure.yaml)         | Queues and buckets your own Terraform or OpenTofu creates, for several services |
| [`private-connection.yaml`](private-connection.yaml) | A private connection for production and for previews                            |
| [`several-businesses.yaml`](several-businesses.yaml) | Two businesses of one organisation, each served through its own private network |

Previews run the code of pull requests. The examples give previews nothing
of production's: where a preview needs a key or credentials of its own, the
file says which Secret to create for it. See
[`docs/security.md`](../docs/security.md).

All of them assume the operator is installed in `environments-system` (see the
README) and that the repository has a `deploy/stack.yaml`. The phases can be
combined in one Project: put the blocks next to each other under
`spec.phases`.

## Installing with infrastructure as code

The operator itself, installed from code instead of by hand:

| Folder                    | What it sets up                                                     |
| ------------------------- | ------------------------------------------------------------------- |
| [`terraform/`](terraform) | The chart and a first Project with Terraform or OpenTofu            |
| [`gitops/`](gitops)       | The chart and a first Project with Argo CD or Flux, keys in Secrets |

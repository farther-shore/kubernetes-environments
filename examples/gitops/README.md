# Installing with Argo CD or Flux

The same install as the `helm install` in the [main README](../../README.md),
kept in Git. The GitHub token and the business's two secret keys are read
from Secrets in the cluster, so no key is committed.

| File                         | For                                                |
| ---------------------------- | -------------------------------------------------- |
| [`flux.yaml`](flux.yaml)     | Flux 2.6 or newer: an OCIRepository, a HelmRelease |
| [`argocd.yaml`](argocd.yaml) | Argo CD: an Application                            |

Edit the names marked `# <-`, create the Secrets below, then commit the file
where Flux or Argo CD reads from. Chart values are explained in the chart's
[`values.yaml`](../../chart/values.yaml).

Both start from the values file that `farthershore kubernetes setup` writes
(`kubernetes-environments.values.yaml`) and from the GitHub token in
`GITHUB_TOKEN`. Delete the values file once its Secrets exist.

```sh
kubectl create namespace environments-system
kubectl -n environments-system create secret generic shop-token \
  --from-literal=token="$GITHUB_TOKEN"
```

## Flux

Flux reads chart values from a Secret, so the values file goes in as it is:

```sh
kubectl -n environments-system create secret generic kubernetes-environments-values \
  --from-file=values.yaml=kubernetes-environments.values.yaml
```

What `flux.yaml` sets under `values` wins over the same value in the Secret.
To upgrade, change `ref.tag`: the HelmRelease updates the CRDs as well. A
changed Secret is picked up at the HelmRelease's next interval, or at once
with `flux reconcile helmrelease kubernetes-environments -n environments-system`.

Deleting the HelmRelease removes the operator and keeps the Project with its
environments, as `helm uninstall` does.

## Argo CD

Argo CD cannot read chart values from a Secret, so `argocd.yaml` carries the
values that are not secret (copy the repository, the business's slug and any
`project.spec` from the values file) and names one Secret per key. Create
those from the values file, here with [`yq`](https://github.com/mikefarah/yq):

```sh
kubectl -n environments-system create secret generic shop-business-key \
  --from-literal=FS_SECRET_KEY="$(yq '.project.business.key' kubernetes-environments.values.yaml)"
kubectl -n environments-system create secret generic shop-business-preview-key \
  --from-literal=FS_SECRET_KEY="$(yq '.project.business.previewKey' kubernetes-environments.values.yaml)"
```

To upgrade, change `targetRevision`: Argo CD applies the chart's CRDs with
everything else.

Argo CD does not follow Helm's "keep" annotation on the Project. The
Application has no deletion finalizer, so deleting it leaves everything
running. Do not add `resources-finalizer.argocd.argoproj.io` unless deleting
the Application should delete the Project, and with it every preview.

## Removing everything

Follow _Uninstalling_ in the [main README](../../README.md#installing-and-upgrading)
while the operator still runs, then delete the HelmRelease or the
Application.

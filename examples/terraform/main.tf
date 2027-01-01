# Installs the environments operator and a repository's first Project with
# Terraform or OpenTofu. See README.md in this folder.

terraform {
  required_version = ">= 1.6"

  required_providers {
    helm = {
      source  = "hashicorp/helm"
      version = "~> 3.0"
    }
    kubernetes = {
      source  = "hashicorp/kubernetes"
      version = "~> 3.0"
    }
  }
}

# Both providers reach the cluster the way kubectl does. Replace this with
# your cluster's own credentials (host, certificate, exec) if you have them
# in the same configuration.
provider "helm" {
  kubernetes = {
    config_path    = var.kubeconfig
    config_context = var.kube_context
  }
}

provider "kubernetes" {
  config_path    = var.kubeconfig
  config_context = var.kube_context
}

locals {
  # Chart values set here win over the same value in var.values_file. Every
  # value is explained in the chart's values.yaml.
  values = {
    # How often projects ask the Git host for changes; as low as 1s.
    defaultPollInterval = var.poll_interval

    project = {
      production = {
        # Release: production runs the newest published GitHub release.
        # Push: production runs the newest commit of its branch.
        trigger = var.production_trigger
      }

      # Anything else of the Project's spec. All of it is optional.
      spec = {
        previews = {
          # Only pull requests with this label get a preview. Empty: all do.
          requireLabel = var.preview_label
          # Deploy only the services a pull request affects.
          focused = false
          # Replicas of every service in a preview, and what one preview
          # may use in all.
          overrides = {
            replicas = 1
            # resourceQuota = { "limits.memory" = "4Gi" }
          }
        }
        # With database.tf: every preview gets a database of its own.
        # phases = { database = { bindingRef = { name = "orders" } } }
      }
    }
  }
}

resource "helm_release" "kubernetes_environments" {
  name             = "kubernetes-environments"
  repository       = "oci://ghcr.io/farther-shore/charts"
  chart            = "kubernetes-environments"
  version          = var.chart_version
  namespace        = "environments-system"
  create_namespace = true

  values = [
    # Written by `farthershore kubernetes setup`: the repository, the
    # business and its two secret keys.
    sensitive(file(var.values_file)),
    yamlencode(local.values),
  ]

  set_sensitive = [
    { name = "project.token", value = var.github_token },
  ]
}

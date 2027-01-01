variable "chart_version" {
  description = "The release of the operator to install, such as 0.1.0."
  type        = string
}

variable "values_file" {
  description = "The values file written by `farthershore kubernetes setup`. It holds secret keys: keep it out of Git."
  type        = string
  default     = "kubernetes-environments.values.yaml"
}

variable "github_token" {
  description = "The GitHub token for the repository."
  type        = string
  sensitive   = true
}

variable "production_trigger" {
  description = "What rolls production out: Release (a published GitHub release) or Push (a merge)."
  type        = string
  default     = "Release"

  validation {
    condition     = contains(["Release", "Push"], var.production_trigger)
    error_message = "production_trigger must be Release or Push."
  }
}

variable "poll_interval" {
  description = "How often projects ask the Git host for changes."
  type        = string
  default     = "10s"
}

variable "preview_label" {
  description = "Only pull requests with this label get a preview. Empty: every pull request does."
  type        = string
  default     = ""
}

variable "kubeconfig" {
  description = "The kubeconfig file that reaches the cluster."
  type        = string
  default     = "~/.kube/config"
}

variable "kube_context" {
  description = "The context in the kubeconfig to use. Null: its current context."
  type        = string
  default     = null
}

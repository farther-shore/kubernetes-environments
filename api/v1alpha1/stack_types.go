package v1alpha1

import corev1 "k8s.io/api/core/v1"

// StackKind is the kind a stack file declares.
const StackKind = "Stack"

// ServiceType says how a service runs.
// +kubebuilder:validation:Enum=web;worker;cron
type ServiceType string

const (
	// ServiceWeb is a long-running process that listens on a port.
	ServiceWeb ServiceType = "web"
	// ServiceWorker is a long-running process with no port.
	ServiceWorker ServiceType = "worker"
	// ServiceCron runs to completion on a schedule.
	ServiceCron ServiceType = "cron"
)

// Stack is the content of a repository's stack file: the services that make
// up one environment.
type Stack struct {
	// +optional
	// +listType=map
	// +listMapKey=name
	Services []Service `json:"services,omitempty"`
	// Environments changes services in preview environments only. The block
	// "pr" applies to every preview. A block with a preview's own name, such
	// as "shop-pr-12", applies to that one and wins over "pr".
	// +optional
	Environments map[string]StackOverride `json:"environments,omitempty"`
}

// OverridePullRequests is the name of the block that applies to every preview.
const OverridePullRequests = "pr"

// StackOverride is what one block under environments changes.
type StackOverride struct {
	// +optional
	// +listType=map
	// +listMapKey=name
	Services []ServiceOverride `json:"services,omitempty"`
}

// ServiceOverride replaces parts of one service. What it leaves out stays as
// the service has it. What decides how a service is reached (type, port,
// public) cannot be changed here: a preview is built like production.
type ServiceOverride struct {
	// Name of a service of the stack.
	Name string `json:"name"`
	// +optional
	Image string `json:"image,omitempty"`
	// +optional
	Command []string `json:"command,omitempty"`
	// +optional
	Args []string `json:"args,omitempty"`
	// Env is added to the service's own env; the same name is replaced.
	// +optional
	Env map[string]string `json:"env,omitempty"`
	// +optional
	// +listType=set
	SecretEnv []string `json:"secretEnv,omitempty"`
	// Replicas wins over the project's previews.overrides.replicas.
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
	// Resources wins over the project's previews.overrides.resources.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	// +optional
	HealthPath string `json:"healthPath,omitempty"`
	// +optional
	Schedule string `json:"schedule,omitempty"`
}

// Service is one process of a stack.
type Service struct {
	// Name is the service's name inside its environment; other services
	// reach it at http://<name>:<port>.
	Name string `json:"name"`
	// Type is web (default), worker or cron.
	// +optional
	Type ServiceType `json:"type,omitempty"`
	// Image is the container image. It is a Go template; see the README for
	// the available values (.Commit, .ShortCommit, .Environment, .Kind,
	// .PullRequest).
	Image string `json:"image"`
	// +optional
	Command []string `json:"command,omitempty"`
	// +optional
	Args []string `json:"args,omitempty"`
	// Port the process listens on. Required for web services.
	// +optional
	Port int32 `json:"port,omitempty"`
	// Public asks for the service to be reachable from outside the cluster
	// when the project has exposure configured. Web services only.
	// +optional
	Public bool `json:"public,omitempty"`
	// Env are plain environment variables. Values are Go templates with the
	// same values as Image plus .Services.<name>.URL and
	// .Services.<name>.PublicURL.
	// +optional
	Env map[string]string `json:"env,omitempty"`
	// SecretEnv names environment variables that must come from a Secret.
	// +optional
	// +listType=set
	SecretEnv []string `json:"secretEnv,omitempty"`
	// WatchPaths are gitignore-style patterns, from the top of the
	// repository, of the files this service is made from. In a preview, a
	// push that changes none of them leaves the service running as it is,
	// and with the project's previews.focused a pull request that changes
	// none of them does not deploy it. Without patterns every change counts.
	// +optional
	WatchPaths []string `json:"watchPaths,omitempty"`
	// Replicas in production (default 1). Previews use the project's
	// previews.overrides.replicas instead.
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	// HealthPath is an HTTP path that answers 2xx when the service is healthy.
	// +optional
	HealthPath string `json:"healthPath,omitempty"`
	// Schedule is a cron expression. Required for cron services.
	// +optional
	Schedule string `json:"schedule,omitempty"`
	// Autoscaling applies in production only.
	// +optional
	Autoscaling *Autoscaling `json:"autoscaling,omitempty"`
	// RelaxedSecurity turns off the limits every container otherwise runs
	// with (no gaining of privileges, no Linux capabilities, the runtime's
	// default system call filter). Only for images that cannot start
	// without them, such as ones that begin as root and then change user.
	// +optional
	RelaxedSecurity bool `json:"relaxedSecurity,omitempty"`
}

// Autoscaling scales a production service on CPU usage.
type Autoscaling struct {
	Min int32 `json:"min"`
	Max int32 `json:"max"`
	// TargetCPU is the average CPU utilisation, in percent of the requested
	// CPU, to hold (default 80).
	// +optional
	TargetCPU int32 `json:"targetCPU,omitempty"`
}

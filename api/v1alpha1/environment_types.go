package v1alpha1

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// EnvironmentKind separates the one production environment from previews.
// +kubebuilder:validation:Enum=Production;Preview;Persistent
type EnvironmentKind string

const (
	KindProduction EnvironmentKind = "Production"
	KindPreview    EnvironmentKind = "Preview"
	// KindPersistent is an environment the Project lists in
	// spec.environments, such as staging. It follows a branch and lives until
	// it is taken off the list.
	KindPersistent EnvironmentKind = "Persistent"
)

// EnvironmentPhase is a one-word summary of an environment.
type EnvironmentPhase string

const (
	PhasePending     EnvironmentPhase = "Pending"
	PhaseDeploying   EnvironmentPhase = "Deploying"
	PhaseReady       EnvironmentPhase = "Ready"
	PhaseDegraded    EnvironmentPhase = "Degraded"
	PhaseTerminating EnvironmentPhase = "Terminating"
)

// Environment condition types.
const (
	// ConditionSourceResolved: the stack to deploy is known and valid.
	ConditionSourceResolved = "SourceResolved"
	// ConditionPhasesReady: every enabled extension phase is ready.
	ConditionPhasesReady = "PhasesReady"
	// ConditionWorkloadsReady: every service is deployed and available.
	ConditionWorkloadsReady = "WorkloadsReady"
	// ConditionExposed: every public service has an outside URL.
	ConditionExposed = "Exposed"
	// ConditionSecretsMissing is True while a service waits for a Secret.
	ConditionSecretsMissing = "SecretsMissing"
	// ConditionTerminating is True while a deleted environment is cleaned
	// up; its message says what the clean-up is waiting for.
	ConditionTerminating = "Terminating"
)

// Reasons of the PhasesReady and Terminating conditions.
const (
	// ReasonPhaseWaiting: a phase is not ready yet and will be looked at again.
	ReasonPhaseWaiting = "Waiting"
	// ReasonPhaseFailed: a phase gave up; a person or a new commit must act.
	ReasonPhaseFailed = "Failed"
	// ReasonFailing, of WorkloadsReady: a service does not come up, or the
	// cluster refused something the environment needs.
	ReasonFailing = "Failing"
)

// ProjectReference names a Project.
type ProjectReference struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// EnvironmentSpec is everything needed to deploy one environment. It is
// self-contained: the stack is inlined, so the object records exactly what
// was deployed for which commit.
//
// An Environment decides which Project's secrets its namespace receives, so
// what ties it to a Project can never change after it was created.
// +kubebuilder:validation:XValidation:rule="self.projectRef == oldSelf.projectRef",message="spec.projectRef cannot be changed; delete the Environment and create another"
// +kubebuilder:validation:XValidation:rule="self.kind == oldSelf.kind",message="spec.kind cannot be changed; delete the Environment and create another"
// +kubebuilder:validation:XValidation:rule="has(self.name) == has(oldSelf.name) && (!has(self.name) || self.name == oldSelf.name)",message="spec.name cannot be changed; delete the Environment and create another"
// +kubebuilder:validation:XValidation:rule="(self.kind == 'Persistent') == (has(self.name) && self.name.size() > 0)",message="spec.name is what the Project calls an environment of kind Persistent; no other kind has it"
// +kubebuilder:validation:XValidation:rule="(has(self.pullRequest) ? self.pullRequest : 0) == (has(oldSelf.pullRequest) ? oldSelf.pullRequest : 0)",message="spec.pullRequest cannot be changed; delete the Environment and create another"
// +kubebuilder:validation:XValidation:rule="(has(self.fork) && self.fork) == (has(oldSelf.fork) && oldSelf.fork)",message="spec.fork cannot be changed; delete the Environment and create another"
type EnvironmentSpec struct {
	ProjectRef ProjectReference `json:"projectRef"`
	Kind       EnvironmentKind  `json:"kind"`
	// Name is what the Project calls the environment in spec.environments,
	// such as "staging". Empty for production and previews.
	// +optional
	Name string `json:"name,omitempty"`
	// +optional
	Branch string `json:"branch,omitempty"`
	// PullRequest is the pull request number of a preview.
	// +optional
	PullRequest int `json:"pullRequest,omitempty"`
	// Commit is the full commit SHA this environment runs.
	Commit string `json:"commit"`
	// Stack is the parsed stack file at Commit.
	// +optional
	Stack Stack `json:"stack,omitempty"`
	// SkippedServices are services of the stack this preview does not run,
	// because its pull request does not affect them.
	// +optional
	// +listType=set
	SkippedServices []string `json:"skippedServices,omitempty"`
	// ServiceCommits names, by service, the earlier commit a service of a
	// preview stays on because nothing it watches has changed since.
	// Every other service runs Commit.
	// +optional
	ServiceCommits map[string]string `json:"serviceCommits,omitempty"`
	// Fork is set on the preview of a pull request that comes from a fork
	// of the repository. Such an environment takes no secret values from the
	// environment previews refer to.
	// +optional
	Fork bool `json:"fork,omitempty"`
}

// Audience is the word a Project uses for the environment where it says who
// gets a secret: "production", "preview", or its name in spec.environments.
func (s *EnvironmentSpec) Audience() SecretAudience {
	switch s.Kind {
	case KindProduction:
		return AudienceProduction
	case KindPersistent:
		return SecretAudience(s.Name)
	}
	return AudiencePreview
}

// Skips reports whether the environment does not run a service of its stack.
func (s *EnvironmentSpec) Skips(service string) bool {
	return slices.Contains(s.SkippedServices, service)
}

// CommitOf is the commit a service of the environment runs.
func (s *EnvironmentSpec) CommitOf(service string) string {
	if commit := s.ServiceCommits[service]; commit != "" {
		return commit
	}
	return s.Commit
}

// EnvironmentStatus is what the operator last observed.
type EnvironmentStatus struct {
	// +optional
	Phase EnvironmentPhase `json:"phase,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Namespace is the namespace this environment owns.
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// NamespaceUID identifies the namespace the operator created for this
	// environment. A namespace of the same name that somebody else made is
	// never used, and never deleted.
	// +optional
	NamespaceUID types.UID `json:"namespaceUID,omitempty"`
	// NamespaceClaim is the SHA-256 of a random token, written down before
	// the namespace is created with that token on it. It lets the operator
	// recognise its namespace after an interruption between the two.
	// +optional
	NamespaceClaim string `json:"namespaceClaim,omitempty"`
	// +optional
	Services []ServiceStatus `json:"services,omitempty"`
	// OrphanedServices were removed from the stack but kept running because
	// the project's removal policy is Retain.
	// +optional
	OrphanedServices []string `json:"orphanedServices,omitempty"`
	// SharedSecrets are the Secrets every service may take values from:
	// copies of the project's secrets and Secrets provided by phases.
	// +optional
	SharedSecrets []string `json:"sharedSecrets,omitempty"`
	// ObservedCommit is the commit the workloads were last rolled out for.
	// +optional
	ObservedCommit string `json:"observedCommit,omitempty"`
	// ShortCommit is ObservedCommit abbreviated, for display.
	// +optional
	ShortCommit string `json:"shortCommit,omitempty"`
	// TeardownNotes are things people should know about how the environment
	// was removed, e.g. that a wait was given up. They are shown on the
	// pull request.
	// +optional
	TeardownNotes []string `json:"teardownNotes,omitempty"`
	// ActivePhases are the phases that have worked on this environment and
	// have not cleaned up since. A phase that is turned off for the Project
	// is asked to clean up as long as it is listed here.
	// +optional
	// +listType=set
	ActivePhases []string `json:"activePhases,omitempty"`
	// PhaseState is what each phase must remember to clean up after itself:
	// the database branch it created, the rules it registered. It is kept here, not in the environment's
	// namespace, so that it survives the namespace being deleted.
	// +optional
	PhaseState map[string]string `json:"phaseState,omitempty"`
}

// ServiceStatus reports one service.
type ServiceStatus struct {
	Name  string `json:"name"`
	Ready bool   `json:"ready"`
	// URL is the outside URL when the service is exposed, otherwise its
	// in-cluster URL. Empty for services without a port.
	// +optional
	URL string `json:"url,omitempty"`
	// Message says why the service is not ready.
	// +optional
	Message string `json:"message,omitempty"`
}

// Environment is one deployed copy of a project's stack, in its own namespace.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=env
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="an Environment name is at most 63 characters because it is also the name of its namespace"
// +kubebuilder:printcolumn:name="Project",type=string,JSONPath=`.spec.projectRef.name`
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.kind`
// +kubebuilder:printcolumn:name="PR",type=integer,JSONPath=`.spec.pullRequest`
// +kubebuilder:printcolumn:name="Commit",type=string,JSONPath=`.status.shortCommit`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Environment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   EnvironmentSpec   `json:"spec"`
	Status EnvironmentStatus `json:"status,omitempty"`
}

// EnvironmentList is a list of Environments.
// +kubebuilder:object:root=true
type EnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Environment `json:"items"`
}

func init() { SchemeBuilder.Register(&Environment{}, &EnvironmentList{}) }

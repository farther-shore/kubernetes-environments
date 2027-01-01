package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// RemovalPolicy says what happens to a production service that is removed
// from the stack file.
// +kubebuilder:validation:Enum=Retain;Delete
type RemovalPolicy string

const (
	// RemovalRetain keeps the service running and labels it orphaned.
	RemovalRetain RemovalPolicy = "Retain"
	// RemovalDelete deletes the service.
	RemovalDelete RemovalPolicy = "Delete"
)

// ProductionTrigger says what rolls production out.
// +kubebuilder:validation:Enum=Release;Push
type ProductionTrigger string

const (
	// TriggerRelease runs the commit of the repository's newest published
	// release. Merging a pull request changes nothing in production.
	TriggerRelease ProductionTrigger = "Release"
	// TriggerPush runs the newest commit of the production branch, so that
	// merging a pull request rolls production out.
	TriggerPush ProductionTrigger = "Push"
)

// ExposureMode says how public services become reachable from outside.
// +kubebuilder:validation:Enum=None;Gateway
type ExposureMode string

const (
	ExposureNone    ExposureMode = "None"
	ExposureGateway ExposureMode = "Gateway"
)

// ProjectSpec describes one Git repository and how to turn it into
// environments.
// +kubebuilder:validation:XValidation:rule="!has(self.previews) || !has(self.previews.reference) || self.previews.reference.size() == 0 || self.previews.reference == 'production' || (has(self.environments) && self.environments.exists(e, e.name == self.previews.reference))",message="previews.reference must be 'production' or the name of an entry in environments"
// +kubebuilder:validation:XValidation:rule="!has(self.secrets) || self.secrets.all(s, s.environments.all(a, a in ['production', 'preview'] || (has(self.environments) && self.environments.exists(e, e.name == a))))",message="secrets[].environments can hold 'production', 'preview' and the names of entries in environments"
// +kubebuilder:validation:XValidation:rule="!has(self.imagePullSecrets) || self.imagePullSecrets.all(s, s.environments.all(a, a in ['production', 'preview'] || (has(self.environments) && self.environments.exists(e, e.name == a))))",message="imagePullSecrets[].environments can hold 'production', 'preview' and the names of entries in environments"
// +kubebuilder:validation:XValidation:rule="!has(self.egress) || self.egress.all(s, s.environments.all(a, a in ['production', 'preview'] || (has(self.environments) && self.environments.exists(e, e.name == a))))",message="egress[].environments can hold 'production', 'preview' and the names of entries in environments"
type ProjectSpec struct {
	Repository Repository `json:"repository"`
	// +optional
	// +kubebuilder:default={}
	Production ProductionSpec `json:"production,omitempty"`
	// Environments are more environments that live on, such as staging, each
	// following a branch of its own. They run the services as production
	// does, with none of what is production's: no secret, key, database,
	// cloud credentials or state. Taking one off the list deletes it.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=10
	Environments []PersistentEnvironment `json:"environments,omitempty"`
	// StackFile is the path of the stack file inside the repository.
	// +optional
	// +kubebuilder:default="deploy/stack.yaml"
	StackFile string `json:"stackFile,omitempty"`
	// PollInterval is how often the Git host is asked for changes. Defaults
	// to the operator's setting (10s). Minimum 1s.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1s')",message="pollInterval must be at least 1s"
	PollInterval *metav1.Duration `json:"pollInterval,omitempty"`
	// +optional
	// +kubebuilder:default={}
	Previews PreviewsSpec `json:"previews,omitempty"`
	// +optional
	// +kubebuilder:default={}
	Exposure ExposureSpec `json:"exposure,omitempty"`
	// Secrets in the Project's namespace that are copied into environment
	// namespaces of this project. Each one says which environments get it;
	// without saying so, a secret reaches production only.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=100
	Secrets []ProjectSecret `json:"secrets,omitempty"`
	// ImagePullSecrets are registry logins, needed when the services' images
	// are private. Each names a Secret in the Project's namespace that was
	// made with "kubectl create secret docker-registry". Like other secrets
	// they reach production only, unless they say otherwise.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=20
	ImagePullSecrets []ImagePullSecret `json:"imagePullSecrets,omitempty"`
	// Egress lists places inside your network that this project's services
	// may connect to: a database in a peered network, a private endpoint of
	// your cloud, an outgoing proxy. Without it a service reaches the other
	// services of its environment, DNS and (unless the operator turns that
	// off) public addresses, and nothing private. Each entry says which
	// environments it is for; without saying so, it is production's only.
	// The operator applies it only when it was told that Projects may widen
	// the network (trustedProjects in the chart's values).
	// +optional
	// +kubebuilder:validation:MaxItems=50
	Egress []EgressRule `json:"egress,omitempty"`
	// Namespace holds labels and annotations for the namespaces of this
	// project's environments: a cost centre, a service mesh's switch, the
	// project of a platform. The operator's own labels cannot be replaced.
	// Applied only when the operator was told that Projects may do this
	// (trustedProjects in the chart's values).
	// +optional
	Namespace *NamespaceMetadata `json:"namespace,omitempty"`
	// Business ties the project to one Farther Shore business. Its secret
	// key is what the connection phase registers with, and it is given to
	// services that list FS_SECRET_KEY in secretEnv. Previews never get the
	// production key: they get the key previewSecretKeyRef names, or none.
	// +optional
	Business *BusinessSpec `json:"business,omitempty"`
	// Phases holds free-form configuration for extension phases, keyed by
	// phase name. See docs/phases.md.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	Phases map[string]runtime.RawExtension `json:"phases,omitempty"`
}

// Repository locates the Git repository.
type Repository struct {
	// Provider is the Git host. Only "github" is supported.
	// +optional
	// +kubebuilder:validation:Enum=github
	// +kubebuilder:default=github
	Provider string `json:"provider,omitempty"`
	Owner    string `json:"owner"`
	Name     string `json:"name"`
	// APIURL is the base URL of the Git host's REST API. It must be an
	// https URL without a query, and must not point into the cluster or at
	// a private address unless the operator was told to allow that host.
	// +optional
	// +kubebuilder:default="https://api.github.com"
	APIURL string `json:"apiURL,omitempty"`
	// CredentialsSecretRef points at a Secret, in the Project's namespace,
	// holding an access token for the repository.
	CredentialsSecretRef SecretKeyRef `json:"credentialsSecretRef"`
}

// SecretKeyRef selects one key of a Secret.
type SecretKeyRef struct {
	Name string `json:"name"`
	// +optional
	// +kubebuilder:default=token
	Key string `json:"key,omitempty"`
}

// BusinessSpec names a Farther Shore business and where its secret key is.
type BusinessSpec struct {
	// Slug of the business, as shown in the Farther Shore dashboard.
	// +optional
	Slug string `json:"slug,omitempty"`
	// SecretKeyRef points at a Secret, in the Project's namespace, holding
	// the business's secret key (FS_SECRET_KEY).
	SecretKeyRef BusinessKeyRef `json:"secretKeyRef"`
	// PreviewSecretKeyRef points at a Secret, in the Project's namespace,
	// holding the secret key every environment but production uses: a key of a test business, or one
	// limited to preview environments. Code from any pull request that gets
	// a preview can read it. Without it previews get no key at all.
	// +optional
	PreviewSecretKeyRef *BusinessKeyRef `json:"previewSecretKeyRef,omitempty"`
}

// BusinessKeyRef selects the key of a Secret that holds FS_SECRET_KEY.
type BusinessKeyRef struct {
	Name string `json:"name"`
	// +optional
	// +kubebuilder:default=FS_SECRET_KEY
	Key string `json:"key,omitempty"`
}

// ProductionSpec configures the production environment.
type ProductionSpec struct {
	// Enabled says whether this cluster runs production. Set it to false on
	// a cluster that only runs previews, when production runs on another
	// one. Nothing is created for production then, and pull requests are
	// not told what they would change in it. A production environment that
	// is already there is left running as it is; delete its Environment to
	// remove it.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`
	// +optional
	// +kubebuilder:default=main
	Branch string `json:"branch,omitempty"`
	// Trigger says what rolls production out. "Release" (the default):
	// production runs the commit of the repository's newest published
	// release, drafts and prereleases aside; until there is one there is no
	// production environment. "Push": production runs the newest commit of
	// the branch.
	// +optional
	// +kubebuilder:default=Release
	Trigger ProductionTrigger `json:"trigger,omitempty"`
	// +optional
	// +kubebuilder:default=Retain
	RemovalPolicy RemovalPolicy `json:"removalPolicy,omitempty"`
}

// PersistentEnvironment is an environment that lives on beside production.
// +kubebuilder:validation:XValidation:rule="!(self.name in ['production', 'preview'])",message="an entry in environments cannot be called 'production' or 'preview'"
type PersistentEnvironment struct {
	// Name of the environment, such as "staging": a letter, then letters and
	// digits. The environment is called <project>-<name>.
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9]*$`
	// +kubebuilder:validation:MaxLength=20
	Name string `json:"name"`
	// Branch it is deployed from.
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`
}

// PreviewsSpec configures the per-pull-request environments.
type PreviewsSpec struct {
	// Reference names the environment previews take their secret values
	// from: an entry in environments, such as "staging", or "production".
	// A preview then gets the secrets that environment gets from the
	// Project, and what is in that environment's Secret for each service. A
	// value meant for previews wins over the reference's. Code from any pull
	// request that gets a preview can read these values, so name production
	// only if that is meant. The business's key and databases are never
	// taken from it, and previews of forks take nothing. Empty: previews get only what is meant for previews.
	// +optional
	// +kubebuilder:validation:MaxLength=20
	Reference string `json:"reference,omitempty"`
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`
	// Max is how many previews of this project may exist at once. Without
	// it there is no limit. When they are all taken, the next pull request
	// waits and says so; a place that frees up goes to the waiting pull
	// request with the lowest number. Lowering it removes no preview.
	// +optional
	// +kubebuilder:validation:Minimum=1
	Max *int32 `json:"max,omitempty"`
	// RequireLabel, when set, limits previews to pull requests with this label.
	// +optional
	RequireLabel string `json:"requireLabel,omitempty"`
	// PauseLabel, when set and present on a pull request, stops its
	// environment from following new commits.
	// +optional
	PauseLabel string `json:"pauseLabel,omitempty"`
	// TTLAfterLastCommit deletes a preview once its pull request's newest
	// commit is older than this. A new commit brings it back.
	// +optional
	TTLAfterLastCommit *metav1.Duration `json:"ttlAfterLastCommit,omitempty"`
	// Authors says whose pull requests get a preview by themselves.
	// "collaborators" (the default): pull requests opened by an owner, a
	// member or a collaborator of the repository. Anyone else's waits until
	// a maintainer adds the approval label, and the approval covers one
	// commit: a later commit waits for a new approval. "anyone": every pull
	// request, with no approval.
	// +optional
	// +kubebuilder:default=collaborators
	Authors PreviewAuthors `json:"authors,omitempty"`
	// ApprovalLabel is the label a maintainer adds to approve the newest
	// commit of a pull request whose author is not a collaborator. Default:
	// requireLabel when that is set, otherwise "safe-to-preview".
	// +optional
	ApprovalLabel string `json:"approvalLabel,omitempty"`
	// AllowForks permits previews of pull requests from forks. Off by
	// default: a fork's stack file runs code its author chose in your
	// cluster. A pull request from a fork is always treated as coming from
	// someone who is not a collaborator.
	// +optional
	AllowForks bool `json:"allowForks,omitempty"`
	// Focused deploys, for a pull request, only the services it affects and
	// the services those refer to. A service is affected when the pull
	// request changes a file under its watchPaths (any file, when it has
	// none) or its entry in the stack file. The others are listed on the
	// pull request as skipped; the label "deploy/<service>" deploys one
	// anyway.
	// +optional
	Focused bool `json:"focused,omitempty"`
	// Bots gives pull requests opened by bots (Dependabot, Renovate, coding
	// agents) a preview by themselves. Off, they wait for the approval label.
	// +optional
	Bots bool `json:"bots,omitempty"`
	// +optional
	// +kubebuilder:default={}
	Overrides PreviewOverrides `json:"overrides,omitempty"`
}

// PreviewAuthors says whose pull requests get a preview without approval.
// +kubebuilder:validation:Enum=collaborators;anyone
type PreviewAuthors string

const (
	AuthorsCollaborators PreviewAuthors = "collaborators"
	AuthorsAnyone        PreviewAuthors = "anyone"
)

// DefaultApprovalLabel approves a pull request when the Project names no label.
const DefaultApprovalLabel = "safe-to-preview"

// DeployLabelPrefix, followed by a service's name, is the label that deploys
// a service a focused preview would skip.
const DeployLabelPrefix = "deploy/"

// PreviewOverrides replaces parts of the stack in previews to keep them small.
type PreviewOverrides struct {
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	Replicas *int32 `json:"replicas,omitempty"`
	// Resources, when set, replaces every service's resources.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	// ResourceQuota, when set, caps what one preview namespace may use.
	// +optional
	ResourceQuota corev1.ResourceList `json:"resourceQuota,omitempty"`
}

// ExposureSpec configures how public services are reached from outside.
type ExposureSpec struct {
	// +optional
	// +kubebuilder:default=None
	Mode ExposureMode `json:"mode,omitempty"`
	// +optional
	Gateway *GatewayExposure `json:"gateway,omitempty"`
}

// GatewayExposure attaches public services to a Gateway API Gateway.
type GatewayExposure struct {
	ParentRef GatewayParentRef `json:"parentRef"`
	// HostnameTemplate is a Go template producing a preview service's
	// hostname, e.g. "{{.Service}}-{{.Environment}}.preview.example.com".
	HostnameTemplate string `json:"hostnameTemplate"`
	// ProductionHostnameTemplate is the same for production, e.g.
	// "{{.Service}}.example.com". Defaults to HostnameTemplate.
	// +optional
	ProductionHostnameTemplate string `json:"productionHostnameTemplate,omitempty"`
}

// GatewayParentRef names the Gateway that routes attach to.
type GatewayParentRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// SecretAudience says which environments a project secret is copied into:
// "production", "preview", or the name of an entry in spec.environments.
// +kubebuilder:validation:MaxLength=20
type SecretAudience string

const (
	AudienceProduction SecretAudience = "production"
	AudiencePreview    SecretAudience = "preview"
)

// ProjectSecret copies one Secret into environments of the project.
type ProjectSecret struct {
	// Name of the copy inside each environment namespace.
	Name string `json:"name"`
	// SecretRef names the Secret to copy, in the Project's namespace.
	SecretRef corev1.LocalObjectReference `json:"secretRef"`
	// Environments lists the environments that get a copy: "production",
	// "preview" (all of them) and names from spec.environments, such as
	// "staging". Default: production only. Listing
	// "preview" hands the secret to the code of every pull request that
	// gets a preview, so it is a choice to make on purpose.
	// +kubebuilder:default={production}
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=12
	// +listType=set
	Environments []SecretAudience `json:"environments"`
}

// EgressRule is one place inside your network that services may connect to.
// +kubebuilder:validation:XValidation:rule="has(self.cidr) != has(self.__namespace__)",message="an egress entry needs either a cidr or a namespace"
type EgressRule struct {
	// CIDR is an address range, such as "10.20.0.0/16" or "10.20.4.7/32".
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-fA-F:.]+/[0-9]{1,3}$`
	CIDR string `json:"cidr,omitempty"`
	// Namespace allows every pod of a namespace of this cluster, such as
	// one that holds a shared message broker.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`
	// Ports limits the entry to these TCP ports. Empty means every port.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	// +listType=set
	Ports []int32 `json:"ports,omitempty"`
	// Environments lists the environments whose services may connect
	// there, as for secrets: "production", "preview" (all of them) and
	// names from spec.environments. Default: production only. Listing
	// "preview" lets the code of every pull request that gets a preview
	// connect there.
	// +kubebuilder:default={production}
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=12
	// +listType=set
	Environments []SecretAudience `json:"environments"`
}

// NamespaceMetadata is what a person adds to the namespaces of environments.
type NamespaceMetadata struct {
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// ImagePullSecret is a registry login the environments' images are pulled with.
type ImagePullSecret struct {
	// Name of the Secret, in the Project's namespace.
	Name string `json:"name"`
	// Environments lists the environments that use it, as for secrets:
	// "production", "preview" and names from spec.environments. Default:
	// production only. Listing "preview" lets the
	// stack file of a pull request run any image this login may pull.
	// +kubebuilder:default={production}
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=12
	// +listType=set
	Environments []SecretAudience `json:"environments"`
}

// ProjectStatus is what the operator last observed.
type ProjectStatus struct {
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// ObservedProductionSHA is the commit production is to run: that of the
	// newest release or, with the Push trigger, the newest of the branch.
	// +optional
	ObservedProductionSHA string `json:"observedProductionSHA,omitempty"`
	// +optional
	Environments []ProjectEnvironment `json:"environments,omitempty"`
	// +optional
	LastPollTime *metav1.Time `json:"lastPollTime,omitempty"`
	// AwaitingApproval lists pull requests of authors who are not
	// collaborators, with the commit the operator saw while the approval
	// label was absent. A label added afterwards approves that commit.
	// +optional
	// +listType=map
	// +listMapKey=pr
	AwaitingApproval []PendingApproval `json:"awaitingApproval,omitempty"`
}

// PendingApproval is one commit of a pull request that waits for approval.
type PendingApproval struct {
	PullRequest int    `json:"pr"`
	Commit      string `json:"commit"`
}

// ProjectEnvironment summarises one environment of a project.
type ProjectEnvironment struct {
	Name string          `json:"name"`
	Kind EnvironmentKind `json:"kind"`
	// +optional
	PullRequest int `json:"pr,omitempty"`
	// +optional
	SHA string `json:"sha,omitempty"`
	// +optional
	Phase EnvironmentPhase `json:"phase,omitempty"`
}

// Project condition types.
const (
	// ProjectSynced is True when the last poll of the Git host succeeded.
	ProjectSynced = "Synced"
	// ProjectReported is True when comments and commit statuses were delivered.
	ProjectReported = "Reported"
)

// Project follows one Git repository.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="a Project name is at most 63 lower-case letters, digits and dashes, and begins and ends with a letter or digit: namespaces are named after it"
// +kubebuilder:printcolumn:name="Repository",type=string,JSONPath=`.spec.repository.name`
// +kubebuilder:printcolumn:name="Production",type=string,JSONPath=`.status.observedProductionSHA`
// +kubebuilder:printcolumn:name="Synced",type=string,JSONPath=`.status.conditions[?(@.type=="Synced")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Project struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ProjectSpec   `json:"spec"`
	Status ProjectStatus `json:"status,omitempty"`
}

// ProjectList is a list of Projects.
// +kubebuilder:object:root=true
type ProjectList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Project `json:"items"`
}

func init() { SchemeBuilder.Register(&Project{}, &ProjectList{}) }

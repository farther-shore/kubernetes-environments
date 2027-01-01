package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DatabaseProvider is where the databases live.
// +kubebuilder:validation:Enum=neon;supabase;static
type DatabaseProvider string

const (
	// DatabaseNeon binds each environment to a Neon branch.
	DatabaseNeon DatabaseProvider = "neon"
	// DatabaseSupabase binds each preview to a Supabase branch.
	DatabaseSupabase DatabaseProvider = "supabase"
	// DatabaseStatic copies a Secret you maintain yourself.
	DatabaseStatic DatabaseProvider = "static"
)

// DatabaseBindingSpec says how every environment of a project finds its own
// database: which provider, which branch belongs to which environment, and
// which Secret keys the connection details are written to.
// +kubebuilder:validation:XValidation:rule="self.provider != 'neon' || has(self.neon)",message="provider neon needs the neon block"
// +kubebuilder:validation:XValidation:rule="self.provider != 'supabase' || has(self.supabase)",message="provider supabase needs the supabase block"
// +kubebuilder:validation:XValidation:rule="self.provider == 'static' || has(self.credentialsSecretRef)",message="providers neon and supabase need credentialsSecretRef"
type DatabaseBindingSpec struct {
	Provider DatabaseProvider `json:"provider"`
	// CredentialsSecretRef points at a Secret, in the binding's namespace,
	// holding the provider's API token. Not used by the static provider.
	// +optional
	CredentialsSecretRef *SecretKeyRef `json:"credentialsSecretRef,omitempty"`
	// APIURL overrides the provider's API address. Leave it empty outside tests.
	// +optional
	APIURL string `json:"apiURL,omitempty"`
	// SecretName is the Secret written into each environment namespace.
	// +optional
	// +kubebuilder:default=database
	SecretName string `json:"secretName,omitempty"`
	// Keys renames the Secret keys (and so the environment variables) the
	// connection details are written to. The names on the left are fixed:
	// url, directURL, supabaseURL, jwtSecret. Defaults: url is DATABASE_URL;
	// directURL is DATABASE_URL_UNPOOLED (Neon); supabaseURL is SUPABASE_URL;
	// jwtSecret is SUPABASE_JWT_SECRET. Set a name to "-" to leave it out.
	// +optional
	Keys map[string]string `json:"keys,omitempty"`
	// +optional
	Neon *NeonDatabase `json:"neon,omitempty"`
	// +optional
	Supabase *SupabaseDatabase `json:"supabase,omitempty"`
	// +optional
	// +kubebuilder:default={}
	Production DatabaseProduction `json:"production,omitempty"`
	// +optional
	// +kubebuilder:default={}
	Previews DatabasePreviews `json:"previews,omitempty"`
	// Environments says where the database of each environment in the
	// Project's spec.environments is. One that is not listed uses the Neon
	// branch with the environment's name, or the Supabase branch of its Git
	// branch. The operator never creates or deletes these branches.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=10
	Environments []DatabaseEnvironment `json:"environments,omitempty"`
}

// DatabaseEnvironment says where the database of one long-lived environment is.
type DatabaseEnvironment struct {
	// Name of the environment in the Project's spec.environments.
	Name string `json:"name"`
	// Branch is the Neon branch it uses or, for Supabase, the Git branch its
	// Supabase branch belongs to. Never production's.
	// +optional
	Branch string `json:"branch,omitempty"`
	// SecretRef names a Secret, in the binding's namespace, that is copied
	// as it is, instead of looking for a branch. Required for the static
	// provider.
	// +optional
	SecretRef *corev1.LocalObjectReference `json:"secretRef,omitempty"`
}

// NeonDatabase locates the Neon project.
type NeonDatabase struct {
	ProjectID string `json:"projectID"`
	// Database is the database name inside every branch.
	Database string `json:"database"`
	// Role is the Postgres role services connect as.
	Role string `json:"role"`
}

// SupabaseDatabase locates the Supabase project.
type SupabaseDatabase struct {
	// ProjectRef is the main project's reference (the id in its URL).
	ProjectRef string `json:"projectRef"`
}

// DatabaseProduction says where production's database is.
type DatabaseProduction struct {
	// Branch is the Neon branch production uses.
	// +optional
	// +kubebuilder:default=main
	Branch string `json:"branch,omitempty"`
	// Pooled asks Neon for the pooled connection string as DATABASE_URL.
	// +optional
	// +kubebuilder:default=true
	Pooled *bool `json:"pooled,omitempty"`
	// SecretRef names a Secret, in the binding's namespace, that is copied
	// as it is. Required for the supabase and static providers: a Supabase
	// main project's database password cannot be read back, so you supply it.
	// +optional
	SecretRef *corev1.LocalObjectReference `json:"secretRef,omitempty"`
}

// DatabasePreviews says where each preview's database is.
type DatabasePreviews struct {
	// BranchTemplate is the name of the provider branch of a preview. For
	// Neon it defaults to "preview/{{.Environment}}", the name of the
	// preview's environment, which no other preview has; for Supabase,
	// which matches on the Git branch, to "{{.Branch}}". Values:
	// .Environment, .Project, .PullRequest, .Branch (the Git branch) and
	// .Commit. Projects that share a provider project need names that
	// differ between them: .PullRequest alone does not.
	// +optional
	BranchTemplate string `json:"branchTemplate,omitempty"`
	// Create makes the operator create the branch when it does not exist,
	// and delete it with the preview. Off by default: the operator then
	// waits for the branch another system (the provider's own Git
	// integration, your CI) creates, and never deletes it.
	// +optional
	Create bool `json:"create,omitempty"`
	// Parent is the Neon branch a created branch starts from. Empty means
	// the project's default branch.
	// +optional
	Parent string `json:"parent,omitempty"`
	// +optional
	// +kubebuilder:default=true
	Pooled *bool `json:"pooled,omitempty"`
	// SecretRef names a Secret, in the binding's namespace, copied into
	// every preview. Static provider only.
	// +optional
	SecretRef *corev1.LocalObjectReference `json:"secretRef,omitempty"`
}

// DatabaseBinding tells the database phase how the environments of a project
// get their databases. A Project refers to it from spec.phases.database.
// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=dbbinding
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.provider`
// +kubebuilder:printcolumn:name="Secret",type=string,JSONPath=`.spec.secretName`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type DatabaseBinding struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec DatabaseBindingSpec `json:"spec"`
}

// DatabaseBindingList is a list of DatabaseBindings.
// +kubebuilder:object:root=true
type DatabaseBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DatabaseBinding `json:"items"`
}

func init() { SchemeBuilder.Register(&DatabaseBinding{}, &DatabaseBindingList{}) }

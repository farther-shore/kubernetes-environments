// Package v1alpha1 contains the environments.farthershore.com/v1alpha1 API:
// Project (a Git repository to follow), Environment (one deployed copy of that
// repository's stack) and Stack (the file a repository uses to describe itself).
// +kubebuilder:object:generate=true
// +groupName=environments.farthershore.com
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion identifies this API.
	GroupVersion = schema.GroupVersion{Group: "environments.farthershore.com", Version: "v1alpha1"}

	// SchemeBuilder registers the types of this API with a runtime.Scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds the types of this API to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

const (
	// LabelManagedBy marks every object the operator creates. On an Environment
	// it means a Project controller owns it and may delete it; an Environment
	// created by hand does not carry it.
	LabelManagedBy = "app.kubernetes.io/managed-by"
	// ManagedByValue is the value of LabelManagedBy.
	ManagedByValue = "kubernetes-environments"

	LabelProject          = "environments.farthershore.com/project"
	LabelProjectNamespace = "environments.farthershore.com/project-namespace"
	LabelEnvironment      = "environments.farthershore.com/environment"
	LabelKind             = "environments.farthershore.com/kind"
	LabelService          = "environments.farthershore.com/service"
	// LabelOrphaned marks production objects whose service left the stack
	// while the project's removal policy is Retain.
	LabelOrphaned = "environments.farthershore.com/orphaned"
	// LabelProjectSecret marks Secrets copied from the Project's namespace.
	LabelProjectSecret = "environments.farthershore.com/project-secret"

	// LabelComponent marks objects a phase runs for an environment (a relay,
	// a rule job) so that policies can select them.
	LabelComponent = "environments.farthershore.com/component"

	// BusinessSecretName is the Secret, in every environment namespace of a
	// project with spec.business, that holds the business's secret key.
	BusinessSecretName = "farthershore-business"
	// BusinessSecretKey is the key of that Secret, and the environment
	// variable services receive it as.
	BusinessSecretKey = "FS_SECRET_KEY"

	// AnnotationSourceError is set on an Environment by the Project controller
	// when the newest commit's stack file cannot be used. The Environment keeps
	// running its last good commit and reports the message in SourceResolved.
	AnnotationSourceError = "environments.farthershore.com/source-error"
	// AnnotationNamespaceClaim is on every namespace the operator creates: a
	// random token whose hash is on the Environment (status.namespaceClaim).
	AnnotationNamespaceClaim = "environments.farthershore.com/namespace-claim"
	// AnnotationSyncRequested on a Project makes the controller poll the Git
	// host now instead of waiting for the poll interval. Any new value works.
	AnnotationSyncRequested = "environments.farthershore.com/sync-requested"

	// AnnotationSuspend on an Environment stops the operator from changing
	// it. Any value works; remove the annotation to resume.
	AnnotationSuspend = "environments.farthershore.com/suspend"
	// AnnotationApprovedCommit on a preview Environment is the commit a
	// maintainer approved for a pull request whose author is not a
	// collaborator. The environment never moves past it by itself. Only the
	// operator may set it.
	AnnotationApprovedCommit = "environments.farthershore.com/approved-commit"
	// LabelTenant marks the objects of a shared connector with the
	// namespace of the Projects it serves.
	LabelTenant = "environments.farthershore.com/tenant"

	// Finalizer is held on Projects and Environments until clean-up is done.
	Finalizer = "environments.farthershore.com/finalizer"
)

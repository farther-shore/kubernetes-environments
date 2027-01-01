package controller

import (
	"context"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/netguard"
	"github.com/farther-shore/kubernetes-environments/phase"
)

// Config is the operator's own configuration.
type Config struct {
	// Namespace the operator runs in.
	Namespace string
	// DefaultPollInterval for projects that do not set one.
	DefaultPollInterval time.Duration
	// AllowInternetEgress lets environment pods reach public addresses.
	AllowInternetEgress bool
	// EnvironmentEgress are places inside the network that the services of
	// every environment may connect to, besides each other, DNS and public
	// addresses.
	EnvironmentEgress []phase.Peer
	// NamespaceLabels and NamespaceAnnotations go on every environment's
	// namespace.
	NamespaceLabels, NamespaceAnnotations map[string]string
	// TrustProjects says that whoever may create a Project may also open
	// its environments' network to private places (spec.egress) and label
	// their namespaces (spec.namespace). Off, a Project that asks for
	// either is refused with a message.
	TrustProjects bool
	// Phases run for every environment, in order.
	Phases *phase.Registry
	// NewSource defaults to GitHubSource.
	NewSource SourceFactory
	// Guard decides which API URLs a Project may name.
	Guard *netguard.Policy
	// ProjectConcurrency and EnvironmentConcurrency are how many projects
	// and environments are worked on at once. Defaults: 4 and 8.
	ProjectConcurrency, EnvironmentConcurrency int
	// MinPollGap is the shortest time between two polls of one project.
	MinPollGap time.Duration
}

// Scheme returns a scheme with every type the operator touches.
func Scheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	return scheme
}

// CacheOptions restricts the manager's cache to objects the operator made:
// on a shared cluster it has no business holding everyone's workloads in
// memory.
func CacheOptions() cache.Options {
	ours := cache.ByObject{Label: labels.SelectorFromSet(labels.Set{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue})}
	return cache.Options{ByObject: map[client.Object]cache.ByObject{
		&corev1.Namespace{}:                      ours,
		&appsv1.Deployment{}:                     ours,
		&corev1.Service{}:                        ours,
		&batchv1.CronJob{}:                       ours,
		&batchv1.Job{}:                           ours,
		&autoscalingv2.HorizontalPodAutoscaler{}: ours,
		&policyv1.PodDisruptionBudget{}:          ours,
		&networkingv1.NetworkPolicy{}:            ours,
	}}
}

// ClientOptions makes these kinds be read on demand instead of from memory.
// Secrets, ConfigMaps and Pods, because a cluster has many that are none of
// the operator's business. Leases, because a lock read from a cache is the
// lock as it was a moment ago, and Jobs for the same reason: "no other run
// is going" has to be true now. Every other kind the operator reads needs
// get, list and watch in chart/templates/rbac.yaml.
func ClientOptions() client.Options {
	return client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{
		&corev1.Secret{}, &corev1.ConfigMap{}, &corev1.Pod{}, &discoveryv1.EndpointSlice{},
		&coordinationv1.Lease{}, &batchv1.Job{},
	}}}
}

// Setup registers the indexes and both controllers with a manager built
// with Scheme, CacheOptions and ClientOptions.
func Setup(ctx context.Context, mgr ctrl.Manager, cfg Config) error {
	if err := SetupIndexes(ctx, mgr); err != nil {
		return err
	}
	project := &ProjectReconciler{
		Client:              mgr.GetClient(),
		APIReader:           mgr.GetAPIReader(),
		OperatorNamespace:   cfg.Namespace,
		DefaultPollInterval: cfg.DefaultPollInterval,
		NewSource:           cfg.NewSource,
		Guard:               cfg.Guard,
		Concurrency:         cfg.ProjectConcurrency,
		MinPollGap:          cfg.MinPollGap,
		TrustProjects:       cfg.TrustProjects,
	}
	if err := project.SetupWithManager(mgr); err != nil {
		return err
	}
	environment := &EnvironmentReconciler{
		Client:              mgr.GetClient(),
		APIReader:           mgr.GetAPIReader(),
		Phases:              cfg.Phases,
		AllowInternetEgress: cfg.AllowInternetEgress,
		ExtraEgress:         cfg.EnvironmentEgress,
		NamespaceLabels:     cfg.NamespaceLabels, NamespaceAnnotations: cfg.NamespaceAnnotations,
		TrustProjects: cfg.TrustProjects,
		Concurrency:   cfg.EnvironmentConcurrency,
	}
	return environment.SetupWithManager(mgr)
}

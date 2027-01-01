// Package controller holds the two reconcilers: Project (poll the Git host,
// keep the set of Environments in step with it, report back on pull
// requests) and Environment (turn one Environment into a namespace full of
// workloads).
package controller

import (
	"context"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

const (
	// fieldOwner is the server-side apply owner of everything the two
	// controllers write.
	fieldOwner = client.FieldOwner("kubernetes-environments")

	// projectRefIndex indexes Environments by "<project namespace>/<project name>".
	projectRefIndex = "spec.projectRef"
)

// SetupIndexes registers the cache indexes both controllers rely on. Call it
// once before starting the manager.
func SetupIndexes(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &v1alpha1.Environment{}, projectRefIndex, func(obj client.Object) []string {
		ref := obj.(*v1alpha1.Environment).Spec.ProjectRef
		return []string{ref.Namespace + "/" + ref.Name}
	})
}

func projectKey(ref v1alpha1.ProjectReference) types.NamespacedName {
	return types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}
}

// setCondition records a condition, keeping its transition time when the
// status did not change.
func setCondition(conditions *[]metav1.Condition, generation int64, conditionType string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type: conditionType, Status: status, Reason: reason, Message: message, ObservedGeneration: generation,
	})
}

func boolStatus(ok bool) metav1.ConditionStatus {
	if ok {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}

// staleRetryInterval is how soon a reconcile is repeated after it found it
// had worked from an out-of-date copy of its object.
const staleRetryInterval = 200 * time.Millisecond

// patchStatus saves a changed status. The patch only applies if the object
// has not changed since it was read: a status computed from a stale copy
// would otherwise overwrite newer conditions. retry reports that case; the
// caller reconciles again from a fresh copy.
func patchStatus(ctx context.Context, c client.Client, obj, before client.Object, oldStatus, newStatus any) (retry bool, err error) {
	if equality.Semantic.DeepEqual(oldStatus, newStatus) {
		return false, nil
	}
	err = c.Status().Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsConflict(err) {
		return true, nil
	}
	return false, client.IgnoreNotFound(err)
}

// secretData returns a Secret's data, or nil when the Secret does not exist.
func secretData(ctx context.Context, c client.Reader, namespace, name string) (map[string][]byte, error) {
	var secret corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if secret.Data == nil {
		return map[string][]byte{}, nil
	}
	return secret.Data, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

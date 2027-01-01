package phase

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

const (
	// loginPrefix begins the names of the copies of the operator's logins.
	// It is under the reserved prefix "image-pull-", so that no service can
	// ask for one, and no Secret of a Project can be copied to such a name:
	// a Secret's own name never begins with "-".
	loginPrefix = "image-pull--"
	// copyOfLogin is what v1alpha1.LabelProjectSecret says on the copies.
	copyOfLogin = "operator-image-pull"
)

// Logins are the registry logins the images of the operator's own pods
// (connectors, helpers) are pulled with: Secrets in the
// operator's namespace.
type Logins struct {
	Namespace string
	Names     []string
}

// For copies the logins to a namespace, removes copies of logins that are no
// longer listed, and returns what a pod there refers to. Only pods the
// operator makes for itself may be given it, never a Project's services.
func (l Logins) For(ctx context.Context, c client.Client, namespace string) ([]corev1.LocalObjectReference, error) {
	var refs []corev1.LocalObjectReference
	wanted := map[string]bool{}
	for _, name := range l.Names {
		source := &corev1.Secret{}
		err := c.Get(ctx, client.ObjectKey{Namespace: l.Namespace, Name: name}, source)
		if apierrors.IsNotFound(err) {
			continue // when it is needed, the image cannot be pulled, and that is said
		}
		if err != nil {
			return nil, err
		}
		login := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: loginPrefix + name, Namespace: namespace, Labels: map[string]string{
				v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue, v1alpha1.LabelProjectSecret: copyOfLogin,
			}},
			Type: source.Type, Data: source.Data,
		}
		if err := Apply(ctx, c, login, client.FieldOwner("kubernetes-environments")); err != nil {
			return nil, err
		}
		wanted[login.Name] = true
		refs = append(refs, corev1.LocalObjectReference{Name: login.Name})
	}
	var copies corev1.SecretList
	if err := c.List(ctx, &copies, client.InNamespace(namespace), client.MatchingLabels{v1alpha1.LabelProjectSecret: copyOfLogin}); err != nil {
		return nil, err
	}
	for i := range copies.Items {
		if !wanted[copies.Items[i].Name] {
			if err := client.IgnoreNotFound(c.Delete(ctx, &copies.Items[i])); err != nil {
				return nil, err
			}
		}
	}
	return refs, nil
}

// ImageProblem looks for a container of the selected pods that cannot start
// for want of its image. It returns the image ("" when it is not known) and
// the reason Kubernetes gives, or "" when there is no such container.
func ImageProblem(ctx context.Context, c client.Reader, namespace string, labels map[string]string) (image, reason string, err error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels(labels)); err != nil {
		return "", "", err
	}
	for _, pod := range pods.Items {
		for _, status := range append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
			if reason := notPulled(status); reason != "" {
				for _, container := range append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...) {
					if container.Name == status.Name {
						return container.Image, reason, nil
					}
				}
				return status.Image, reason, nil
			}
		}
	}
	return "", "", nil
}

// ExplainImage says what to do about an image that cannot be pulled.
func ExplainImage(image, reason string) string {
	return fmt.Sprintf("the image %q cannot be pulled (%s). Check that it exists; when its registry is private, "+
		"name a login for it in the chart value imagePullSecrets", image, reason)
}

// notPulled is the reason Kubernetes gives for not having a container's
// image, or "".
func notPulled(status corev1.ContainerStatus) string {
	if waiting := status.State.Waiting; waiting != nil {
		switch waiting.Reason {
		case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull", "ImageInspectError":
			return waiting.Reason
		}
	}
	return ""
}

package phase

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

// The copies of the operator's logins follow the operator's setting, and
// the copies of a Project's own logins are not theirs to remove.
func TestLoginsFollowTheSetting(t *testing.T) {
	ctx := context.Background()
	secret := func(namespace, name, copyOf string) *corev1.Secret {
		s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Type: corev1.SecretTypeDockerConfigJson}
		if copyOf != "" {
			s.Labels = map[string]string{v1alpha1.LabelProjectSecret: copyOf}
		}
		return s
	}
	c := fake.NewClientBuilder().WithObjects(
		secret("shop", loginPrefix+"old", copyOfLogin), secret("shop", "image-pull-ghcr", "image-pull"),
	).Build()
	refs, err := (Logins{Namespace: "operator", Names: []string{"missing"}}).For(ctx, c, "shop")
	if err != nil || len(refs) != 0 {
		t.Fatalf("For = %v, %v; want no login that does not exist", refs, err)
	}
	var left corev1.SecretList
	if err := c.List(ctx, &left, client.InNamespace("shop")); err != nil || len(left.Items) != 1 || left.Items[0].Name != "image-pull-ghcr" {
		t.Errorf("left = %v, %v; want the Project's own login only", left.Items, err)
	}
}

func TestAnImageThatCannotBePulledIsNamed(t *testing.T) {
	for reason, want := range map[string]bool{"ErrImagePull": true, "ImagePullBackOff": true, "InvalidImageName": true, "ContainerCreating": false, "CrashLoopBackOff": false} {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "run", Labels: map[string]string{"job-name": "run"}},
			Spec:       corev1.PodSpec{InitContainers: []corev1.Container{{Name: "tools", Image: "helper:1"}}, Containers: []corev1.Container{{Name: "run", Image: "tool:1"}}},
			Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "tools", State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: reason},
			}}}},
		}
		image, got, err := ImageProblem(context.Background(), fake.NewClientBuilder().WithObjects(pod).Build(), "shop", map[string]string{"job-name": "run"})
		if err != nil || (got != "") != want || (image == "helper:1") != want {
			t.Errorf("%s: %q, %q, %v; want a problem: %v", reason, image, got, err, want)
		}
	}
}

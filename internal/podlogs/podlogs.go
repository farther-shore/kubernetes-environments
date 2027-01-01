// Package podlogs reads what a container printed, through the cluster's API.
package podlogs

import (
	"context"
	"io"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// maxBytes bounds how much of a log is ever read.
const maxBytes = 64 << 10

// Reader implements phase.Logs.
type Reader struct{ client kubernetes.Interface }

// New returns a Reader for the cluster cfg points at.
func New(cfg *rest.Config) (*Reader, error) {
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Reader{client: client}, nil
}

// Tail returns up to the last lines a container printed. A pod that is gone,
// or a container that has not started, gives "" and no error.
func (r *Reader) Tail(ctx context.Context, namespace, pod, container string, lines int64) (string, error) {
	limit := int64(maxBytes)
	stream, err := r.client.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{
		Container: container, TailLines: &lines, LimitBytes: &limit,
	}).Stream(ctx)
	if apierrors.IsNotFound(err) || apierrors.IsBadRequest(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer stream.Close()
	data, err := io.ReadAll(io.LimitReader(stream, maxBytes))
	return string(data), err
}

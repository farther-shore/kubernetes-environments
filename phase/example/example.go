// Package example is the smallest useful phase: a worked example for people
// writing their own, and the phase the operator's tests use. It is not
// registered in the shipped operator.
//
// It gates an environment on a ConfigMap. With this in a Project:
//
//	spec:
//	  phases:
//	    wait-for-configmap:
//	      name: release-notes
//
// every environment of the project waits until a ConfigMap called
// "release-notes" exists in its namespace, then hands that ConfigMap's data
// to every service as environment variables.
package example

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/farther-shore/kubernetes-environments/phase"
)

// Name is the phase's name and its key in spec.phases.
const Name = "wait-for-configmap"

// Config is what a project puts under spec.phases["wait-for-configmap"].
type Config struct {
	// Name of the ConfigMap to wait for.
	Name string `json:"name"`
}

// Phase implements phase.Phase.
type Phase struct{}

var _ phase.Phase = Phase{}

// Name implements phase.Phase.
func (Phase) Name() string { return Name }

// Enabled implements phase.Phase: the phase is on for projects that configure it.
func (Phase) Enabled(req phase.Request) bool { return len(req.Config.Raw) > 0 }

// Reconcile implements phase.Phase.
func (Phase) Reconcile(ctx context.Context, req phase.Request) (phase.Result, error) {
	var cfg Config
	if err := json.Unmarshal(req.Config.Raw, &cfg); err != nil || cfg.Name == "" {
		// A configuration mistake is not an error to retry: say what is wrong and wait for a fix.
		return phase.Result{Message: `spec.phases["wait-for-configmap"] needs a "name"`}, nil
	}
	var cm corev1.ConfigMap
	err := req.Client.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: cfg.Name}, &cm)
	if apierrors.IsNotFound(err) {
		return phase.Result{
			Message:      fmt.Sprintf("waiting for ConfigMap %q in namespace %q", cfg.Name, req.Namespace),
			RequeueAfter: 10 * time.Second,
		}, nil
	}
	if err != nil {
		return phase.Result{}, err
	}
	return phase.Result{Ready: true, Env: cm.Data}, nil
}

// Finalize implements phase.Phase. The ConfigMap lives in the environment's
// namespace and goes away with it, so there is nothing to release.
func (Phase) Finalize(context.Context, phase.Request) (bool, error) { return true, nil }

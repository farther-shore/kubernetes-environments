package example_test

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/farther-shore/kubernetes-environments/phase"
	"github.com/farther-shore/kubernetes-environments/phase/example"
)

func TestWaitsForItsConfigMapAndPassesItOn(t *testing.T) {
	p := example.Phase{}
	client := fake.NewClientBuilder().Build()
	req := phase.Request{Namespace: "shop-pr-1", Client: client}
	if p.Enabled(req) {
		t.Error("the phase is off for projects that do not configure it")
	}
	req.Config = runtime.RawExtension{Raw: []byte(`{}`)}
	if result, err := p.Reconcile(context.Background(), req); err != nil || result.Ready || !strings.Contains(result.Message, `needs a "name"`) {
		t.Errorf("without a name: %+v, %v", result, err)
	}

	req.Config = runtime.RawExtension{Raw: []byte(`{"name":"notes"}`)}
	if !p.Enabled(req) {
		t.Error("the phase is on once configured")
	}
	result, err := p.Reconcile(context.Background(), req)
	if err != nil || result.Ready || result.RequeueAfter == 0 || result.Message != `waiting for ConfigMap "notes" in namespace "shop-pr-1"` {
		t.Errorf("before the ConfigMap exists: %+v, %v", result, err)
	}

	notes := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "shop-pr-1", Name: "notes"}, Data: map[string]string{"RELEASE": "aurora"}}
	if err := client.Create(context.Background(), notes); err != nil {
		t.Fatal(err)
	}
	result, err = p.Reconcile(context.Background(), req)
	if err != nil || !result.Ready || result.Env["RELEASE"] != "aurora" {
		t.Errorf("once it exists: %+v, %v", result, err)
	}
	if done, err := p.Finalize(context.Background(), req); !done || err != nil {
		t.Errorf("finalize = %v, %v", done, err)
	}
}

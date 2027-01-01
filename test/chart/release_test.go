package chart_test

import (
	"encoding/json"
	"os"
	"testing"

	"sigs.k8s.io/yaml"
)

// One tag publishes the operator image, the connector image and the chart
// under the version in release.json. The chart's appVersion is the tag of both
// images it installs by default, so the three must say the same thing: the
// release workflow refuses to publish when they do not.
func TestReleaseFileMatchesTheChart(t *testing.T) {
	raw, err := os.ReadFile("../../release.json")
	if err != nil {
		t.Fatalf("read release.json: %v", err)
	}
	var release struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &release); err != nil {
		t.Fatalf("parse release.json: %v", err)
	}
	raw, err = os.ReadFile("../../chart/Chart.yaml")
	if err != nil {
		t.Fatalf("read chart/Chart.yaml: %v", err)
	}
	var chart struct {
		Name       string `json:"name"`
		Version    string `json:"version"`
		AppVersion string `json:"appVersion"`
	}
	if err := yaml.Unmarshal(raw, &chart); err != nil {
		t.Fatalf("parse chart/Chart.yaml: %v", err)
	}
	if release.Name != "kubernetes-environments" {
		t.Errorf("release.json name = %q, want %q", release.Name, "kubernetes-environments")
	}
	if chart.Name != release.Name {
		t.Errorf("chart name = %q, release.json name = %q", chart.Name, release.Name)
	}
	if release.Version == "" {
		t.Fatal("release.json has no version")
	}
	if chart.Version != release.Version {
		t.Errorf("chart version = %q, release.json version = %q", chart.Version, release.Version)
	}
	if chart.AppVersion != release.Version {
		t.Errorf("chart appVersion = %q, release.json version = %q", chart.AppVersion, release.Version)
	}
}

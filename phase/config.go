package phase

import (
	"bytes"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/safetemplate"
)

// DecodeConfig reads a phase's configuration strictly: an unknown or
// misspelt field is an error, so a typo is reported instead of ignored.
func DecodeConfig(raw runtime.RawExtension, into any) error {
	if len(raw.Raw) == 0 {
		return fmt.Errorf("no configuration")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw.Raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		// encoding/json names the field: `json: unknown field "x"`.
		return fmt.Errorf("%s", strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}

// TemplateData is what templates in phase configuration can use.
type TemplateData struct {
	// Environment is the environment's name, which is also its namespace.
	Environment string
	// Kind is "production", "preview" or "persistent".
	Kind string
	// PullRequest is the pull request number; 0 in production.
	PullRequest int
	// Branch is the Git branch the environment is built from.
	Branch string
	// Commit is the full commit SHA; ShortCommit its first seven characters.
	Commit      string
	ShortCommit string
	// Project is the Project's name.
	Project string
}

// DataFor returns the template values of an environment.
func DataFor(env *v1alpha1.Environment) TemplateData {
	short := env.Spec.Commit
	if len(short) > 7 {
		short = short[:7]
	}
	return TemplateData{
		Environment: env.Name, Kind: strings.ToLower(string(env.Spec.Kind)), PullRequest: env.Spec.PullRequest,
		Branch: env.Spec.Branch, Commit: env.Spec.Commit, ShortCommit: short, Project: env.Spec.ProjectRef.Name,
	}
}

// Render fills in a Go template. A value the template names that does not
// exist is an error rather than an empty string. Templates come from Project
// settings, so they are limited the way stack templates are: no loops, a few
// comparison functions only, and a bounded result.
func Render(text string, data any) (string, error) {
	return safetemplate.Execute(text, data)
}

// Hash returns a short, stable name suffix for a set of values that belong
// to one environment or one tenant. See StrongHash for names that cross
// tenants.
func Hash(parts ...string) string {
	sum := sha256.New()
	for _, part := range parts {
		fmt.Fprintf(sum, "%d:%s;", len(part), part)
	}
	return hex.EncodeToString(sum.Sum(nil))[:10]
}

// StrongHash is Hash for names that people who do not trust each other share
// a namespace with: 128 bits, so that nobody can search for a value of
// their own that gives somebody else's name. 26 lower-case letters and digits.
func StrongHash(parts ...string) string {
	sum := sha256.New()
	for _, part := range parts {
		fmt.Fprintf(sum, "%d:%s;", len(part), part)
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum.Sum(nil)[:16]))
}

// Labels are the labels every object a phase creates for an environment
// carries: the operator's own, so the object is cached and cleaned up, plus
// the component, so policies can select it.
func Labels(env *v1alpha1.Environment, component string) map[string]string {
	labels := map[string]string{
		v1alpha1.LabelManagedBy:        v1alpha1.ManagedByValue,
		v1alpha1.LabelEnvironment:      env.Name,
		v1alpha1.LabelProject:          env.Spec.ProjectRef.Name,
		v1alpha1.LabelProjectNamespace: env.Spec.ProjectRef.Namespace,
	}
	if component != "" {
		labels[v1alpha1.LabelComponent] = component
	}
	return labels
}

// Receives reports whether an environment gets a project secret that names
// these audiences. A secret that names none is production's only: sharing
// with previews, whose code comes from pull requests, is always spelled out.
func Receives(env *v1alpha1.Environment, audiences []v1alpha1.SecretAudience) bool {
	if len(audiences) == 0 {
		return IsProduction(env)
	}
	return slices.Contains(audiences, env.Spec.Audience())
}

// Reference is the environment a preview takes secret values from besides
// its own, "" when there is none. The preview of a fork never has one: its
// code comes from outside the repository.
func Reference(project *v1alpha1.Project, env *v1alpha1.Environment) v1alpha1.SecretAudience {
	if env.Spec.Kind != v1alpha1.KindPreview || env.Spec.Fork {
		return ""
	}
	return v1alpha1.SecretAudience(project.Spec.Previews.Reference)
}

// ReceivesByReference reports whether a preview gets a project secret only
// because the environment it refers to does.
func ReceivesByReference(project *v1alpha1.Project, env *v1alpha1.Environment, audiences []v1alpha1.SecretAudience) bool {
	reference := Reference(project, env)
	if reference == "" || Receives(env, audiences) {
		return false
	}
	if len(audiences) == 0 {
		return reference == v1alpha1.AudienceProduction
	}
	return slices.Contains(audiences, reference)
}

// IsProduction reports whether the environment is the production one.
func IsProduction(env *v1alpha1.Environment) bool { return env.Spec.Kind == v1alpha1.KindProduction }

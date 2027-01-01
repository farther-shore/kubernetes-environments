package stack

import (
	"fmt"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/safetemplate"
)

// Data is what stack templates can use.
type Data struct {
	// Commit is the full commit SHA; ShortCommit its first seven characters.
	Commit      string
	ShortCommit string
	// Environment is the environment's name, e.g. "shop-pr-12".
	Environment string
	// Kind is "Production" or "Preview".
	Kind string
	// PullRequest is the pull request number, 0 in production.
	PullRequest int
	// Services holds the in-cluster address of every web service. Only env
	// values can use it.
	Services map[string]ServiceRef

	// commits and publicURLs are by service; templates cannot see them.
	commits, publicURLs map[string]string
}

// ServiceRef is how one service reaches another.
type ServiceRef struct {
	// URL is http://<name>:<port>.
	URL string
	// PublicURL is the address outside the cluster, or empty when the
	// service has none.
	PublicURL string
}

// WithPublicURLs returns the data with the outside address of each service
// that has one.
func (d Data) WithPublicURLs(urls map[string]string) Data {
	d.publicURLs = urls
	return d
}

// forService is what the templates of one service see: its own commit, when
// it stays on an earlier one.
func (d Data) forService(name string) Data {
	if commit := d.commits[name]; commit != "" {
		d.Commit, d.ShortCommit = commit, ShortCommit(commit)
	}
	return d
}

// DataFor returns the template data of an environment.
func DataFor(env *v1alpha1.Environment) Data {
	return Data{
		Commit:      env.Spec.Commit,
		ShortCommit: ShortCommit(env.Spec.Commit),
		Environment: env.Name,
		Kind:        string(env.Spec.Kind),
		PullRequest: env.Spec.PullRequest,
		commits:     env.Spec.ServiceCommits,
	}
}

// ShortCommit abbreviates a commit SHA.
func ShortCommit(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

var sampleData = Data{
	Commit:      "0000000000000000000000000000000000000000",
	ShortCommit: "0000000",
	Environment: "sample-pr-1",
	Kind:        string(v1alpha1.KindPreview),
	PullRequest: 1,
}

// Render returns a copy of the stack with every image and env template
// filled in. data.Services is computed from the stack itself. The returned
// error is a Problems.
func Render(s *v1alpha1.Stack, data Data) (*v1alpha1.Stack, error) {
	out := s.DeepCopy()
	data.Services = map[string]ServiceRef{}
	for _, svc := range s.Services {
		if svc.Type == v1alpha1.ServiceWeb {
			data.Services[svc.Name] = ServiceRef{
				URL: fmt.Sprintf("http://%s:%d", svc.Name, svc.Port), PublicURL: data.publicURLs[svc.Name],
			}
		}
	}
	var problems Problems
	total := 0
	for i := range out.Services {
		svc := &out.Services[i]
		data := data.forService(svc.Name)
		imageData := data
		imageData.Services = nil
		image, err := execute(svc.Image, imageData)
		if err != nil {
			problems = append(problems, Problem{Path: fmt.Sprintf("services[%d].image", i), Message: err.Error()})
		}
		svc.Image = image
		total += len(image)
		for name, value := range svc.Env {
			rendered, err := execute(value, data)
			if err != nil {
				problems = append(problems, Problem{Path: fmt.Sprintf("services[%d].env.%s", i, name), Message: err.Error()})
			}
			svc.Env[name] = rendered
			total += len(rendered)
		}
		// Stop as soon as the whole is too large, rather than fill in the rest.
		if total > MaxRenderedBytes {
			return nil, Problems{{Path: "services", Message: fmt.Sprintf(
				"the stack's images and env values are too long once filled in: more than %d bytes together", MaxRenderedBytes)}}
		}
	}
	if len(problems) > 0 {
		return nil, problems
	}
	return out, nil
}

// MaxRenderedBytes is the most text all templates of one stack may produce
// together.
const MaxRenderedBytes = 256 << 10

func execute(text string, data Data) (string, error) {
	return safetemplate.Execute(text, data)
}

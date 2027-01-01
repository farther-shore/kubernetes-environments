package stack

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

// ForPreview returns the stack as the preview called name runs it. In order,
// each winning over the one before: the services as written, the project's
// overrides, the file's "pr" block, the file's block with the preview's name.
func ForPreview(s *v1alpha1.Stack, name string, project v1alpha1.PreviewOverrides) *v1alpha1.Stack {
	out := s.DeepCopy()
	out.Environments = nil
	for i := range out.Services {
		svc := &out.Services[i]
		svc.Autoscaling = nil
		if svc.Replicas = nil; svc.Type != v1alpha1.ServiceCron {
			svc.Replicas = project.Replicas
		}
		if project.Resources != nil {
			svc.Resources = project.Resources.DeepCopy()
		}
	}
	for _, block := range []string{v1alpha1.OverridePullRequests, name} {
		for _, override := range s.Environments[block].Services {
			for i := range out.Services {
				if out.Services[i].Name == override.Name {
					apply(&out.Services[i], *override.DeepCopy())
				}
			}
		}
	}
	return out
}

func apply(svc *v1alpha1.Service, o v1alpha1.ServiceOverride) {
	if o.Image != "" {
		svc.Image = o.Image
	}
	if o.Command != nil {
		svc.Command = o.Command
	}
	if o.Args != nil {
		svc.Args = o.Args
	}
	for name, value := range o.Env {
		if svc.Env == nil {
			svc.Env = map[string]string{}
		}
		svc.Env[name] = value
	}
	if o.SecretEnv != nil {
		svc.SecretEnv = o.SecretEnv
	}
	if o.Replicas != nil {
		svc.Replicas = o.Replicas
	}
	if o.Resources != nil {
		svc.Resources = o.Resources
	}
	if o.HealthPath != "" {
		svc.HealthPath = o.HealthPath
	}
	if o.Schedule != "" {
		svc.Schedule = o.Schedule
	}
}

// maxOverrides is the most environments blocks one stack may have.
const maxOverrides = 20

var previewName = regexp.MustCompile(`-pr-[1-9][0-9]*$`)

var servicePath = regexp.MustCompile(`^services\[(\d+)\]`)

// validateOverrides checks the environments blocks of a stack whose services
// are sound: each block has to leave a stack that is sound too.
func validateOverrides(s *v1alpha1.Stack) Problems {
	var problems Problems
	known := map[string]bool{}
	for _, svc := range s.Services {
		known[svc.Name] = true
	}
	if len(s.Environments) > maxOverrides {
		return Problems{{Path: "environments", Message: fmt.Sprintf("a stack can have at most %d blocks here; this one has %d", maxOverrides, len(s.Environments))}}
	}
	blocks := map[string]bool{}
	for block := range s.Environments {
		blocks[block] = true
	}
	for _, block := range sortedKeys(blocks) {
		path := "environments." + block
		if block != v1alpha1.OverridePullRequests && !previewName.MatchString(block) {
			problems = append(problems, Problem{Path: path, Message: fmt.Sprintf(
				`%q is neither "pr" (every preview) nor the name of a preview, such as "shop-pr-12"; production runs the services as they are written above`, block)})
			continue
		}
		index := map[string]int{}
		for i, override := range s.Environments[block].Services {
			at := fmt.Sprintf("%s.services[%d].name", path, i)
			if _, twice := index[override.Name]; twice {
				problems = append(problems, Problem{Path: at, Message: fmt.Sprintf("service %q is listed twice", override.Name)})
			} else if !known[override.Name] {
				problems = append(problems, Problem{Path: at, Message: fmt.Sprintf("there is no service %q in this stack", override.Name)})
			}
			index[override.Name] = i
		}
		if len(problems) > 0 {
			continue
		}
		for _, p := range Validate(ForPreview(s, block, v1alpha1.PreviewOverrides{})) {
			// Point at the block's own entry for the service.
			if m := servicePath.FindStringSubmatchIndex(p.Path); m != nil {
				var i int
				_, _ = fmt.Sscanf(p.Path, "services[%d]", &i)
				if at, listed := index[s.Services[i].Name]; listed {
					p.Path = fmt.Sprintf("services[%d]%s", at, p.Path[m[1]:])
				}
			}
			p.Path = path + "." + p.Path
			problems = append(problems, p)
		}
	}
	return problems
}

// Skipped returns the services a focused preview does not run: those that
// are not affected and that no service it does run refers to. production and
// preview are both as ForPreview gives them, so a difference is one that
// matters to a preview. files are the files the pull request changes; asked
// reports whether a person wants a service deployed regardless.
func Skipped(production, preview *v1alpha1.Stack, data Data, files []string, asked func(service string) bool) []string {
	needed := map[string]bool{}
	for _, change := range Diff(production, preview) {
		needed[change.Service] = change.Type != Removed
	}
	services := byName(preview)
	var next []string
	for name, svc := range services {
		if needed[name] || Affected(svc, files) || asked(name) {
			needed[name] = true
			next = append(next, name)
		}
	}
	for len(next) > 0 {
		svc := services[next[0]]
		next = next[1:]
		for _, name := range references(preview, svc, data) {
			if !needed[name] {
				needed[name] = true
				next = append(next, name)
			}
		}
	}
	var skipped []string
	for name := range services {
		if !needed[name] {
			skipped = append(skipped, name)
		}
	}
	slices.Sort(skipped)
	return skipped
}

// references returns the services whose address one service's env values use.
// The values are filled in with a marker in place of every address, so that
// however a template is written, an address that ends up in it is found.
func references(s *v1alpha1.Stack, svc v1alpha1.Service, data Data) []string {
	const mark = "\x00"
	data = data.forService(svc.Name)
	data.Services = map[string]ServiceRef{}
	for _, other := range s.Services {
		if other.Type == v1alpha1.ServiceWeb {
			data.Services[other.Name] = ServiceRef{URL: mark + other.Name + mark, PublicURL: mark + other.Name + mark}
		}
	}
	var names []string
	for _, value := range svc.Env {
		filled, err := execute(value, data)
		if err != nil {
			continue // Validate has tried them all
		}
		parts := strings.Split(filled, mark)
		for i := 1; i < len(parts); i += 2 {
			names = append(names, parts[i])
		}
	}
	return names
}

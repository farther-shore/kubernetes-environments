package controller

import (
	"context"
	"errors"
	"slices"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/source"
	"github.com/farther-shore/kubernetes-environments/internal/stack"
)

// scope is which services of its stack a preview runs, and at which commit.
type scope struct {
	// skipped services are not run at all.
	skipped []string
	// commits are the services that stay on an earlier commit.
	commits map[string]string
}

// previewScope decides what a push to a pull request deploys. Whenever the
// Git host cannot say for certain what changed, everything is deployed.
// stackFile is where the stack file is: what the pull request changes in it
// is judged against the branch it is to be merged into, not against
// production, which need not be there and can be releases behind.
func previewScope(ctx context.Context, src source.Source, cfg v1alpha1.PreviewsSpec, pr source.PullRequest,
	parsed *v1alpha1.Stack, stackFile string, existing *v1alpha1.Environment, name string) (scope, error) {
	var out scope
	if cfg.Focused {
		changed, known, err := compare(ctx, src, pr.BaseRef, pr.HeadSHA)
		if err != nil {
			return out, err
		}
		if known {
			before, err := baseStack(ctx, src, pr.BaseRef, stackFile)
			if err != nil {
				return out, err
			}
			env := &v1alpha1.Environment{}
			env.Name, env.Spec.Kind, env.Spec.PullRequest, env.Spec.Commit = name, v1alpha1.KindPreview, pr.Number, pr.HeadSHA
			out.skipped = stack.Skipped(stack.ForPreview(before, name, cfg.Overrides), stack.ForPreview(parsed, name, cfg.Overrides),
				stack.DataFor(env), changed.Files, func(service string) bool { return pr.HasLabel(v1alpha1.DeployLabelPrefix + service) })
		}
	}

	if existing == nil || !managed(existing) {
		return out, nil
	}
	if existing.Spec.Commit == pr.HeadSHA {
		out.commits = existing.Spec.ServiceCommits
		return out, nil
	}
	// A service that came up on the commit before stays on it when the push
	// changes nothing it watches. One that did not come up moves: the new
	// commit may be what repairs it. So does one whose image is another now:
	// that image need not exist for the commit before.
	stays := map[string]bool{}
	if existing.Status.ObservedCommit == existing.Spec.Commit {
		for _, svc := range existing.Status.Services {
			stays[svc.Name] = svc.Ready && !existing.Spec.Skips(svc.Name)
		}
	}
	for _, change := range stack.Diff(stack.ForPreview(&existing.Spec.Stack, name, cfg.Overrides), stack.ForPreview(parsed, name, cfg.Overrides)) {
		if slices.ContainsFunc(change.Fields, func(f stack.FieldChange) bool { return f.Field == "image" }) {
			stays[change.Service] = false
		}
	}
	var candidates []v1alpha1.Service
	for _, svc := range parsed.Services {
		if stays[svc.Name] && len(svc.WatchPaths) > 0 {
			candidates = append(candidates, svc)
		}
	}
	if len(candidates) == 0 {
		return out, nil
	}
	pushed, known, err := compare(ctx, src, existing.Spec.Commit, pr.HeadSHA)
	if err != nil || !known || !pushed.Follows {
		return out, err
	}
	for _, svc := range candidates {
		if !stack.Affected(svc, pushed.Files) {
			if out.commits == nil {
				out.commits = map[string]string{}
			}
			out.commits[svc.Name] = existing.Spec.CommitOf(svc.Name)
		}
	}
	return out, nil
}

// baseStack is the stack a pull request's base branch declares. A branch
// without a stack file that can be used declares nothing: every service of
// the pull request is then new.
func baseStack(ctx context.Context, src source.Source, branch, stackFile string) (*v1alpha1.Stack, error) {
	data, err := src.ReadFile(ctx, branch, stackFile)
	if errors.Is(err, source.ErrNotFound) {
		return &v1alpha1.Stack{}, nil
	}
	if err != nil {
		return nil, err
	}
	if parsed, err := stack.Parse(data); err == nil {
		return parsed, nil
	}
	return &v1alpha1.Stack{}, nil
}

// compare asks what head changes since it left base. known is false when the
// host cannot give the whole answer.
func compare(ctx context.Context, src source.Source, base, head string) (changed source.Comparison, known bool, err error) {
	changed, err = src.Compare(ctx, base, head)
	if errors.Is(err, source.ErrNotFound) {
		return changed, false, nil
	}
	return changed, err == nil && !changed.Partial, err
}

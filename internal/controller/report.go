package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/source"
	"github.com/farther-shore/kubernetes-environments/internal/stack"
)

// Commit status contexts.
const (
	// StatusDeploy says whether a commit's environment is up.
	StatusDeploy = "environments/deploy"
	// StatusPromotion says whether what a pull request changes is safe for production.
	StatusPromotion = "environments/promotion"
)

// CommentMarker is the hidden line that identifies the operator's comment
// on a pull request, so that it is updated in place instead of repeated.
func CommentMarker(project *v1alpha1.Project) string {
	return fmt.Sprintf("<!-- kubernetes-environments:%s/%s -->", project.Namespace, project.Name)
}

// reporter sends comments and commit statuses, skipping whatever was already
// sent with the same content.
type reporter struct {
	ctx context.Context
	src source.Source
	st  *projectState
	// suffix is added to commit status names; see statusSuffix.
	suffix string
	// touched are the things that still exist this round; memory of
	// anything else is dropped.
	touched map[string]bool
	stopped bool
	err     error
}

// send reports whether the content is there now.
func (r *reporter) send(key, content string, do func() error) bool {
	r.touched[key] = true
	sum := sha256.Sum256([]byte(content))
	fingerprint := hex.EncodeToString(sum[:])
	if r.st.sent[key] == fingerprint {
		return true
	}
	if r.stopped {
		return false
	}
	if err := do(); err != nil {
		var limited *source.RateLimitError
		r.stopped = errors.As(err, &limited)
		if r.err == nil {
			r.err = err
		}
		return false
	}
	r.st.sent[key] = fingerprint
	return true
}

func (r *reporter) status(sha, statusContext, state, description, url string) {
	statusContext += r.suffix
	r.send("status/"+sha+"/"+statusContext, state+"\x00"+description+"\x00"+url, func() error {
		return r.src.SetCommitStatus(r.ctx, sha, statusContext, state, description, url)
	})
}

func (r *reporter) comment(pullRequest int, marker, body string) bool {
	return r.send(fmt.Sprintf("comment/%d", pullRequest), body, func() error {
		return r.src.UpsertComment(r.ctx, pullRequest, marker, body)
	})
}

// report brings the Git host's view (one comment per pull request, commit
// statuses) in line with the cluster. It only reads the cluster and the
// last poll, so it is safe to run on every Environment change.
func (r *ProjectReconciler) report(ctx context.Context, project *v1alpha1.Project, src source.Source, st *projectState, envs map[string]*v1alpha1.Environment) error {
	suffix, err := r.statusSuffix(ctx, project)
	if err != nil {
		return err
	}
	rep := &reporter{ctx: ctx, src: src, st: st, suffix: suffix, touched: map[string]bool{}}
	marker := CommentMarker(project)
	if st.teardown == nil {
		st.teardown = map[int]removal{}
	}
	// What is known about previews that are being removed, by pull request.
	for _, env := range envs {
		if env.Spec.Kind == v1alpha1.KindPreview && managed(env) && !env.DeletionTimestamp.IsZero() {
			st.teardown[env.Spec.PullRequest] = removalOf(env)
		}
	}

	production := envs[r.environmentName(project, v1alpha1.KindProduction, 0)]
	if production != nil && managed(production) {
		rep.deployStatus(StatusDeploy, production, st.production.branchState)
	}
	for _, name := range sortedKeys(st.persistent) {
		// Under a name of its own: production may run the same commit.
		if env := envs[r.persistentName(project, name)]; env != nil && managed(env) && env.DeletionTimestamp.IsZero() {
			rep.deployStatus(StatusDeploy+"/"+name, env, st.persistent[name])
		}
	}

	numbers := make([]int, 0, len(st.previews))
	for number := range st.previews {
		numbers = append(numbers, number)
	}
	sort.Ints(numbers)
	for _, number := range numbers {
		p := st.previews[number]
		// What the pull request does to production, once the commit is the one env runs.
		promotes := func(env *v1alpha1.Environment) (*promotion, error) {
			if !productionEnabled(project) {
				// Production is another cluster's: this one cannot say
				// what a pull request would change there.
				return nil, nil
			}
			promo, err := r.promotion(ctx, project, production, env)
			if err == nil {
				rep.status(p.pr.HeadSHA, StatusPromotion, promo.state(), promo.summary(), "")
			}
			return promo, err
		}
		if p.removed != "" {
			if p.awaiting {
				rep.status(p.pr.HeadSHA, StatusDeploy, source.StatePending, "waiting for a maintainer to approve this commit for a preview", "")
			}
			if p.queued {
				rep.status(p.pr.HeadSHA, StatusDeploy, source.StatePending, "waiting for a place: every preview the project may run at once is taken", "")
			}
			said := st.teardown[number]
			if envs[p.name] == nil {
				said.progress = ""
			}
			text := said.progress + said.notes
			if env := envs[p.runsAs]; env != nil && env.Spec.Commit == p.pr.HeadSHA && st.persistent[env.Spec.Name].problem == "" {
				promo, err := promotes(env)
				if err != nil {
					return err
				}
				if promo != nil {
					text += "\n" + promo.text()
				}
			}
			rep.comment(number, marker, fmt.Sprintf("%s\n### Preview environment `%s`\n\nThis pull request has no preview environment: %s.\n%s",
				marker, p.name, p.removed, text))
			continue
		}
		env := envs[p.name]
		if env == nil {
			continue
		}
		if env.DeletionTimestamp.IsZero() {
			delete(st.teardown, number)
		}
		if p.held != "" && env.Spec.Commit != p.pr.HeadSHA {
			rep.status(p.pr.HeadSHA, StatusDeploy, source.StatePending, "waiting for a maintainer to approve this commit for a preview", "")
		}
		rep.deployStatus(StatusDeploy, env, branchState{p.pr.HeadSHA, p.problem})
		var promo *promotion
		if p.problem == "" && env.Spec.Commit == p.pr.HeadSHA {
			var err error
			if promo, err = promotes(env); err != nil {
				return err
			}
		}
		rep.comment(number, marker, previewComment(marker, env, p, promo))
	}

	// Previews being removed whose pull request is closed or merged: say how
	// the removal is going, most of all when it needs a person, and that it
	// is over.
	for number, said := range st.teardown {
		if st.previews[number] != nil {
			continue
		}
		name := r.environmentName(project, v1alpha1.KindPreview, number)
		env, text := envs[name], said.progress+said.notes
		switch {
		case env == nil:
			// Said once; tried again until it could be.
			if rep.comment(number, marker, fmt.Sprintf("%s\n### Preview environment `%s`\n\nThe pull request is closed; its preview environment was removed.\n%s",
				marker, name, said.notes)) {
				delete(st.teardown, number)
			}
		case env.DeletionTimestamp.IsZero():
			delete(st.teardown, number)
		case text != "":
			rep.comment(number, marker, fmt.Sprintf("%s\n### Preview environment `%s`\n\nThe pull request is closed; its preview environment is being removed.\n%s",
				marker, name, text))
		}
	}

	for key := range st.sent {
		if !rep.touched[key] {
			delete(st.sent, key)
		}
	}
	return rep.err
}

// deployStatus reports an environment's state on the commit it runs, and a
// failure on the branch's head commit when that commit's stack is unusable.
func (r *reporter) deployStatus(statusContext string, env *v1alpha1.Environment, at branchState) {
	if at.problem != "" && at.head != "" {
		r.status(at.head, statusContext, source.StateFailure, at.problem, "")
		if env.Spec.Commit == at.head {
			return
		}
	}
	state, description := deployState(env)
	r.status(env.Spec.Commit, statusContext, state, description, outsideURL(env))
}

// deployState turns an Environment's conditions into a commit status.
func deployState(env *v1alpha1.Environment) (state, description string) {
	find := func(t string) *metav1.Condition { return meta.FindStatusCondition(env.Status.Conditions, t) }
	current := func(c *metav1.Condition) bool { return c != nil && c.ObservedGeneration == env.Generation }
	resolved, phases, workloads, secrets := find(v1alpha1.ConditionSourceResolved), find(v1alpha1.ConditionPhasesReady),
		find(v1alpha1.ConditionWorkloadsReady), find(v1alpha1.ConditionSecretsMissing)
	_, newerCommitBroken := env.Annotations[v1alpha1.AnnotationSourceError]

	switch {
	case !current(resolved):
		return source.StatePending, "waiting for the operator to pick up this commit"
	case resolved.Status == metav1.ConditionFalse && resolved.Reason == "ProjectNotFound":
		return source.StatePending, resolved.Message
	case resolved.Status == metav1.ConditionFalse && !newerCommitBroken:
		return source.StateFailure, resolved.Message
	case current(workloads) && workloads.Reason == v1alpha1.ReasonFailing:
		// Also before the commit counts as deployed: the cluster may have
		// refused something of it.
		return source.StateFailure, workloads.Message
	case !current(phases) || phases.Status != metav1.ConditionTrue:
		if phases != nil && current(phases) {
			summary, _, _ := strings.Cut(phases.Message, "\n")
			if phases.Reason == v1alpha1.ReasonPhaseFailed {
				return source.StateFailure, summary
			}
			return source.StatePending, summary
		}
		return source.StatePending, "preparing the environment"
	case !current(workloads) || env.Status.ObservedCommit != env.Spec.Commit:
		return source.StatePending, "deploying"
	case secrets != nil && secrets.Status == metav1.ConditionTrue:
		return source.StateFailure, secrets.Message
	case workloads.Status == metav1.ConditionTrue:
		return source.StateSuccess, workloads.Message
	}
	return source.StatePending, workloads.Message
}

// outsideURL is the first service URL that is not an in-cluster address.
func outsideURL(env *v1alpha1.Environment) string {
	for _, svc := range env.Status.Services {
		if svc.URL != "" && !inCluster(svc.URL) {
			return svc.URL
		}
	}
	return ""
}

func inCluster(url string) bool { return strings.Contains(url, ".svc:") }

// promotion is what a pull request would do to production: when it is
// merged or, under the Release trigger, with the release after that. It is
// compared with what production runs now.
type promotion struct {
	// released: production goes out with releases, so merging alone changes
	// nothing there.
	released bool
	// production is false when there is no production environment to
	// compare with yet; everything is then new.
	production bool
	retain     bool
	changes    []stack.Change
	// missingSecrets lists, per service, the secret values production
	// would lack once it runs the change.
	missingSecrets []string
}

func (r *ProjectReconciler) promotion(ctx context.Context, project *v1alpha1.Project, production, preview *v1alpha1.Environment) (*promotion, error) {
	p := &promotion{retain: project.Spec.Production.RemovalPolicy != v1alpha1.RemovalDelete,
		released: project.Spec.Production.Trigger != v1alpha1.TriggerPush}
	if production == nil || len(production.Spec.Stack.Services) == 0 {
		p.changes = stack.Diff(nil, &preview.Spec.Stack)
		return p, nil
	}
	p.production = true
	p.changes = stack.Diff(&production.Spec.Stack, &preview.Spec.Stack)
	if production.Status.ObservedCommit == "" {
		return p, nil // production is not deployed yet; its Secrets cannot be judged
	}
	secrets := &secretResolver{reader: r.Client, namespace: production.Name, shared: production.Status.SharedSecrets}
	for _, svc := range preview.Spec.Stack.Services {
		if len(svc.SecretEnv) == 0 {
			continue
		}
		resolved, err := secrets.resolve(ctx, svc)
		if err != nil {
			return nil, err
		}
		if len(resolved.missing) > 0 {
			p.missingSecrets = append(p.missingSecrets, fmt.Sprintf("`%s` needs `%s`", svc.Name, strings.Join(resolved.missing, "`, `")))
		}
	}
	return p, nil
}

func (p *promotion) state() string {
	if len(p.missingSecrets) > 0 {
		return source.StateFailure
	}
	return source.StateSuccess
}

func (p *promotion) summary() string {
	if len(p.missingSecrets) > 0 {
		return "production is missing secret values this change needs: " + strings.ReplaceAll(strings.Join(p.missingSecrets, "; "), "`", "")
	}
	count := map[stack.ChangeType]int{}
	for _, c := range p.changes {
		count[c.Type]++
	}
	by := "merging"
	if p.released {
		by = "the next release"
	}
	if len(p.changes) == 0 {
		return by + " does not change production's services"
	}
	return fmt.Sprintf("%s adds %d, changes %d and removes %d production services",
		by, count[stack.Added], count[stack.Changed], count[stack.Removed])
}

// previewComment renders the one comment a pull request carries.
func previewComment(marker string, env *v1alpha1.Environment, p *preview, promo *promotion) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n### Preview environment `%s`\n\n", marker, env.Name)

	state, description := deployState(env)
	icon := map[string]string{source.StateSuccess: "✅", source.StateFailure: "❌", source.StatePending: "⏳"}[state]
	phase := env.Status.Phase
	if phase == "" {
		phase = v1alpha1.PhasePending
	}
	fmt.Fprintf(&b, "%s **%s** at commit `%s`", icon, phase, stack.ShortCommit(env.Spec.Commit))
	if state != source.StateSuccess && description != "" {
		fmt.Fprintf(&b, ": %s", description)
	}
	b.WriteString("\n\n")
	if phases := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionPhasesReady); phases != nil && phases.Status == metav1.ConditionFalse {
		if _, detail, ok := strings.Cut(phases.Message, "\n"); ok {
			b.WriteString(codeBlock(detail))
		}
	}
	if p.problem != "" {
		fmt.Fprintf(&b, "> ❌ The newest commit cannot be deployed: %s\n\n", p.problem)
	}
	if p.held != "" {
		fmt.Fprintf(&b, "> ⏸ Waiting for approval: %s.\n\n", p.held)
	}
	if p.paused && env.Spec.Commit != p.pr.HeadSHA {
		fmt.Fprintf(&b, "> ⏸ Paused by label: the environment stays on `%s` while the pull request is at `%s`.\n\n",
			stack.ShortCommit(env.Spec.Commit), stack.ShortCommit(p.pr.HeadSHA))
	}

	if len(env.Status.Services) > 0 {
		b.WriteString("| Service | Ready | URL |\n|---|---|---|\n")
		for _, svc := range env.Status.Services {
			ready := "✅"
			if !svc.Ready {
				ready = "⏳ " + svc.Message
			}
			url := svc.URL
			if url == "" {
				url = "–"
			} else if inCluster(url) {
				url = "`" + url + "` (inside the cluster only)"
			}
			if commit := env.Spec.CommitOf(svc.Name); commit != env.Spec.Commit {
				ready += fmt.Sprintf(" on `%s`: nothing it watches changed since", stack.ShortCommit(commit))
			}
			fmt.Fprintf(&b, "| `%s` | %s | %s |\n", svc.Name, ready, url)
		}
		b.WriteString("\n")
	}
	if skipped := env.Spec.SkippedServices; len(skipped) > 0 {
		fmt.Fprintf(&b, "⏭ **Skipped**, because this pull request does not affect them: `%s`. To deploy one anyway, add the label `%s<service>`, such as `%s%s`.\n\n",
			strings.Join(skipped, "`, `"), v1alpha1.DeployLabelPrefix, v1alpha1.DeployLabelPrefix, skipped[0])
	}

	if promo != nil {
		b.WriteString(promo.text())
	}
	return b.String()
}

// text says what the pull request does to production, for the comment on it.
func (promo *promotion) text() string {
	var b strings.Builder
	before := "merging"
	switch {
	case !promo.released:
		b.WriteString("#### What merging will change in production\n\n")
		if !promo.production {
			b.WriteString("There is no production environment yet; merging creates it with these services.\n\n")
		}
	case !promo.production:
		before = "the first release"
		b.WriteString("#### What this pull request will change in production\n\n")
		b.WriteString("Merging does not change production. There is no production environment yet; the first release creates it, with these services once this is merged.\n\n")
	default:
		before = "the next release"
		b.WriteString("#### What this pull request will change in production\n\n")
		b.WriteString("Merging does not change production: this goes out with the next release. Compared with what production runs now:\n\n")
	}
	if len(promo.changes) == 0 {
		b.WriteString("Nothing: the services are the same as in production.\n")
	}
	for _, change := range promo.changes {
		switch change.Type {
		case stack.Added:
			fmt.Fprintf(&b, "- ➕ `%s` is added\n", change.Service)
		case stack.Removed:
			if promo.retain {
				fmt.Fprintf(&b, "- ➖ `%s` is removed from the stack. It keeps running in production, labelled orphaned, until someone deletes it (removal policy `Retain`)\n", change.Service)
			} else {
				fmt.Fprintf(&b, "- ➖ `%s` is removed and deleted from production (removal policy `Delete`)\n", change.Service)
			}
		case stack.Changed:
			fmt.Fprintf(&b, "- ✏️ `%s` changes:\n", change.Service)
			for _, f := range change.Fields {
				fmt.Fprintf(&b, "  - `%s`: %s → %s\n", f.Field, quote(f.From), quote(f.To))
			}
		}
	}
	if len(promo.missingSecrets) > 0 {
		fmt.Fprintf(&b, "\n> ⚠️ **Production is missing secret values this change needs:** %s. Add them to production before %s, or the affected services will not be deployed.\n",
			strings.Join(promo.missingSecrets, "; "), before)
	}
	return b.String()
}

func quote(value string) string {
	if value == "" {
		return "_unset_"
	}
	return "`" + strings.ReplaceAll(value, "`", "'") + "`"
}

// codeBlock renders text, such as a log excerpt, so that Markdown leaves it alone.
func codeBlock(text string) string {
	return "```text\n" + strings.ReplaceAll(strings.TrimRight(text, "\n"), "```", "` ` `") + "\n```\n\n"
}

// removalOf says how the removal of an environment is going: what it
// waits for (with any log excerpt) and the notes recorded on the way.
func removalOf(env *v1alpha1.Environment) removal {
	var b, notes strings.Builder
	if c := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionTerminating); c != nil && c.Message != "" {
		summary, detail, _ := strings.Cut(c.Message, "\n")
		icon := "⏳"
		if c.Reason == v1alpha1.ReasonPhaseFailed {
			icon = "❌"
		}
		fmt.Fprintf(&b, "\n%s Removing the environment: %s\n\n", icon, summary)
		if detail != "" {
			b.WriteString(codeBlock(detail))
		}
	}
	for _, note := range env.Status.TeardownNotes {
		fmt.Fprintf(&notes, "\n> ⚠️ %s\n", note)
	}
	return removal{progress: b.String(), notes: notes.String()}
}

// statusSuffix keeps two Projects that follow the same repository from
// overwriting each other's commit statuses. The oldest of them reports as
// plain "environments/deploy"; every other one adds its own name, as in
// "environments/deploy (team-b/shop)".
func (r *ProjectReconciler) statusSuffix(ctx context.Context, project *v1alpha1.Project) (string, error) {
	var all v1alpha1.ProjectList
	if err := r.List(ctx, &all); err != nil {
		return "", err
	}
	same := func(a, b v1alpha1.Repository) bool {
		return strings.EqualFold(a.Owner, b.Owner) && strings.EqualFold(a.Name, b.Name) &&
			strings.TrimRight(a.APIURL, "/") == strings.TrimRight(b.APIURL, "/")
	}
	older := func(a, b *v1alpha1.Project) bool {
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		return a.Namespace+"/"+a.Name < b.Namespace+"/"+b.Name
	}
	for i := range all.Items {
		other := &all.Items[i]
		if other.UID == project.UID || !same(other.Spec.Repository, project.Spec.Repository) {
			continue
		}
		if older(other, project) {
			return fmt.Sprintf(" (%s/%s)", project.Namespace, project.Name), nil
		}
	}
	return "", nil
}

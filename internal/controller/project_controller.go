package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/naming"
	"github.com/farther-shore/kubernetes-environments/internal/netguard"
	"github.com/farther-shore/kubernetes-environments/internal/source"
	"github.com/farther-shore/kubernetes-environments/internal/stack"
)

const (
	// credentialsRetryInterval re-checks a project whose token is missing.
	credentialsRetryInterval = 30 * time.Second
	// maxRateLimitWait caps how long a rate-limited project sleeps.
	maxRateLimitWait = 15 * time.Minute
	// failedPollRetryInterval retries a failed poll sooner than a long poll interval would.
	failedPollRetryInterval = time.Minute
	// defaultPollTimeout bounds everything one poll asks of the Git host.
	defaultPollTimeout = 2 * time.Minute
	// sourceTimeout bounds one request to the Git host.
	sourceTimeout = 30 * time.Second
)

// SourceFactory builds the Source for a project. token is the content of the
// project's credentials Secret.
type SourceFactory func(project *v1alpha1.Project, token string) source.Source

// GitHubSource is the SourceFactory used outside tests. Its requests only
// go where guard lets them: the Project's token is never sent to an address
// inside the cluster, and never follows a redirect to another host.
func GitHubSource(guard *netguard.Policy) SourceFactory {
	return func(project *v1alpha1.Project, token string) source.Source {
		repo := project.Spec.Repository
		return source.NewGitHub(source.GitHubOptions{
			BaseURL: repo.APIURL, Owner: repo.Owner, Repo: repo.Name, Token: token, HTTPClient: guard.Client(sourceTimeout),
		})
	}
}

// ProjectReconciler follows one Git repository per Project: it polls the Git
// host, keeps one production Environment and one preview Environment per
// open pull request, and reports their state back on the pull requests.
type ProjectReconciler struct {
	client.Client
	// APIReader reads straight from the API server.
	APIReader client.Reader
	// OperatorNamespace is where the operator runs; projects in it get the
	// shortest environment names.
	OperatorNamespace string
	// DefaultPollInterval applies to projects that do not set one.
	DefaultPollInterval time.Duration
	NewSource           SourceFactory
	// Guard decides which repository.apiURL a Project may name.
	Guard *netguard.Policy
	// TrustProjects says that a Project may widen its environments'
	// network (spec.egress) and label their namespaces (spec.namespace).
	TrustProjects bool
	// Concurrency is how many projects are worked on at once. Default 4.
	Concurrency int
	// MinPollGap is the shortest time between two polls of one project,
	// however often a poll is asked for. Zero: no limit.
	MinPollGap time.Duration
	// PollTimeout bounds one poll. Default two minutes.
	PollTimeout time.Duration
	// Now defaults to time.Now.
	Now func() time.Time

	mu     sync.Mutex
	states map[types.NamespacedName]*projectState
}

// projectState is what the controller remembers about a project between
// reconciles. It is rebuilt from the Git host and the cluster after a restart.
type projectState struct {
	source    source.Source
	sourceKey string

	// nextPoll is when the Git host is asked again.
	nextPoll      time.Time
	syncRequested string
	// lastPoll and synced are the outcome of the last poll. They are kept
	// here, not only in the Project's status, so that every reconcile can
	// write the whole status again.
	lastPoll time.Time
	synced   pollOutcome

	// production and persistent describe what the environments that live on
	// follow, as of the last poll; persistent is by the name the Project
	// gives the environment.
	production productionState
	persistent map[string]branchState
	// previews are the open pull requests of the last poll that have, had
	// or were refused an environment.
	previews map[int]*preview
	// sent remembers what was last reported where, so that nothing is sent twice.
	sent map[string]string
	// teardown is what to say, by pull request, about a preview that is
	// being removed.
	teardown map[int]removal
}

// branchState is what an environment follows, as of the last poll.
type branchState struct {
	// head is the commit it is to run: the newest of its branch or, for
	// production under the Release trigger, that of the newest release.
	head string
	// problem: why the head commit's stack file cannot be used.
	problem string
}

// productionState is what production follows, as of the last poll.
type productionState struct {
	branchState
	// release is the tag of the release production runs. Empty under the
	// Push trigger.
	release string
	// off: the Project says this cluster does not run production.
	off bool
	// waiting: the trigger is Release and nothing was released yet. head is
	// then the commit production stays on, if there is a production.
	waiting bool
	// branch and branchHead, under the Release trigger, are the production
	// branch and its newest commit when that is not the released one.
	branch, branchHead string
}

// summary says in one clause where production is.
func (p productionState) summary() string {
	switch {
	case p.off:
		return "this cluster does not run production (spec.production.enabled is false)"
	case p.waiting && p.head == "":
		return "there is no production environment yet: production goes out with the first published release. " +
			"Publish a release on GitHub, or set spec.production.trigger to Push to run the newest commit of the branch"
	case p.waiting:
		return fmt.Sprintf("production stays at commit %s until the first release is published. "+
			"Publish a release on GitHub, or set spec.production.trigger to Push to run the newest commit of the branch", stack.ShortCommit(p.head))
	case p.release == "":
		return "production is at commit " + stack.ShortCommit(p.head)
	case p.branchHead != "":
		return fmt.Sprintf("production is at release %s, commit %s; %s is at commit %s, which goes out with the next release",
			p.release, stack.ShortCommit(p.head), p.branch, stack.ShortCommit(p.branchHead))
	}
	return fmt.Sprintf("production is at release %s, commit %s", p.release, stack.ShortCommit(p.head))
}

// removal is what there is to say about a preview that is being removed.
type removal struct {
	// progress is what the removal waits for. It means nothing once the
	// preview is gone; the notes are still worth reading then.
	progress, notes string
}

// pollOutcome is the Synced condition a poll produced.
type pollOutcome struct {
	ok              bool
	reason, message string
}

// preview is one open pull request as of the last poll.
type preview struct {
	pr   source.PullRequest
	name string
	// paused: the pause label is on; the environment stays on its commit.
	paused bool
	// problem: why the head commit's stack file cannot be used.
	problem string
	// removed: why the pull request has no environment (any more).
	removed string
	// runsAs is the environment that already runs the pull request's
	// branch, when that is one the project lists in spec.environments.
	runsAs string
	// awaiting: the pull request waits for a maintainer's approval. Said
	// on the pull request even when it never had an environment.
	awaiting bool
	// queued: the pull request waits for a place (previews.max).
	queued bool
	// held: why the environment stays on an older commit although nobody
	// paused it (a commit pushed after the approval).
	held string
}

// SetupWithManager registers the controller.
func (r *ProjectReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.NewSource == nil {
		r.NewSource = GitHubSource(r.Guard)
	}
	if r.Concurrency <= 0 {
		r.Concurrency = 4
	}
	if r.PollTimeout <= 0 {
		r.PollTimeout = defaultPollTimeout
	}
	r.states = map[types.NamespacedName]*projectState{}
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.Concurrency}).
		For(&v1alpha1.Project{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Watches(&v1alpha1.Environment{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return []reconcile.Request{{NamespacedName: projectKey(obj.(*v1alpha1.Environment).Spec.ProjectRef)}}
		})).
		Complete(r)
}

func (r *ProjectReconciler) state(key types.NamespacedName) *projectState {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.states[key]
	if st == nil {
		st = &projectState{sent: map[string]string{}}
		r.states[key] = st
	}
	return st
}

func (r *ProjectReconciler) forget(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.states, key)
}

// Reconcile implements reconcile.Reconciler.
func (r *ProjectReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	project := &v1alpha1.Project{}
	if err := r.Get(ctx, req.NamespacedName, project); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !project.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, project)
	}
	if !controllerutil.ContainsFinalizer(project, v1alpha1.Finalizer) {
		before := project.DeepCopy()
		controllerutil.AddFinalizer(project, v1alpha1.Finalizer)
		if err := r.Patch(ctx, project, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := project.DeepCopy()
	result, err := r.reconcile(ctx, project)
	if retry, statusErr := patchStatus(ctx, r.Client, project, before, before.Status, project.Status); retry || statusErr != nil {
		return ctrl.Result{RequeueAfter: staleRetryInterval}, errors.Join(err, statusErr)
	}
	return result, err
}

func (r *ProjectReconciler) reconcile(ctx context.Context, project *v1alpha1.Project) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	st := r.state(client.ObjectKeyFromObject(project))
	condition := func(conditionType string, ok bool, reason, message string) {
		setCondition(&project.Status.Conditions, project.Generation, conditionType, boolStatus(ok), reason, message)
	}

	// The token is only ever sent where the operator is allowed to send it.
	if err := r.Guard.CheckURL("spec.repository.apiURL", project.Spec.Repository.APIURL); err != nil {
		condition(v1alpha1.ProjectSynced, false, "APIURLNotAllowed", strings.TrimSuffix(err.Error(), " ("+netguard.ErrForbidden.Error()+")"))
		return ctrl.Result{}, nil
	}
	// Reaching into the network around the cluster, and labelling
	// namespaces, is for whoever runs the cluster to allow. A Project that
	// asks without that is not followed at all: nothing of it runs with
	// less than it says it needs, and nobody is left guessing.
	if !r.TrustProjects && (len(project.Spec.Egress) > 0 || project.Spec.Namespace != nil) {
		condition(v1alpha1.ProjectSynced, false, "NotAllowed",
			"the Project sets spec.egress or spec.namespace, which the operator applies only where Projects are trusted with them: "+
				"they open the network around the cluster to the project's services and change how its namespaces are treated. "+
				"Whoever installed the operator can allow it with trustedProjects=true in the chart's values; otherwise remove the two fields")
		return ctrl.Result{}, nil
	}
	src, err := r.sourceFor(ctx, project, st)
	if err != nil {
		condition(v1alpha1.ProjectSynced, false, "CredentialsUnavailable", err.Error())
		return ctrl.Result{RequeueAfter: credentialsRetryInterval}, nil
	}
	envs, err := r.environments(ctx, project)
	if err != nil {
		return ctrl.Result{}, err
	}

	interval := r.DefaultPollInterval
	if project.Spec.PollInterval != nil {
		interval = project.Spec.PollInterval.Duration
	}
	now := r.Now()
	requested := project.Annotations[v1alpha1.AnnotationSyncRequested]
	due := !now.Before(st.nextPoll) || requested != st.syncRequested
	if due && !st.lastPoll.IsZero() && now.Sub(st.lastPoll) < r.MinPollGap {
		// Asked for again too soon: one project cannot make the operator
		// hammer the Git host. The poll happens when the gap is over.
		due = false
		st.nextPoll = st.lastPoll.Add(r.MinPollGap)
	}
	if due {
		st.nextPoll, st.syncRequested, st.lastPoll = now.Add(interval), requested, now
		pollCtx, cancel := context.WithTimeout(ctx, r.PollTimeout)
		err := r.poll(pollCtx, project, src, st, envs)
		cancel()
		var limited *source.RateLimitError
		switch {
		case errors.As(err, &limited):
			// Come back when the host says we may, not a whole interval later.
			st.nextPoll = now.Add(min(limited.RetryAfter, maxRateLimitWait))
			st.synced = pollOutcome{false, "RateLimited", err.Error()}
		case err != nil:
			logger.Error(err, "polling the Git host")
			st.nextPoll = now.Add(min(interval, failedPollRetryInterval))
			st.synced = pollOutcome{false, "PollFailed", err.Error()}
		case len(st.problems()) > 0:
			st.synced = pollOutcome{false, "StackInvalid", strings.Join(st.problems(), "; ")}
		default:
			reason := "Polled"
			if st.production.off {
				reason = "ProductionOff"
			} else if st.production.waiting {
				reason = "AwaitingRelease"
			}
			st.synced = pollOutcome{true, reason, fmt.Sprintf("%s; %d pull requests are followed", st.production.summary(), len(st.previews))}
		}
	}
	project.Status.LastPollTime = &metav1.Time{Time: st.lastPoll.Truncate(time.Second)}
	project.Status.ObservedProductionSHA = st.production.head
	condition(v1alpha1.ProjectSynced, st.synced.ok, st.synced.reason, st.synced.message)

	if err := r.report(ctx, project, src, st, envs); err != nil {
		logger.Error(err, "reporting to the Git host")
		condition(v1alpha1.ProjectReported, false, "ReportFailed", err.Error())
	} else {
		condition(v1alpha1.ProjectReported, true, "Reported", "pull request comments and commit statuses are up to date")
	}

	project.Status.Environments = nil
	for _, name := range sortedKeys(envs) {
		env := envs[name]
		project.Status.Environments = append(project.Status.Environments, v1alpha1.ProjectEnvironment{
			Name: env.Name, Kind: env.Spec.Kind, PullRequest: env.Spec.PullRequest, SHA: env.Spec.Commit, Phase: env.Status.Phase,
		})
	}
	return ctrl.Result{RequeueAfter: max(st.nextPoll.Sub(r.Now()), time.Second)}, nil
}

// sourceFor returns the project's Source, rebuilding it only when the
// repository or the token changed so that its request cache survives.
func (r *ProjectReconciler) sourceFor(ctx context.Context, project *v1alpha1.Project, st *projectState) (source.Source, error) {
	ref := project.Spec.Repository.CredentialsSecretRef
	data, err := secretData(ctx, r.Client, project.Namespace, ref.Name)
	if err != nil {
		return nil, err
	}
	token := string(data[ref.Key])
	if token == "" {
		return nil, fmt.Errorf("Secret %q in namespace %q must hold the repository token under the key %q", ref.Name, project.Namespace, ref.Key)
	}
	repo := project.Spec.Repository
	sum := sha256.Sum256([]byte(repo.APIURL + "\x00" + repo.Owner + "\x00" + repo.Name + "\x00" + token))
	if key := hex.EncodeToString(sum[:]); st.source == nil || st.sourceKey != key {
		st.source, st.sourceKey = r.NewSource(project, token), key
	}
	return st.source, nil
}

// environments returns the project's Environments by name.
func (r *ProjectReconciler) environments(ctx context.Context, project *v1alpha1.Project) (map[string]*v1alpha1.Environment, error) {
	var list v1alpha1.EnvironmentList
	err := r.List(ctx, &list, client.MatchingFields{projectRefIndex: project.Namespace + "/" + project.Name})
	if err != nil {
		return nil, err
	}
	envs := make(map[string]*v1alpha1.Environment, len(list.Items))
	for i := range list.Items {
		envs[list.Items[i].Name] = &list.Items[i]
	}
	return envs, nil
}

// productionEnabled reports whether this cluster runs the Project's production.
func productionEnabled(project *v1alpha1.Project) bool {
	return project.Spec.Production.Enabled == nil || *project.Spec.Production.Enabled
}

func managed(env *v1alpha1.Environment) bool {
	return env.Labels[v1alpha1.LabelManagedBy] == v1alpha1.ManagedByValue
}

func (r *ProjectReconciler) environmentName(project *v1alpha1.Project, kind v1alpha1.EnvironmentKind, pullRequest int) string {
	return naming.EnvironmentName(r.OperatorNamespace, project.Namespace, project.Name, kind, pullRequest)
}

func (r *ProjectReconciler) persistentName(project *v1alpha1.Project, name string) string {
	return naming.PersistentName(r.OperatorNamespace, project.Namespace, project.Name, name)
}

// problems are what is wrong with the branches that environments follow.
func (st *projectState) problems() (all []string) {
	if st.production.problem != "" {
		all = append(all, st.production.problem)
	}
	for _, name := range sortedKeys(st.persistent) {
		if problem := st.persistent[name].problem; problem != "" {
			all = append(all, fmt.Sprintf("environment %q: %s", name, problem))
		}
	}
	return all
}

// branchHead returns the newest commit of a branch of the project's repository.
func branchHead(ctx context.Context, project *v1alpha1.Project, src source.Source, branch string) (string, error) {
	head, err := src.BranchHead(ctx, branch)
	if errors.Is(err, source.ErrNotFound) {
		return "", fmt.Errorf("branch %q was not found in %s/%s: check the repository, the branch and that the token can read it",
			branch, project.Spec.Repository.Owner, project.Spec.Repository.Name)
	}
	return head, err
}

// followBranch brings the environment that follows a branch to its newest commit.
func (r *ProjectReconciler) followBranch(ctx context.Context, project *v1alpha1.Project, src source.Source,
	envs map[string]*v1alpha1.Environment, want wantedEnvironment) (at branchState, err error) {
	if at.head, err = branchHead(ctx, project, src, want.branch); err != nil {
		return at, err
	}
	at.problem, err = r.followCommit(ctx, project, src, envs, want, at.head)
	return at, err
}

// followCommit brings an environment that lives on to a commit. problem is
// why that commit's stack cannot be used.
func (r *ProjectReconciler) followCommit(ctx context.Context, project *v1alpha1.Project, src source.Source,
	envs map[string]*v1alpha1.Environment, want wantedEnvironment, commit string) (problem string, err error) {
	want.commit = commit
	if want.stack, problem, err = r.readStack(ctx, src, project, commit); err != nil {
		return problem, err
	}
	want.problem = problem
	err = r.upsert(ctx, project, envs, want)
	if refused(err) {
		problem = fmt.Sprintf("the cluster refused the stack at commit %s: %s", stack.ShortCommit(commit), refusal(err))
		want.problem = problem
		err = r.upsert(ctx, project, envs, want)
	}
	return problem, err
}

// followProduction brings production to what its trigger says it runs: the
// newest commit of its branch, or the commit of the newest release. Before
// the first release nothing is created, and a production that is there
// stays as it is.
func (r *ProjectReconciler) followProduction(ctx context.Context, project *v1alpha1.Project, src source.Source,
	envs map[string]*v1alpha1.Environment) (at productionState, err error) {
	want := wantedEnvironment{name: r.environmentName(project, v1alpha1.KindProduction, 0),
		kind: v1alpha1.KindProduction, branch: project.Spec.Production.Branch}
	if !productionEnabled(project) {
		// Another cluster runs production. One that is here already is
		// left as it is: production is never removed as a side effect.
		at.off = true
		return at, nil
	}
	if project.Spec.Production.Trigger == v1alpha1.TriggerPush {
		at.branchState, err = r.followBranch(ctx, project, src, envs, want)
		return at, err
	}
	released, err := src.LatestRelease(ctx)
	if errors.Is(err, source.ErrNotFound) {
		at.waiting = true
		if existing := envs[want.name]; existing != nil && managed(existing) {
			at.head = existing.Spec.Commit
		}
		return at, nil
	}
	if err != nil {
		return at, err
	}
	at.head, at.release = released.Commit, released.Tag
	if at.problem, err = r.followCommit(ctx, project, src, envs, want, at.head); err != nil {
		return at, err
	}
	head, err := branchHead(ctx, project, src, want.branch)
	if err == nil && head != at.head {
		at.branch, at.branchHead = want.branch, head
	}
	return at, err
}

// followPersistent does so for every environment in spec.environments and
// deletes those that are not listed any more. What goes wrong with one is
// returned as text and never stops the others; err ends the poll.
func (r *ProjectReconciler) followPersistent(ctx context.Context, project *v1alpha1.Project, src source.Source,
	st *projectState, envs map[string]*v1alpha1.Environment) (failures []string, err error) {
	now, listed := map[string]branchState{}, map[string]bool{}
	for _, entry := range project.Spec.Environments {
		name := r.persistentName(project, entry.Name)
		listed[name] = true
		at, err := r.followBranch(ctx, project, src, envs, wantedEnvironment{
			name: name, kind: v1alpha1.KindPersistent, persistent: entry.Name, branch: entry.Branch})
		if err != nil {
			var limited *source.RateLimitError
			if errors.As(err, &limited) || ctx.Err() != nil {
				return nil, err // nothing else can be asked either
			}
			failures = append(failures, fmt.Sprintf("environment %q: %v", entry.Name, err))
			at = st.persistent[entry.Name]
		}
		now[entry.Name] = at
	}
	st.persistent = now
	for _, name := range sortedKeys(envs) {
		env := envs[name]
		if env.Spec.Kind != v1alpha1.KindPersistent || listed[name] || !managed(env) || !env.DeletionTimestamp.IsZero() {
			continue
		}
		log.FromContext(ctx).Info("deleting an environment that spec.environments does not list any more", "environment", name)
		if err := r.Delete(ctx, env); err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	return failures, nil
}

// poll asks the Git host for the branches environments follow and the open
// pull requests and makes the project's Environments match: created, moved to a
// new commit, or deleted. envs is updated in place.
func (r *ProjectReconciler) poll(ctx context.Context, project *v1alpha1.Project, src source.Source, st *projectState, envs map[string]*v1alpha1.Environment) error {
	logger := log.FromContext(ctx)
	production, err := r.followProduction(ctx, project, src, envs)
	if err == nil || production.head != "" {
		st.production = production
	}
	if err != nil {
		return err
	}
	// What went wrong for single environments and pull requests. One of them
	// never stops the others from being followed, or closed pull requests'
	// from being removed.
	failures, err := r.followPersistent(ctx, project, src, st, envs)
	if err != nil {
		return err
	}

	previews := map[int]*preview{}
	pending := map[int]string{}
	for _, waiting := range project.Status.AwaitingApproval {
		pending[waiting.PullRequest] = waiting.Commit
	}
	stillPending := map[int]string{}
	// How many previews may still be created (previews.max). Every preview
	// that exists holds a place, one that is being removed until it is gone.
	room := func() bool { return true }
	if max := project.Spec.Previews.Max; max != nil {
		room = func() bool {
			held := 0
			for _, env := range envs {
				if env.Spec.Kind == v1alpha1.KindPreview && managed(env) {
					held++
				}
			}
			return held < int(*max)
		}
	}
	follow := func(pr source.PullRequest) error {
		p := &preview{pr: pr, name: r.environmentName(project, v1alpha1.KindPreview, pr.Number)}
		keep, err := r.followPullRequest(ctx, project, src, envs, p, pending, stillPending, room)
		if err != nil {
			var limited *source.RateLimitError
			if errors.As(err, &limited) || ctx.Err() != nil {
				return err // nothing else can be asked either
			}
			logger.Error(err, "following a pull request", "pullRequest", pr.Number)
			keep = true
			if p.problem == "" {
				p.problem = fmt.Sprintf("the operator could not bring the environment to commit %s: %v. It is tried again at the next poll",
					stack.ShortCommit(pr.HeadSHA), err)
				failures = append(failures, fmt.Sprintf("pull request #%d: %v", pr.Number, err))
			}
			p.removed = ""
			// Shown on the Environment too, which keeps its last good commit.
			if existing := envs[p.name]; existing != nil {
				noted := wantedEnvironment{name: p.name, kind: v1alpha1.KindPreview, pullRequest: pr.Number, commit: pr.HeadSHA, problem: p.problem}
				if err := r.upsert(ctx, project, envs, noted); err != nil {
					logger.Error(err, "noting a problem on an environment", "environment", p.name)
				}
			}
		}
		if keep {
			previews[pr.Number] = p
		}
		return nil
	}

	cfg := project.Spec.Previews
	following := cfg.Enabled == nil || *cfg.Enabled
	if following {
		prs, err := src.ListPullRequests(ctx)
		if err != nil {
			return err
		}
		// Lowest number first: a place that frees up goes to the pull
		// request that has waited longest.
		sort.Slice(prs, func(i, j int) bool { return prs[i].Number < prs[j].Number })
		for _, pr := range prs {
			if err := follow(pr); err != nil {
				return err
			}
		}
	}

	// Previews we manage whose pull request is closed, or no longer
	// qualifies, are deleted. A pull request that is merely missing from
	// the list is not taken to be closed: a list read while it changes can
	// leave one out, and so can a Git host having a bad moment. Deleting
	// an environment can delete its database branch, so the pull request is asked about by number first,
	// and anything but a clear "it is closed" keeps the environment.
	names := sortedKeys(envs)
	for _, name := range names {
		env := envs[name]
		if env.Spec.Kind != v1alpha1.KindPreview || !managed(env) {
			continue
		}
		number := env.Spec.PullRequest
		p := previews[number]
		if p != nil && p.removed == "" && p.name == name {
			continue
		}
		if p == nil && following {
			pr, err := src.PullRequest(ctx, number)
			if err != nil {
				var limited *source.RateLimitError
				if errors.As(err, &limited) || ctx.Err() != nil {
					return err
				}
				failures = append(failures, fmt.Sprintf(
					"pull request #%d is not in the list of open pull requests and could not be asked about (%v): its environment is kept", number, err))
				continue
			}
			if pr.Open {
				logger.Info("an open pull request was missing from the list; keeping its environment", "pullRequest", number)
				if err := follow(pr); err != nil {
					return err
				}
				if p = previews[number]; p == nil || p.removed == "" {
					continue
				}
			}
		}
		if env.DeletionTimestamp.IsZero() {
			logger.Info("deleting preview environment", "environment", name, "pullRequest", number)
			if err := r.Delete(ctx, env); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		// It stays in envs until it is really gone: report tells the pull
		// request how the removal is going.
	}
	st.previews = previews

	project.Status.AwaitingApproval = nil
	for number, commit := range stillPending {
		project.Status.AwaitingApproval = append(project.Status.AwaitingApproval, v1alpha1.PendingApproval{PullRequest: number, Commit: commit})
	}
	sort.Slice(project.Status.AwaitingApproval, func(i, j int) bool {
		return project.Status.AwaitingApproval[i].PullRequest < project.Status.AwaitingApproval[j].PullRequest
	})
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "; "))
	}
	return nil
}

// approvalLabel is the label that approves a pull request whose author is
// not a collaborator.
func approvalLabel(cfg v1alpha1.PreviewsSpec) string {
	switch {
	case cfg.ApprovalLabel != "":
		return cfg.ApprovalLabel
	case cfg.RequireLabel != "":
		return cfg.RequireLabel
	}
	return v1alpha1.DefaultApprovalLabel
}

// followPullRequest decides what one open pull request gets and makes its
// Environment match. keep reports whether the pull request is remembered
// (to report on it, and so that its environment is not taken for one whose
// pull request is gone). pending holds the commits that were waiting for
// approval at the last poll; stillPending receives those that wait now.
func (r *ProjectReconciler) followPullRequest(ctx context.Context, project *v1alpha1.Project, src source.Source,
	envs map[string]*v1alpha1.Environment, p *preview, pending, stillPending map[int]string, room func() bool) (keep bool, err error) {
	cfg, pr := project.Spec.Previews, p.pr
	existing := envs[p.name]
	approved := ""
	if existing != nil && managed(existing) {
		approved = existing.Annotations[v1alpha1.AnnotationApprovedCommit]
	}
	// Code from someone who is not one of the repository's own people runs
	// in the cluster only after a maintainer said so, for that one commit.
	// A pull request from a fork is always treated that way.
	outsider := cfg.Authors != v1alpha1.AuthorsAnyone && (pr.Fork || !pr.Collaborator)
	author := "its author is not a collaborator of the repository"
	if pr.Bot {
		// Nobody's collaborator: whether bots get a preview is a setting
		// of its own. A fork is a fork, whoever opened the pull request.
		outsider = !cfg.Bots || pr.Fork && cfg.Authors != v1alpha1.AuthorsAnyone
		if !cfg.Bots {
			author = "a bot opened it and the project's previews.bots is off"
		}
	}
	approve, expired := "", false
	defer func() {
		// The approval stands until it is written down on an environment
		// that lives: not when that failed, not when the environment of an
		// earlier approval is still being removed, and not when the pull
		// request gets no environment for another reason just now.
		env := envs[p.name]
		if approve != "" && (env == nil || !env.DeletionTimestamp.IsZero() || env.Annotations[v1alpha1.AnnotationApprovedCommit] != approve) {
			stillPending[pr.Number] = approve
		}
	}()
	label := approvalLabel(cfg)
	short := stack.ShortCommit(pr.HeadSHA)
	for _, entry := range project.Spec.Environments {
		if entry.Branch == pr.HeadRef && !pr.Fork {
			// Staging to production, most likely. What it would run runs.
			p.runsAs = r.persistentName(project, entry.Name)
			p.removed = fmt.Sprintf("its branch `%s` already runs as `%s`", entry.Branch, p.runsAs)
			return true, nil
		}
	}
	switch {
	case pr.Fork && !cfg.AllowForks:
		p.removed = "pull requests from forks do not get an environment (the project's previews.allowForks is off)"
	case outsider && !pr.HasLabel(label):
		// Seen without the label: from here on, adding the label
		// approves exactly this commit.
		stillPending[pr.Number] = pr.HeadSHA
		p.awaiting = true
		p.removed = fmt.Sprintf("%s, so a maintainer has to approve it first. "+
			"**Maintainers:** this pull request's code will run in your cluster. After reading what it changes, add the label `%s` to approve commit `%s`. "+
			"The approval covers that commit only", author, label, short)
	case outsider && approved == pr.HeadSHA:
		if !existing.DeletionTimestamp.IsZero() {
			// Written on an environment that is going away; the next one
			// needs it too.
			approve = pr.HeadSHA
		}
	case outsider && pending[pr.Number] == pr.HeadSHA:
		approve = pr.HeadSHA
	case outsider && approved != "" && existing != nil:
		p.held = fmt.Sprintf("commit `%s` was pushed after a maintainer approved commit `%s`, and has not been approved. "+
			"**Maintainers:** after reading the new changes, remove the label `%s`, wait for this comment to say that commit `%s` awaits approval, and add the label again",
			short, stack.ShortCommit(approved), label, short)
	case outsider:
		p.awaiting = true
		p.removed = fmt.Sprintf("%s, and the label `%s` was already there when commit `%s` appeared, so it does not count as an approval of that commit. "+
			"**Maintainers:** after reading what the pull request changes, remove the label, wait for this comment to say that commit `%s` awaits approval, and add the label again",
			author, label, short, short)
	}
	switch {
	case p.removed != "" || p.held != "":
	case cfg.RequireLabel != "" && !pr.HasLabel(cfg.RequireLabel):
		p.removed = fmt.Sprintf("the pull request does not have the `%s` label", cfg.RequireLabel)
	case cfg.TTLAfterLastCommit != nil:
		committed, err := src.CommitTime(ctx, pr.HeadSHA)
		if err != nil {
			return false, err
		}
		if expired = r.Now().Sub(committed) > cfg.TTLAfterLastCommit.Duration; expired {
			p.removed = fmt.Sprintf("its newest commit is older than %s (the project's previews.ttlAfterLastCommit). Push a new commit to bring the environment back",
				cfg.TTLAfterLastCommit.Duration)
		}
	}
	if p.removed != "" {
		// Say why only where there was an environment to lose, it
		// expired, or someone has to act; otherwise stay quiet on the
		// pull request.
		return existing != nil || expired || p.awaiting, nil
	}
	if p.held != "" {
		// The environment stays exactly as it was approved.
		return true, nil
	}
	if existing == nil && !room() {
		// Said on the pull request, so that nobody waits without knowing.
		// An approval already given stands until there is room.
		p.queued = true
		p.removed = fmt.Sprintf("every place for a preview is taken: the project runs no more than %d at once (previews.max). "+
			"This one is created when another pull request's preview is gone; of those waiting, the pull request with the lowest number goes first",
			*cfg.Max)
		return true, nil
	}
	p.paused = cfg.PauseLabel != "" && pr.HasLabel(cfg.PauseLabel)
	parsed, problem, err := r.readStack(ctx, src, project, pr.HeadSHA)
	if err != nil {
		return false, err
	}
	p.problem = problem
	var run scope
	if parsed != nil && (!p.paused || existing == nil) {
		if run, err = previewScope(ctx, src, cfg, pr, parsed, project.Spec.StackFile, existing, p.name); err != nil {
			return false, err
		}
	}
	wanted := wantedEnvironment{
		scope: run,
		name:  p.name, kind: v1alpha1.KindPreview, branch: pr.HeadRef, pullRequest: pr.Number,
		commit: pr.HeadSHA, stack: parsed, problem: problem, paused: p.paused, fork: pr.Fork, approved: approve,
	}
	err = r.upsert(ctx, project, envs, wanted)
	if refused(err) {
		// The stack file passed the operator's own checks and the cluster
		// still said no. That is this commit's problem, and no one else's.
		p.problem = fmt.Sprintf("the cluster refused the stack at commit %s: %s", short, refusal(err))
		wanted.problem = p.problem
		err = r.upsert(ctx, project, envs, wanted)
	}
	return true, err
}

// refused reports whether the API server turned an object down for what it
// says, which trying again cannot fix.
func refused(err error) bool {
	return apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsRequestEntityTooLargeError(err)
}

// refusal is the API server's reason, without the object's name in front.
func refusal(err error) string {
	message := err.Error()
	if _, after, ok := strings.Cut(message, " is invalid: "); ok {
		message = after
	}
	if len(message) > 600 {
		message = message[:600] + "…"
	}
	return message
}

// readStack fetches and parses the stack file at a commit. A file that is
// missing or invalid is the repository's problem, returned as text; err is
// for failures worth retrying.
func (r *ProjectReconciler) readStack(ctx context.Context, src source.Source, project *v1alpha1.Project, sha string) (parsed *v1alpha1.Stack, problem string, err error) {
	data, err := src.ReadFile(ctx, sha, project.Spec.StackFile)
	if errors.Is(err, source.ErrNotFound) {
		return nil, fmt.Sprintf("commit %s has no stack file at %s", stack.ShortCommit(sha), project.Spec.StackFile), nil
	}
	if err != nil {
		return nil, "", err
	}
	parsed, err = stack.Parse(data)
	if err != nil {
		return nil, fmt.Sprintf("%s at commit %s is not valid: %v", project.Spec.StackFile, stack.ShortCommit(sha), err), nil
	}
	return parsed, "", nil
}

type wantedEnvironment struct {
	scope
	name string
	kind v1alpha1.EnvironmentKind
	// persistent is the name in spec.environments, of that kind only.
	persistent  string
	branch      string
	pullRequest int
	commit      string
	stack       *v1alpha1.Stack
	problem     string
	paused      bool
	// fork: the pull request comes from another repository.
	fork bool
	// approved, when set, records that a maintainer approved this commit.
	approved string
}

// upsert creates the Environment or moves it to the wanted commit. When the
// wanted commit's stack file is unusable the Environment keeps its last good
// commit and carries the problem as an annotation.
func (r *ProjectReconciler) upsert(ctx context.Context, project *v1alpha1.Project, envs map[string]*v1alpha1.Environment, want wantedEnvironment) error {
	existing := envs[want.name]
	if existing == nil {
		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: want.name, Labels: map[string]string{
				v1alpha1.LabelManagedBy:        v1alpha1.ManagedByValue,
				v1alpha1.LabelProject:          project.Name,
				v1alpha1.LabelProjectNamespace: project.Namespace,
			}},
			Spec: v1alpha1.EnvironmentSpec{
				ProjectRef: v1alpha1.ProjectReference{Namespace: project.Namespace, Name: project.Name},
				Kind:       want.kind, Name: want.persistent, Branch: want.branch, PullRequest: want.pullRequest, Commit: want.commit, Fork: want.fork,
			},
		}
		env.Annotations = map[string]string{}
		if want.approved != "" {
			env.Annotations[v1alpha1.AnnotationApprovedCommit] = want.approved
		}
		if want.problem != "" {
			env.Annotations[v1alpha1.AnnotationSourceError] = want.problem
		} else {
			env.Spec.Stack, env.Spec.SkippedServices, env.Spec.ServiceCommits = *want.stack, want.skipped, want.commits
		}
		if err := r.Create(ctx, env); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return err
			}
			// Already there. Ours, but not yet visible to us: the next poll
			// sees it. Another project's: it stays theirs.
			var theirs v1alpha1.Environment
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(env), &theirs); err != nil {
				return client.IgnoreNotFound(err)
			}
			if ref := theirs.Spec.ProjectRef; ref != env.Spec.ProjectRef {
				return fmt.Errorf("the Environment %q belongs to Project %q in namespace %q; rename one of the two projects", env.Name, ref.Name, ref.Namespace)
			}
			return nil
		}
		log.FromContext(ctx).Info("created environment", "environment", env.Name, "commit", stack.ShortCommit(want.commit))
		envs[want.name] = env
		return nil
	}
	if !managed(existing) || !existing.DeletionTimestamp.IsZero() {
		return nil
	}
	if want.paused {
		// Paused environments keep their commit, but an approval is
		// still written down: it must not be lost while the pause lasts.
		if want.approved == "" || existing.Annotations[v1alpha1.AnnotationApprovedCommit] == want.approved {
			return nil
		}
		noted := existing.DeepCopy()
		if noted.Annotations == nil {
			noted.Annotations = map[string]string{}
		}
		noted.Annotations[v1alpha1.AnnotationApprovedCommit] = want.approved
		if err := r.Patch(ctx, noted, client.MergeFrom(existing)); err != nil {
			return err
		}
		envs[want.name] = noted
		return nil
	}
	updated := existing.DeepCopy()
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	if want.approved != "" {
		updated.Annotations[v1alpha1.AnnotationApprovedCommit] = want.approved
	}
	if want.problem != "" {
		updated.Annotations[v1alpha1.AnnotationSourceError] = want.problem
	} else {
		delete(updated.Annotations, v1alpha1.AnnotationSourceError)
		updated.Spec.Branch, updated.Spec.Commit, updated.Spec.Stack = want.branch, want.commit, *want.stack
		updated.Spec.SkippedServices, updated.Spec.ServiceCommits = want.skipped, want.commits
	}
	if equality.Semantic.DeepEqual(existing, updated) {
		return nil
	}
	if err := r.Patch(ctx, updated, client.MergeFrom(existing)); err != nil {
		return err
	}
	if updated.Spec.Commit != existing.Spec.Commit {
		log.FromContext(ctx).Info("moved environment to a new commit", "environment", updated.Name, "commit", stack.ShortCommit(want.commit))
	}
	envs[want.name] = updated
	return nil
}

// finalize runs when the Project is deleted: its previews go, and so do
// production and the environments that live on beside it unless the removal
// policy is Retain, in which case those are left running, unmanaged, for a
// person to delete.
func (r *ProjectReconciler) finalize(ctx context.Context, project *v1alpha1.Project) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(project, v1alpha1.Finalizer) {
		return ctrl.Result{}, nil
	}
	envs, err := r.environments(ctx, project)
	if err != nil {
		return ctrl.Result{}, err
	}
	remaining := 0
	for _, env := range envs {
		if !managed(env) {
			continue
		}
		if env.Spec.Kind != v1alpha1.KindPreview && project.Spec.Production.RemovalPolicy != v1alpha1.RemovalDelete {
			continue
		}
		remaining++
		if env.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, env); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
		}
	}
	if remaining > 0 {
		return ctrl.Result{RequeueAfter: terminationPollInterval}, nil
	}
	r.forget(client.ObjectKeyFromObject(project))
	before := project.DeepCopy()
	controllerutil.RemoveFinalizer(project, v1alpha1.Finalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, project, client.MergeFrom(before)))
}

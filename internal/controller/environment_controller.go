package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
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
	"github.com/farther-shore/kubernetes-environments/internal/stack"
	"github.com/farther-shore/kubernetes-environments/phase"
)

const (
	// resyncInterval repairs drift and picks up changed Secrets.
	resyncInterval = 5 * time.Minute
	// secretsRetryInterval re-checks an environment that waits for Secrets.
	secretsRetryInterval = 30 * time.Second
	// phaseRetryInterval re-runs a phase that is not ready and named no interval.
	phaseRetryInterval = 15 * time.Second
	// terminationPollInterval re-checks clean-up during deletion.
	terminationPollInterval = 3 * time.Second
	// defaultPhaseTimeout bounds one call into a phase: a provider that
	// never answers must not hold a worker for ever.
	defaultPhaseTimeout = 2 * time.Minute
)

// EnvironmentReconciler turns an Environment into a namespace of workloads.
type EnvironmentReconciler struct {
	client.Client
	// APIReader reads straight from the API server. Namespaces are read
	// through it so an existing namespace is never mistaken for a free name.
	APIReader client.Reader
	// Phases run, in order, before workloads are deployed.
	Phases *phase.Registry
	// AllowInternetEgress lets environment pods open connections to public
	// addresses. In-cluster and private addresses stay blocked either way.
	AllowInternetEgress bool
	// ExtraEgress are places inside the network that the services of every
	// environment may connect to.
	ExtraEgress []phase.Peer
	// NamespaceLabels and NamespaceAnnotations go on every environment's
	// namespace.
	NamespaceLabels, NamespaceAnnotations map[string]string
	// TrustProjects lets a Project widen its environments' network
	// (spec.egress) and label their namespaces (spec.namespace).
	TrustProjects bool
	// Concurrency is how many environments are worked on at once. Default 8.
	Concurrency int
	// PhaseTimeout bounds one call into a phase. Default two minutes.
	PhaseTimeout time.Duration
}

// suspended reports whether a person asked the operator to leave the
// environment alone, with the suspend annotation.
func suspended(env *v1alpha1.Environment) bool {
	value, set := env.Annotations[v1alpha1.AnnotationSuspend]
	return set && value != "false"
}

// SetupWithManager registers the controller.
func (r *EnvironmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Concurrency <= 0 {
		r.Concurrency = 8
	}
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.Concurrency}).
		For(&v1alpha1.Environment{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Owns(&appsv1.Deployment{}).
		Owns(&batchv1.CronJob{}).
		// Jobs that phases run for the environment (a rule, a connector enrolling).
		Owns(&batchv1.Job{}).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			if name := obj.GetLabels()[v1alpha1.LabelEnvironment]; name != "" {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name}}}
			}
			return nil
		})).
		Watches(&v1alpha1.Project{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			var envs v1alpha1.EnvironmentList
			if err := r.List(ctx, &envs, client.MatchingFields{projectRefIndex: obj.GetNamespace() + "/" + obj.GetName()}); err != nil {
				log.FromContext(ctx).Error(err, "listing the environments of a project")
				return nil
			}
			requests := make([]reconcile.Request, len(envs.Items))
			for i := range envs.Items {
				requests[i].Name = envs.Items[i].Name
			}
			return requests
		}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

// Reconcile implements reconcile.Reconciler.
func (r *EnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	env := &v1alpha1.Environment{}
	if err := r.Get(ctx, req.NamespacedName, env); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !env.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, env)
	}
	if !controllerutil.ContainsFinalizer(env, v1alpha1.Finalizer) {
		before := env.DeepCopy()
		controllerutil.AddFinalizer(env, v1alpha1.Finalizer)
		if err := r.Patch(ctx, env, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := env.DeepCopy()
	result, err := r.reconcile(ctx, env, before)
	if apierrors.IsConflict(err) {
		// Worked from an out-of-date copy: start again from a fresh one.
		return ctrl.Result{RequeueAfter: staleRetryInterval}, nil
	}
	if retry, statusErr := patchStatus(ctx, r.Client, env, before, before.Status, env.Status); retry || statusErr != nil {
		return ctrl.Result{RequeueAfter: staleRetryInterval}, errors.Join(err, statusErr)
	}
	return result, err
}

// patchStatusNow saves part of the status at once, in the middle of a
// reconcile, and keeps env and before (the copies the reconcile works with
// and compares against at its end) in step. It is how a phase's memory is
// written down before the phase goes on: what a phase created outside the
// cluster must be on record before anything else can go wrong.
func (r *EnvironmentReconciler) patchStatusNow(ctx context.Context, env, before *v1alpha1.Environment, fields map[string]any, apply func(*v1alpha1.EnvironmentStatus)) error {
	body, err := json.Marshal(map[string]any{
		// Only applies to the version that was read.
		"metadata": map[string]any{"resourceVersion": env.ResourceVersion},
		"status":   fields,
	})
	if err != nil {
		return err
	}
	saved := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: env.Name}}
	if err := r.Status().Patch(ctx, saved, client.RawPatch(types.MergePatchType, body)); err != nil {
		return err
	}
	for _, copy := range []*v1alpha1.Environment{env, before} {
		if copy != nil {
			copy.ResourceVersion = saved.ResourceVersion
			apply(&copy.Status)
		}
	}
	return nil
}

// phaseMemory is the phase.State of one phase for one environment: a value
// under the phase's name in the Environment's status. It lives on the
// Environment, not in the environment's namespace, because the namespace
// can be deleted behind the operator's back and what the phase created
// elsewhere (a database branch, a rule) must still be found.
type phaseMemory struct {
	r           *EnvironmentReconciler
	env, before *v1alpha1.Environment
	name        string
}

// Load implements phase.State.
func (m *phaseMemory) Load(into any) (bool, error) {
	raw := m.env.Status.PhaseState[m.name]
	if raw == "" {
		return false, nil
	}
	return true, json.Unmarshal([]byte(raw), into)
}

// Save implements phase.State.
func (m *phaseMemory) Save(ctx context.Context, value any) error {
	raw := ""
	if value != nil {
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		raw = string(encoded)
	}
	if m.env.Status.PhaseState[m.name] == raw {
		return nil
	}
	var field any // null removes the entry
	if raw != "" {
		field = raw
	}
	return m.r.patchStatusNow(ctx, m.env, m.before, map[string]any{"phaseState": map[string]any{m.name: field}},
		func(status *v1alpha1.EnvironmentStatus) {
			if raw == "" {
				delete(status.PhaseState, m.name)
				return
			}
			if status.PhaseState == nil {
				status.PhaseState = map[string]string{}
			}
			status.PhaseState[m.name] = raw
		})
}

// setActive records, at once, which phases have done something for the
// environment that has to be undone when they are turned off.
func (r *EnvironmentReconciler) setActive(ctx context.Context, env, before *v1alpha1.Environment, name string, active bool) error {
	names := []string{}
	for _, existing := range env.Status.ActivePhases {
		if existing != name {
			names = append(names, existing)
		}
	}
	if active {
		names = append(names, name)
	}
	return r.patchStatusNow(ctx, env, before, map[string]any{"activePhases": names},
		func(status *v1alpha1.EnvironmentStatus) {
			status.ActivePhases = append([]string(nil), names...)
			if len(names) == 0 {
				status.ActivePhases = nil
			}
		})
}

// reconcile does the work and records the outcome in env.Status; the caller
// saves it.
func (r *EnvironmentReconciler) reconcile(ctx context.Context, env, before *v1alpha1.Environment) (ctrl.Result, error) {
	status := &env.Status
	status.Namespace = env.Name
	condition := func(conditionType string, s metav1.ConditionStatus, reason, message string) {
		setCondition(&status.Conditions, env.Generation, conditionType, s, reason, message)
	}
	if status.Phase == "" {
		status.Phase = v1alpha1.PhasePending
	}
	// refused records that the cluster will not have an object as it is:
	// trying again does not help, so the reason has to be seen.
	refused := func(err error) error {
		if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
			status.Phase = v1alpha1.PhaseDegraded
			condition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionFalse, v1alpha1.ReasonFailing, err.Error())
		}
		return err
	}

	if suspended(env) {
		condition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionUnknown, "Suspended", fmt.Sprintf(
			"the annotation %s is set: the operator is not changing this environment", v1alpha1.AnnotationSuspend))
		return ctrl.Result{}, nil
	}

	project := &v1alpha1.Project{}
	if err := r.Get(ctx, projectKey(env.Spec.ProjectRef), project); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		condition(v1alpha1.ConditionSourceResolved, metav1.ConditionFalse, "ProjectNotFound", fmt.Sprintf(
			"Project %s/%s does not exist; the environment is left as it is until the project is back",
			env.Spec.ProjectRef.Namespace, env.Spec.ProjectRef.Name))
		return ctrl.Result{}, nil
	}

	// 1. What to deploy.
	declared, ok := r.resolveSource(env, project, condition)
	if !ok {
		return ctrl.Result{}, nil
	}

	// 2. Where to deploy it.
	if err := r.ensureNamespace(ctx, env, before, project); err != nil {
		var conflict *namespaceConflictError
		if errors.As(err, &conflict) {
			status.Phase = v1alpha1.PhaseDegraded
			condition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionFalse, "NamespaceUnavailable", conflict.Error())
			return ctrl.Result{RequeueAfter: secretsRetryInterval}, nil
		}
		return ctrl.Result{}, refused(err)
	}
	if err := r.ensureIsolation(ctx, env, project); err != nil {
		return ctrl.Result{}, refused(err)
	}
	shared, referred, secretProblems, err := r.copyProjectSecrets(ctx, env, project)
	if err != nil {
		return ctrl.Result{}, refused(err)
	}
	reference, referenceMissing, err := r.copyReferenceValues(ctx, env, project, declared)
	if err != nil {
		return ctrl.Result{}, refused(err)
	}
	pullSecrets, pullProblems, err := r.copyPullSecrets(ctx, env, project)
	if err != nil {
		return ctrl.Result{}, refused(err)
	}
	secretProblems = append(secretProblems, pullProblems...)
	businessSecret, businessProblem, err := r.copyBusinessKey(ctx, env, project)
	if err != nil {
		return ctrl.Result{}, refused(err)
	}
	if businessSecret != "" {
		shared = append(shared, businessSecret)
	}
	if businessProblem != "" {
		secretProblems = append(secretProblems, businessProblem)
	}
	// A key that was withdrawn goes at once, before any phase runs, except
	// when a phase was turned off too: undoing what it did may take the key
	// it was done with (a rule can only be removed by the key that made it).
	undoing := r.undoing(env, before, project)
	if !undoing {
		if err := r.dropBusinessKey(ctx, env, project); err != nil {
			return ctrl.Result{}, refused(err)
		}
	}

	// 3. Extension phases; nothing is deployed until they are all ready.
	phases, err := r.runPhases(ctx, env, before, project)
	if err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{}, err
		}
		condition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, "PhaseFailed", err.Error())
		return ctrl.Result{}, err
	}
	if phases.waiting != "" {
		reason := v1alpha1.ReasonPhaseWaiting
		if phases.failed {
			reason = v1alpha1.ReasonPhaseFailed
			status.Phase = v1alpha1.PhaseDegraded
		} else if status.ObservedCommit != "" {
			status.Phase = v1alpha1.PhaseDeploying
		}
		condition(v1alpha1.ConditionPhasesReady, metav1.ConditionFalse, reason, phases.waiting)
		if c := meta.FindStatusCondition(status.Conditions, v1alpha1.ConditionWorkloadsReady); c != nil &&
			c.Reason == v1alpha1.ReasonFailing && status.ObservedCommit != env.Spec.Commit {
			// Something was refused earlier. What holds the commit up now is the phase.
			condition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionFalse, "Deploying", "waiting for the phases")
		}
		return ctrl.Result{RequeueAfter: phases.requeueAfter}, nil
	}
	if undoing {
		if err := r.dropBusinessKey(ctx, env, project); err != nil {
			return ctrl.Result{}, refused(err)
		}
	}
	condition(v1alpha1.ConditionPhasesReady, metav1.ConditionTrue, "Ready", phases.summary)
	shared = append(shared, phases.secretEnvFrom...)
	status.SharedSecrets = shared

	// 4. Workloads. The addresses the phases gave out are known now.
	rendered, err := stack.Render(declared, stack.DataFor(env).WithPublicURLs(phases.urls))
	if err != nil {
		status.Phase = v1alpha1.PhaseDegraded
		condition(v1alpha1.ConditionSourceResolved, metav1.ConditionFalse, "StackInvalid", "spec.stack is not valid: "+err.Error())
		return ctrl.Result{}, nil
	}
	rendered.Services = slices.DeleteFunc(rendered.Services, func(svc v1alpha1.Service) bool { return env.Spec.Skips(svc.Name) })
	secrets := &secretResolver{reader: r.Client, namespace: env.Name, shared: shared, phaseProvided: phases.secretEnvFrom,
		reference: reference, referred: referred}
	outcome, err := r.deployWorkloads(ctx, env, project, rendered, secrets, pullSecrets, phases)
	if err != nil {
		return ctrl.Result{}, refused(err)
	}
	status.Services = outcome.services
	status.OrphanedServices = outcome.orphaned
	status.ObservedCommit = env.Spec.Commit
	status.ShortCommit = stack.ShortCommit(env.Spec.Commit)

	// 5. Say how it went.
	secretProblems = append(secretProblems, outcome.missingSecrets...)
	if len(outcome.missingSecrets) > 0 && referenceMissing != "" {
		secretProblems = append(secretProblems, referenceMissing)
	}
	if len(secretProblems) > 0 {
		condition(v1alpha1.ConditionSecretsMissing, metav1.ConditionTrue, "SecretsMissing", strings.Join(secretProblems, "; "))
	} else {
		condition(v1alpha1.ConditionSecretsMissing, metav1.ConditionFalse, "AllPresent", "every secret value the services ask for is present")
	}

	var notReady, failed, unexposed []string
	for _, svc := range outcome.services {
		if !svc.Ready {
			notReady = append(notReady, fmt.Sprintf("%s (%s)", svc.Name, svc.Message))
		}
	}
	for _, svc := range rendered.Services {
		if svc.Public && phases.urls[svc.Name] == "" {
			unexposed = append(unexposed, svc.Name)
		}
	}
	failed = outcome.failed
	if len(notReady) == 0 {
		if err := r.settlePhases(ctx, env, before, project); err != nil {
			return ctrl.Result{}, err
		}
	}
	switch {
	case len(outcome.services) == 0:
		condition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionTrue, "Ready",
			"the pull request changes nothing that a service is made from, so none is deployed")
	case len(notReady) == 0 && len(env.Spec.ServiceCommits) > 0:
		condition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionTrue, "Ready",
			fmt.Sprintf("all %d services are up to date with commit %s", len(outcome.services), status.ShortCommit))
	case len(notReady) == 0:
		condition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionTrue, "Ready",
			fmt.Sprintf("all %d services are running commit %s", len(outcome.services), status.ShortCommit))
	case len(failed) > 0:
		condition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionFalse, v1alpha1.ReasonFailing, "not ready: "+strings.Join(notReady, ", "))
	default:
		condition(v1alpha1.ConditionWorkloadsReady, metav1.ConditionFalse, "Deploying", "not ready: "+strings.Join(notReady, ", "))
	}
	switch {
	case len(unexposed) == 0 && len(phases.urls) == 0:
		condition(v1alpha1.ConditionExposed, metav1.ConditionTrue, "NothingToExpose", "no service asks to be public")
	case len(unexposed) == 0:
		condition(v1alpha1.ConditionExposed, metav1.ConditionTrue, "Exposed", "every public service has a URL")
	case len(phases.unexposed) > 0:
		var why []string
		for _, name := range unexposed {
			why = append(why, fmt.Sprintf("%s: %s", name, phases.unexposed[name]))
		}
		condition(v1alpha1.ConditionExposed, metav1.ConditionFalse, "NotExposed",
			"public services have no outside URL and are reachable only inside the cluster: "+strings.Join(why, "; "))
	default:
		condition(v1alpha1.ConditionExposed, metav1.ConditionFalse, "NotExposed", fmt.Sprintf(
			"public services %s have no outside URL: the project's spec.exposure.mode is %s; they are reachable only inside the cluster",
			strings.Join(unexposed, ", "), project.Spec.Exposure.Mode))
	}

	_, sourceBroken := env.Annotations[v1alpha1.AnnotationSourceError]
	switch {
	case sourceBroken || len(secretProblems) > 0 || len(failed) > 0:
		status.Phase = v1alpha1.PhaseDegraded
	case len(notReady) > 0:
		status.Phase = v1alpha1.PhaseDeploying
	default:
		status.Phase = v1alpha1.PhaseReady
	}
	if len(secretProblems) > 0 {
		return ctrl.Result{RequeueAfter: min(phases.requeueAfter, secretsRetryInterval)}, nil
	}
	return ctrl.Result{RequeueAfter: phases.requeueAfter}, nil
}

// resolveSource validates the inlined stack and returns it as this
// environment runs it, templates not yet filled in. It reports false when
// there is nothing that can be deployed.
func (r *EnvironmentReconciler) resolveSource(env *v1alpha1.Environment, project *v1alpha1.Project, condition func(string, metav1.ConditionStatus, string, string)) (*v1alpha1.Stack, bool) {
	sourceError := env.Annotations[v1alpha1.AnnotationSourceError]
	declared := env.Spec.Stack.DeepCopy()
	stack.Default(declared)

	if len(declared.Services) == 0 {
		message := "spec.stack has no services"
		if sourceError != "" {
			message = sourceError
		}
		condition(v1alpha1.ConditionSourceResolved, metav1.ConditionFalse, "StackInvalid", message)
		return nil, false
	}
	if problems := stack.Validate(declared); len(problems) > 0 {
		env.Status.Phase = v1alpha1.PhaseDegraded
		condition(v1alpha1.ConditionSourceResolved, metav1.ConditionFalse, "StackInvalid", "spec.stack is not valid: "+problems.Error())
		return nil, false
	}
	if env.Spec.Kind == v1alpha1.KindPreview {
		declared = stack.ForPreview(declared, env.Name, project.Spec.Previews.Overrides)
	}
	if _, err := stack.Render(declared, stack.DataFor(env)); err != nil {
		env.Status.Phase = v1alpha1.PhaseDegraded
		condition(v1alpha1.ConditionSourceResolved, metav1.ConditionFalse, "StackInvalid", "spec.stack is not valid: "+err.Error())
		return nil, false
	}
	if sourceError != "" {
		condition(v1alpha1.ConditionSourceResolved, metav1.ConditionFalse, "StackInvalid", fmt.Sprintf(
			"%s. Still running commit %s.", sourceError, stack.ShortCommit(env.Spec.Commit)))
	} else {
		condition(v1alpha1.ConditionSourceResolved, metav1.ConditionTrue, "Resolved", fmt.Sprintf(
			"the stack at commit %s has %d services", stack.ShortCommit(env.Spec.Commit), len(declared.Services)))
	}
	return declared, true
}

// phaseOutcome is what the enabled phases produced together.
type phaseOutcome struct {
	// waiting names the first phase that is not ready, with its message.
	waiting string
	// failed: that phase gave up rather than is waiting.
	failed       bool
	requeueAfter time.Duration
	summary      string

	env           map[string]string
	secretEnvFrom []string
	urls          map[string]string
	// unexposed is why a public service has no URL, by service.
	unexposed map[string]string
}

func (r *EnvironmentReconciler) phaseRequest(env, before *v1alpha1.Environment, project *v1alpha1.Project, p phase.Phase) phase.Request {
	req := phase.Request{Environment: env.DeepCopy(), Namespace: env.Name, Client: r.Client,
		State: &phaseMemory{r: r, env: env, before: before, name: p.Name()}}
	if project != nil {
		req.Project = project.DeepCopy()
		req.Config = project.Spec.Phases[p.Name()]
	}
	return req
}

// phaseContext bounds one call into a phase.
func (r *EnvironmentReconciler) phaseContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := r.PhaseTimeout
	if timeout <= 0 {
		timeout = defaultPhaseTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// teardown asks a phase to undo what it did for the environment.
func (r *EnvironmentReconciler) teardown(ctx context.Context, p phase.Phase, req phase.Request) (phase.Teardown, error) {
	ctx, cancel := r.phaseContext(ctx)
	defer cancel()
	if finalizer, explains := p.(phase.Finalizer); explains {
		return finalizer.Teardown(ctx, req)
	}
	done, err := p.Finalize(ctx, req)
	return phase.Teardown{Done: done, Message: "cleaning up"}, err
}

// undoing reports whether a phase that did something for the environment has
// been turned off and is yet to undo it.
func (r *EnvironmentReconciler) undoing(env, before *v1alpha1.Environment, project *v1alpha1.Project) bool {
	for _, p := range r.Phases.All() {
		if contains(env.Status.ActivePhases, p.Name()) && !p.Enabled(r.phaseRequest(env, before, project, p)) {
			return true
		}
	}
	return false
}

// settlePhases tells the phases that every service runs with what they gave it.
func (r *EnvironmentReconciler) settlePhases(ctx context.Context, env, before *v1alpha1.Environment, project *v1alpha1.Project) error {
	for _, p := range r.Phases.All() {
		req := r.phaseRequest(env, before, project, p)
		settler, ok := p.(phase.Settler)
		if !ok || !p.Enabled(req) {
			continue
		}
		phaseCtx, cancel := r.phaseContext(ctx)
		err := settler.Settle(phaseCtx, req)
		cancel()
		if err != nil {
			return fmt.Errorf("phase %q could not remove what it replaced: %w", p.Name(), err)
		}
	}
	return nil
}

func (r *EnvironmentReconciler) runPhases(ctx context.Context, env, before *v1alpha1.Environment, project *v1alpha1.Project) (phaseOutcome, error) {
	out := phaseOutcome{env: map[string]string{}, urls: map[string]string{}, unexposed: map[string]string{}, requeueAfter: resyncInterval}
	var ran []string
	for _, p := range r.Phases.All() {
		req := r.phaseRequest(env, before, project, p)
		active := contains(env.Status.ActivePhases, p.Name())
		if !p.Enabled(req) {
			if !active {
				continue
			}
			// The phase was on for this environment and has been turned
			// off: what it did is undone, as it would be on deletion.
			undone, err := r.teardown(ctx, p, req)
			if err != nil {
				return out, fmt.Errorf("phase %q, which was turned off, could not undo what it did: %w", p.Name(), err)
			}
			for _, note := range undone.Notes {
				if !contains(env.Status.TeardownNotes, note) {
					env.Status.TeardownNotes = append(env.Status.TeardownNotes, note)
				}
			}
			if !undone.Done {
				out.waiting = fmt.Sprintf("phase %q was turned off and is undoing what it did: %s", p.Name(), undone.Message)
				out.failed = undone.Failed
				out.requeueAfter = undone.RequeueAfter
				if out.requeueAfter <= 0 {
					out.requeueAfter = phaseRetryInterval
				}
				return out, nil
			}
			if err := req.State.Save(ctx, nil); err != nil {
				return out, err
			}
			if err := r.setActive(ctx, env, before, p.Name(), false); err != nil {
				return out, err
			}
			continue
		}
		if !active {
			// On record before the phase does anything.
			if err := r.setActive(ctx, env, before, p.Name(), true); err != nil {
				return out, err
			}
		}
		phaseCtx, cancel := r.phaseContext(ctx)
		result, err := p.Reconcile(phaseCtx, req)
		cancel()
		if err != nil {
			return out, fmt.Errorf("phase %q failed: %w", p.Name(), err)
		}
		if !result.Ready {
			message := result.Message
			if message == "" {
				message = "not ready yet"
			}
			out.waiting = fmt.Sprintf("phase %q: %s", p.Name(), message)
			out.failed = result.Failed
			out.requeueAfter = result.RequeueAfter
			if out.requeueAfter <= 0 {
				out.requeueAfter = phaseRetryInterval
				if result.Failed {
					// Nothing changes by itself; the resync is soon enough.
					out.requeueAfter = resyncInterval
				}
			}
			return out, nil
		}
		for k, v := range result.Env {
			out.env[k] = v
		}
		for k, v := range result.URLs {
			out.urls[k] = v
		}
		for k, v := range result.Unexposed {
			out.unexposed[k] = v
		}
		if result.RequeueAfter > 0 {
			out.requeueAfter = min(out.requeueAfter, result.RequeueAfter)
		}
		out.secretEnvFrom = append(out.secretEnvFrom, result.SecretEnvFrom...)
		ran = append(ran, p.Name())
	}
	out.summary = "no phases are enabled"
	if len(ran) > 0 {
		out.summary = "ready: " + strings.Join(ran, ", ")
	}
	return out, nil
}

// finalize runs on deletion: phases clean up in reverse order, then the
// namespace goes, then the finalizer.
func (r *EnvironmentReconciler) finalize(ctx context.Context, env *v1alpha1.Environment) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(env, v1alpha1.Finalizer) {
		return ctrl.Result{}, nil
	}
	logger := log.FromContext(ctx)
	before := env.DeepCopy()
	env.Status.Phase = v1alpha1.PhaseTerminating

	project := &v1alpha1.Project{}
	if err := r.Get(ctx, projectKey(env.Spec.ProjectRef), project); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		project = nil
	}
	waiting, reason := "", "CleaningUp"
	requeueAfter := terminationPollInterval

	// Phases clean up with Jobs in the environment's namespace. If someone
	// deleted the namespace behind the operator's back while a phase still
	// remembers things it created elsewhere (a database branch, a rule),
	// the namespace is made again so that they
	// can be removed: they would otherwise be left behind for ever.
	if len(env.Status.PhaseState) > 0 {
		err := r.ensureNamespace(ctx, env, before, project)
		var conflict *namespaceConflictError
		switch {
		case errors.As(err, &conflict):
			waiting = conflict.Error() + " (the environment's namespace is needed once more to clean up what it created elsewhere; the same page says how to let the environment go without that)"
		case err != nil:
			return ctrl.Result{}, err
		case project != nil:
			if err := r.ensureIsolation(ctx, env, project); err != nil {
				return ctrl.Result{}, err
			}
			if _, _, err := r.copyBusinessKey(ctx, env, project); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	phases := r.Phases.All()
	for i := len(phases) - 1; i >= 0 && waiting == ""; i-- {
		req := r.phaseRequest(env, before, project, phases[i])
		teardown, err := r.teardown(ctx, phases[i], req)
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: staleRetryInterval}, nil
		}
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("phase %q could not clean up: %w", phases[i].Name(), err)
		}
		// A note is saved, and so shown on the pull request, before the
		// clean-up it is about goes any further.
		noted := false
		for _, note := range teardown.Notes {
			if !contains(env.Status.TeardownNotes, note) {
				env.Status.TeardownNotes = append(env.Status.TeardownNotes, note)
				noted = true
				// The Environment is about to go, and there may be no pull
				// request to say it on: the log keeps it.
				logger.Info("clean-up note", "phase", phases[i].Name(), "note", note)
			}
		}
		switch {
		case !teardown.Done:
			message := teardown.Message
			if message == "" {
				message = "cleaning up"
			}
			waiting = fmt.Sprintf("phase %q: %s", phases[i].Name(), message)
			if teardown.Failed {
				reason = v1alpha1.ReasonPhaseFailed
			}
			if teardown.RequeueAfter > 0 {
				requeueAfter = teardown.RequeueAfter
			}
		case noted:
			waiting = "recording how the clean-up went"
			requeueAfter = time.Second
		default:
			// Nothing of the phase's is left: forget it.
			if err := req.State.Save(ctx, nil); err != nil {
				if apierrors.IsConflict(err) {
					return ctrl.Result{RequeueAfter: staleRetryInterval}, nil
				}
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
		}
	}
	if waiting == "" {
		gone, err := r.deleteNamespace(ctx, env)
		if err != nil {
			return ctrl.Result{}, err
		}
		if gone {
			controllerutil.RemoveFinalizer(env, v1alpha1.Finalizer)
			logger.Info("environment removed", "namespace", env.Name)
			return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, env, client.MergeFrom(before)))
		}
		waiting = fmt.Sprintf("waiting for namespace %q to be deleted", env.Name)
	}
	setCondition(&env.Status.Conditions, env.Generation, v1alpha1.ConditionWorkloadsReady, metav1.ConditionFalse, "Terminating", waiting)
	setCondition(&env.Status.Conditions, env.Generation, v1alpha1.ConditionTerminating, metav1.ConditionTrue, reason, waiting)
	if _, err := patchStatus(ctx, r.Client, env, before, before.Status, env.Status); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

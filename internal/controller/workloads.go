package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/stack"
	"github.com/farther-shore/kubernetes-environments/phase"
)

// secretsHashAnnotation on a pod template makes pods restart when a secret
// value they use changes.
const secretsHashAnnotation = "environments.farthershore.com/secrets-hash"

// workloadOutcome is the result of deploying an environment's services.
type workloadOutcome struct {
	services []v1alpha1.ServiceStatus
	// failed names services whose rollout gave up.
	failed []string
	// orphaned names services kept after leaving the stack.
	orphaned []string
	// missingSecrets describes, per service, the secret values it waits for.
	missingSecrets []string
}

// prunable are the kinds deployWorkloads creates and therefore cleans up.
var prunable = []client.ObjectList{
	&appsv1.DeploymentList{}, &corev1.ServiceList{}, &batchv1.CronJobList{},
	&autoscalingv2.HorizontalPodAutoscalerList{}, &policyv1.PodDisruptionBudgetList{},
}

func objectID(obj client.Object) string { return fmt.Sprintf("%T/%s", obj, obj.GetName()) }

// deployWorkloads applies every service of the rendered stack and removes
// (or, in production with the Retain policy, orphans) what is left over
// from services no longer in it. A service that waits for secret values is
// neither deployed nor removed: whatever ran before keeps running.
func (r *EnvironmentReconciler) deployWorkloads(ctx context.Context, env *v1alpha1.Environment, project *v1alpha1.Project,
	rendered *v1alpha1.Stack, secrets *secretResolver, pullSecrets []string, phases phaseOutcome) (workloadOutcome, error) {
	var out workloadOutcome
	// Where a person adds a value that is missing. For previews that is the
	// environment they refer to: the next preview needs it as well.
	addTo := cmp.Or(secrets.reference, env.Name)
	b := &workloadBuilder{env: env, project: project, phases: phases, scheme: r.Scheme()}
	for _, name := range pullSecrets {
		b.pullSecrets = append(b.pullSecrets, corev1.LocalObjectReference{Name: name})
	}

	wanted := map[string]bool{}
	for _, svc := range rendered.Services {
		resolved, err := secrets.resolve(ctx, svc)
		if err != nil {
			return out, err
		}
		objects, err := b.objects(svc, resolved)
		if err != nil {
			return out, err
		}
		for _, obj := range objects {
			wanted[objectID(obj)] = true
		}
		status := v1alpha1.ServiceStatus{Name: svc.Name, URL: phases.urls[svc.Name]}
		if status.URL == "" && svc.Type == v1alpha1.ServiceWeb {
			status.URL = fmt.Sprintf("http://%s.%s.svc:%d", svc.Name, env.Name, svc.Port)
		}
		if len(resolved.missing) > 0 {
			status.Message = "waiting for secret values: " + strings.Join(resolved.missing, ", ")
			out.services = append(out.services, status)
			out.missingSecrets = append(out.missingSecrets, fmt.Sprintf(
				"service %q needs %s: add them to a Secret named %q in namespace %q, or to one of the project's secrets",
				svc.Name, strings.Join(resolved.missing, ", "), svc.Name, addTo))
			continue
		}
		for _, obj := range objects {
			if d, ok := obj.(*appsv1.Deployment); ok && d.Spec.Replicas == nil {
				if err := r.handReplicasOver(ctx, d, ptr.Deref(svc.Autoscaling, v1alpha1.Autoscaling{}).Min); err != nil {
					return out, err
				}
			}
			if err := phase.Apply(ctx, r.Client, obj, fieldOwner); err != nil {
				return out, err
			}
			if _, orphaned := obj.GetLabels()[v1alpha1.LabelOrphaned]; orphaned {
				// The service is back in the stack.
				before := obj.DeepCopyObject().(client.Object)
				labels := obj.GetLabels()
				delete(labels, v1alpha1.LabelOrphaned)
				obj.SetLabels(labels)
				if err := r.Patch(ctx, obj, client.MergeFrom(before)); err != nil {
					return out, err
				}
			}
			switch applied := obj.(type) {
			case *appsv1.Deployment:
				var failed bool
				status.Ready, failed, status.Message = deploymentProgress(applied)
				if failed {
					out.failed = append(out.failed, svc.Name)
				}
			case *batchv1.CronJob:
				status.Ready = true
			}
		}
		out.services = append(out.services, status)
	}

	orphaned, err := r.prune(ctx, env, project, rendered, wanted)
	out.orphaned = orphaned
	return out, err
}

// handoverOwner owns a Deployment's replica count for the moment between
// the operator letting go of it and the autoscaler taking it.
const handoverOwner = client.FieldOwner("kubernetes-environments-hpa-handover")

// handReplicasOver runs before a Deployment is applied without a replica
// count, which is how a service that is autoscaled is applied. If the
// operator set the count until now, letting go of it would make the
// cluster fall back to one replica until the autoscaler catches up: a
// service running five replicas would drop to one. So the count it has now
// (at least the autoscaler's minimum) is first written under another
// owner's name. The autoscaler changes it from there.
func (r *EnvironmentReconciler) handReplicasOver(ctx context.Context, wanted *appsv1.Deployment, minimum int32) error {
	current := &appsv1.Deployment{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(wanted), current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !ownsReplicas(current, string(fieldOwner)) {
		return nil
	}
	keep := max(ptr.Deref(current.Spec.Replicas, 1), minimum, 1)
	handover := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": current.Name, "namespace": current.Namespace},
		"spec":     map[string]any{"replicas": int64(keep)},
	}}
	return r.Apply(ctx, client.ApplyConfigurationFromUnstructured(handover), handoverOwner, client.ForceOwnership)
}

// ownsReplicas reports whether a manager applied the Deployment's spec.replicas.
func ownsReplicas(d *appsv1.Deployment, manager string) bool {
	for _, entry := range d.ManagedFields {
		if entry.Manager != manager || entry.Subresource != "" || entry.FieldsV1 == nil {
			continue
		}
		var fields struct {
			Spec map[string]json.RawMessage `json:"f:spec"`
		}
		if json.Unmarshal(entry.FieldsV1.Raw, &fields) == nil {
			if _, ok := fields.Spec["f:replicas"]; ok {
				return true
			}
		}
	}
	return false
}

// deploymentProgress summarises a Deployment's rollout.
func deploymentProgress(d *appsv1.Deployment) (ready, failed bool, message string) {
	want := ptr.Deref(d.Spec.Replicas, 1)
	for _, c := range d.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse {
			return false, true, "the rollout gave up: " + c.Message
		}
	}
	current := d.Status.ObservedGeneration >= d.Generation
	if current && d.Status.UpdatedReplicas >= want && d.Status.AvailableReplicas >= want && d.Status.Replicas == d.Status.UpdatedReplicas {
		return true, false, ""
	}
	available := d.Status.AvailableReplicas
	if !current {
		available = 0
	}
	return false, false, fmt.Sprintf("%d of %d replicas available", available, want)
}

// prune deletes managed objects that the stack no longer asks for. In
// production with removalPolicy Retain, objects of services that left the
// stack are kept and labelled orphaned instead. It returns the orphaned
// service names.
func (r *EnvironmentReconciler) prune(ctx context.Context, env *v1alpha1.Environment, project *v1alpha1.Project,
	rendered *v1alpha1.Stack, wanted map[string]bool) ([]string, error) {
	inStack := map[string]bool{}
	for _, svc := range rendered.Services {
		inStack[svc.Name] = true
	}
	retain := env.Spec.Kind == v1alpha1.KindProduction && project.Spec.Production.RemovalPolicy != v1alpha1.RemovalDelete
	orphaned := map[string]bool{}

	for _, kind := range prunable {
		list := kind.DeepCopyObject().(client.ObjectList)
		err := r.List(ctx, list, client.InNamespace(env.Name), client.MatchingLabels{
			v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue, v1alpha1.LabelEnvironment: env.Name,
		})
		if err != nil {
			return nil, err
		}
		err = meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			service := obj.GetLabels()[v1alpha1.LabelService]
			if wanted[objectID(obj)] || service == "" || !obj.GetDeletionTimestamp().IsZero() {
				return nil
			}
			if retain && !inStack[service] {
				orphaned[service] = true
				if obj.GetLabels()[v1alpha1.LabelOrphaned] == "true" {
					return nil
				}
				before := obj.DeepCopyObject().(client.Object)
				labels := obj.GetLabels()
				labels[v1alpha1.LabelOrphaned] = "true"
				obj.SetLabels(labels)
				log.FromContext(ctx).Info("service left the stack; keeping it as orphaned", "object", objectID(obj))
				return client.IgnoreNotFound(r.Patch(ctx, obj, client.MergeFrom(before)))
			}
			log.FromContext(ctx).Info("removing object the stack no longer asks for", "object", objectID(obj))
			if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return sortedKeys(orphaned), nil
}

// resolvedSecrets says where a service's secretEnv values come from.
type resolvedSecrets struct {
	// env are references to the keys found in the service's own Secret or
	// in a project secret.
	env []corev1.EnvVar
	// missing are the names found nowhere.
	missing []string
	// hash changes whenever a value the service uses changes.
	hash string
}

// secretResolver finds secretEnv values among the Secrets of a namespace.
type secretResolver struct {
	reader    client.Reader
	namespace string
	// shared are copied project secrets, searched in order after the
	// service's own Secret.
	shared []string
	// phaseProvided are injected whole into every service.
	phaseProvided []string
	// reference, when set, is the environment a preview takes values from
	// that it finds nowhere else: first what that environment has for the
	// service itself, then what it gets from the project (referred).
	reference string
	referred  []string
	loaded    map[string]map[string][]byte
	ownLoaded map[string]map[string][]byte
}

// own returns the data of the Secret a person made for one service: the
// Secret named after it. A Secret of that name which the operator or one of
// its phases made (it carries their label) is not the service's: it may
// hold a repository token or cloud credentials, and a stack file must not
// be able to ask for those by choosing a service name.
func (s *secretResolver) own(ctx context.Context, name string) (map[string][]byte, error) {
	if data, ok := s.ownLoaded[name]; ok {
		return data, nil
	}
	var secret corev1.Secret
	err := s.reader.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: name}, &secret)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	data := secret.Data
	if err != nil || secret.Labels[v1alpha1.LabelManagedBy] == v1alpha1.ManagedByValue {
		data = nil
	}
	if s.ownLoaded == nil {
		s.ownLoaded = map[string]map[string][]byte{}
	}
	s.ownLoaded[name] = data
	return data, nil
}

func (s *secretResolver) data(ctx context.Context, name string) (map[string][]byte, error) {
	if data, ok := s.loaded[name]; ok {
		return data, nil
	}
	data, err := secretData(ctx, s.reader, s.namespace, name)
	if err != nil {
		return nil, err
	}
	if s.loaded == nil {
		s.loaded = map[string]map[string][]byte{}
	}
	s.loaded[name] = data
	return data, nil
}

func (s *secretResolver) resolve(ctx context.Context, svc v1alpha1.Service) (resolvedSecrets, error) {
	var out resolvedSecrets
	digest := sha256.New()
	for _, name := range s.phaseProvided {
		data, err := s.data(ctx, name)
		if err != nil {
			return out, err
		}
		for _, key := range sortedKeys(data) {
			fmt.Fprintf(digest, "%s/%s=%x;", name, key, data[key])
		}
	}
	for _, key := range svc.SecretEnv {
		found := false
		names := append([]string{svc.Name}, s.shared...)
		if s.reference != "" {
			names = append(names, stack.ReferencePrefix+svc.Name)
		}
		for i, name := range append(names, s.referred...) {
			load := s.data
			if i == 0 {
				load = s.own
			}
			data, err := load(ctx, name)
			if err != nil {
				return out, err
			}
			if value, ok := data[key]; ok {
				found = true
				fmt.Fprintf(digest, "%s/%s=%x;", name, key, value)
				// A phase-provided Secret is injected whole; no reference needed.
				if !contains(s.phaseProvided, name) {
					out.env = append(out.env, corev1.EnvVar{Name: key, ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key},
					}})
				}
				break
			}
		}
		if !found {
			out.missing = append(out.missing, key)
		}
	}
	out.hash = hex.EncodeToString(digest.Sum(nil))[:16]
	return out, nil
}

func contains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

// workloadBuilder turns services into Kubernetes objects.
type workloadBuilder struct {
	env     *v1alpha1.Environment
	project *v1alpha1.Project
	phases  phaseOutcome
	scheme  *runtime.Scheme
	// pullSecrets are the registry logins every pod pulls its image with.
	pullSecrets []corev1.LocalObjectReference
}

// full reports whether services run at the size the stack file says:
// everywhere but in previews.
func (b *workloadBuilder) full() bool { return b.env.Spec.Kind != v1alpha1.KindPreview }

func (b *workloadBuilder) labels(svc v1alpha1.Service) map[string]string {
	labels := environmentLabels(b.env)
	labels[v1alpha1.LabelService] = svc.Name
	labels["app.kubernetes.io/name"] = svc.Name
	return labels
}

func (b *workloadBuilder) meta(svc v1alpha1.Service) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: svc.Name, Namespace: b.env.Name, Labels: b.labels(svc)}
}

func selector(svc v1alpha1.Service) map[string]string {
	return map[string]string{v1alpha1.LabelService: svc.Name}
}

// objects returns everything one service needs, each owned by the Environment.
func (b *workloadBuilder) objects(svc v1alpha1.Service, secrets resolvedSecrets) ([]client.Object, error) {
	var objects []client.Object
	pod := b.podTemplate(svc, secrets)

	switch svc.Type {
	case v1alpha1.ServiceCron:
		pod.Spec.RestartPolicy = corev1.RestartPolicyOnFailure
		objects = append(objects, &batchv1.CronJob{
			ObjectMeta: b.meta(svc),
			Spec: batchv1.CronJobSpec{
				Schedule:          svc.Schedule,
				ConcurrencyPolicy: batchv1.ForbidConcurrent,
				// A run that could not start on time (the cluster was
				// busy or down) is still started up to five minutes late,
				// and no later. Without a deadline a job that missed many
				// runs is never started again.
				StartingDeadlineSeconds:    ptr.To[int64](300),
				SuccessfulJobsHistoryLimit: ptr.To[int32](1),
				FailedJobsHistoryLimit:     ptr.To[int32](3),
				JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
					BackoffLimit: ptr.To[int32](2),
					Template:     pod,
				}},
			},
		})
	default:
		replicas, minimum := b.replicas(svc)
		objects = append(objects, &appsv1.Deployment{
			ObjectMeta: b.meta(svc),
			Spec: appsv1.DeploymentSpec{
				Replicas: replicas,
				Selector: &metav1.LabelSelector{MatchLabels: selector(svc)},
				// Never take a running replica away before its replacement is ready.
				Strategy: appsv1.DeploymentStrategy{
					Type: appsv1.RollingUpdateDeploymentStrategyType,
					RollingUpdate: &appsv1.RollingUpdateDeployment{
						MaxUnavailable: ptr.To(intstr.FromInt32(0)),
						MaxSurge:       ptr.To(intstr.FromInt32(1)),
					},
				},
				Template: pod,
			},
		})
		if svc.Type == v1alpha1.ServiceWeb {
			objects = append(objects, &corev1.Service{
				ObjectMeta: b.meta(svc),
				Spec: corev1.ServiceSpec{
					Selector: selector(svc),
					Ports: []corev1.ServicePort{{
						Name: "http", Port: svc.Port, TargetPort: intstr.FromInt32(svc.Port), Protocol: corev1.ProtocolTCP,
					}},
				},
			})
		}
		if b.full() && svc.Autoscaling != nil {
			objects = append(objects, &autoscalingv2.HorizontalPodAutoscaler{
				ObjectMeta: b.meta(svc),
				Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
					ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: svc.Name},
					MinReplicas:    ptr.To(svc.Autoscaling.Min),
					MaxReplicas:    svc.Autoscaling.Max,
					Metrics: []autoscalingv2.MetricSpec{{
						Type: autoscalingv2.ResourceMetricSourceType,
						Resource: &autoscalingv2.ResourceMetricSource{
							Name: corev1.ResourceCPU,
							Target: autoscalingv2.MetricTarget{
								Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr.To(svc.Autoscaling.TargetCPU),
							},
						},
					}},
				},
			})
		}
		if b.full() && minimum > 1 {
			objects = append(objects, &policyv1.PodDisruptionBudget{
				ObjectMeta: b.meta(svc),
				Spec: policyv1.PodDisruptionBudgetSpec{
					MaxUnavailable: ptr.To(intstr.FromInt32(1)),
					Selector:       &metav1.LabelSelector{MatchLabels: selector(svc)},
				},
			})
		}
	}
	for _, obj := range objects {
		if err := controllerutil.SetControllerReference(b.env, obj, b.scheme); err != nil {
			return nil, err
		}
	}
	return objects, nil
}

// replicas returns the Deployment's replica count (nil when an autoscaler
// owns it) and the fewest replicas the service ever runs with.
func (b *workloadBuilder) replicas(svc v1alpha1.Service) (replicas *int32, minimum int32) {
	if svc.Autoscaling != nil {
		return nil, svc.Autoscaling.Min
	}
	n := ptr.Deref(svc.Replicas, 1)
	return &n, n
}

// stopDelaySeconds is how long a web pod keeps serving after it is told to
// stop. It comes out of the 30 seconds a pod has to stop in.
const stopDelaySeconds = 5

func (b *workloadBuilder) podTemplate(svc v1alpha1.Service, secrets resolvedSecrets) corev1.PodTemplateSpec {
	// Later sources win: phases, then the stack file.
	values := map[string]string{}
	for k, v := range b.phases.env {
		values[k] = v
	}
	for k, v := range svc.Env {
		values[k] = v
	}
	var env []corev1.EnvVar
	for _, name := range sortedKeys(values) {
		env = append(env, corev1.EnvVar{Name: name, Value: values[name]})
	}
	secretEnv := append([]corev1.EnvVar(nil), secrets.env...)
	sort.Slice(secretEnv, func(i, j int) bool { return secretEnv[i].Name < secretEnv[j].Name })
	env = append(env, secretEnv...)

	var envFrom []corev1.EnvFromSource
	for _, name := range b.phases.secretEnvFrom {
		envFrom = append(envFrom, corev1.EnvFromSource{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: name},
		}})
	}

	container := corev1.Container{
		Name:    svc.Name,
		Image:   svc.Image,
		Command: svc.Command,
		Args:    svc.Args,
		Env:     env,
		EnvFrom: envFrom,
	}
	if !svc.RelaxedSecurity {
		// Not forced to run as another user: many images only start as
		// the user they were built for.
		container.SecurityContext = &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		}
	}
	if svc.Resources != nil {
		container.Resources = *svc.Resources.DeepCopy()
	}
	if svc.Type == v1alpha1.ServiceWeb {
		container.Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: svc.Port, Protocol: corev1.ProtocolTCP}}
		probe := corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(svc.Port)}}
		if svc.HealthPath != "" {
			probe = corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: svc.HealthPath, Port: intstr.FromInt32(svc.Port)}}
			container.LivenessProbe = &corev1.Probe{ProbeHandler: probe, InitialDelaySeconds: 10, PeriodSeconds: 10, FailureThreshold: 6}
		}
		container.ReadinessProbe = &corev1.Probe{ProbeHandler: probe, PeriodSeconds: 5}
		// A pod is told to stop at the same moment the cluster starts
		// taking it out of the Service, so for a moment requests still
		// arrive. It keeps serving for that moment. The kubelet does the
		// waiting: the image needs no `sleep` program.
		container.Lifecycle = &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{
			Sleep: &corev1.SleepAction{Seconds: stopDelaySeconds},
		}}
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      b.labels(svc),
			Annotations: map[string]string{secretsHashAnnotation: secrets.hash},
		},
		Spec: corev1.PodSpec{
			Containers:       []corev1.Container{container},
			ImagePullSecrets: b.pullSecrets,
			// Environment code gets no Kubernetes API credentials and no
			// list of the namespace's other services in its environment.
			AutomountServiceAccountToken: ptr.To(false),
			EnableServiceLinks:           ptr.To(false),
		},
	}
}

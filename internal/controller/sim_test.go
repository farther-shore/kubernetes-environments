package controller_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/helper"
	"github.com/farther-shore/kubernetes-environments/phase"
	"github.com/farther-shore/kubernetes-environments/test/fakeconnector"
	"github.com/farther-shore/kubernetes-environments/test/fakedb"
	"github.com/farther-shore/kubernetes-environments/test/fakeplatform"
)

// The test control plane runs no kubelet and no Job controller. simulator
// plays their part for the pods the phases start: it runs the fake
// connector for rule and enrollment Jobs, and reports connector Deployments as available
// once the fake platform accepts them.

var (
	platform    *fakeplatform.Server
	platformURL string
	database    *fakedb.Server
	databaseURL string
	sim         = &simulator{logs: map[string]string{}}
)

const (
	connectorNamespace = "environments-connectors"
	neonToken          = "neon-t0ken"
	supabaseToken      = "supabase-t0ken"
)

type simulator struct {
	mu   sync.Mutex
	logs map[string]string // namespace/pod -> output
	// noConnectors keeps connector Deployments from becoming available.
	noConnectors bool
}

// Tail implements phase.Logs.
func (s *simulator) Tail(_ context.Context, namespace, pod, _ string, _ int64) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logs[namespace+"/"+pod], nil
}

func (s *simulator) run(ctx context.Context) {
	for ctx.Err() == nil {
		var jobs batchv1.JobList
		if err := k8s.List(ctx, &jobs); err == nil {
			for i := range jobs.Items {
				s.job(ctx, &jobs.Items[i])
			}
			s.collectPods(ctx)
		}
		var deployments appsv1.DeploymentList
		if err := k8s.List(ctx, &deployments); err == nil {
			for i := range deployments.Items {
				s.deployment(ctx, &deployments.Items[i])
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// env resolves a container's environment, reading Secrets like a kubelet.
func containerEnv(ctx context.Context, namespace string, c corev1.Container) map[string]string {
	out := map[string]string{}
	for _, e := range c.Env {
		out[e.Name] = e.Value
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			var secret corev1.Secret
			if err := k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: e.ValueFrom.SecretKeyRef.Name}, &secret); err == nil {
				out[e.Name] = string(secret.Data[e.ValueFrom.SecretKeyRef.Key])
			}
		}
	}
	return out
}

// mounted reads a file from the Secret or ConfigMap volume it is mounted from.
func mounted(ctx context.Context, namespace string, pod corev1.PodSpec, c corev1.Container, path string) ([]byte, error) {
	for _, mount := range c.VolumeMounts {
		name, inside := strings.CutPrefix(path, mount.MountPath+"/")
		if !inside {
			continue
		}
		for _, volume := range pod.Volumes {
			if volume.Name != mount.Name {
				continue
			}
			if volume.Secret != nil {
				var secret corev1.Secret
				if err := k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: volume.Secret.SecretName}, &secret); err != nil {
					return nil, err
				}
				return secret.Data[name], nil
			}
			if volume.ConfigMap != nil {
				var cm corev1.ConfigMap
				if err := k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: volume.ConfigMap.Name}, &cm); err != nil {
					return nil, err
				}
				if value, ok := cm.Data[name]; ok {
					return []byte(value), nil
				}
			}
		}
	}
	return nil, os.ErrNotExist
}

func finished(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// pod makes, or updates, the pod a Job controller would have made.
func (s *simulator) pod(ctx context.Context, job *batchv1.Job, status corev1.PodStatus) (*corev1.Pod, error) {
	labels := map[string]string{"job-name": job.Name}
	for key, value := range job.Spec.Template.Labels {
		labels[key] = value
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-sim", Namespace: job.Namespace, Labels: labels},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "none", SecurityContext: phase.Locked(1000)}}, RestartPolicy: corev1.RestartPolicyNever},
	}
	err := k8s.Create(ctx, pod)
	if apierrors.IsAlreadyExists(err) {
		err = k8s.Get(ctx, client.ObjectKeyFromObject(pod), pod)
	}
	if err != nil {
		return nil, err
	}
	if pod.Status.Phase == status.Phase && len(status.ContainerStatuses) == 0 {
		return pod, nil
	}
	pod.Status.Phase, pod.Status.ContainerStatuses = status.Phase, status.ContainerStatuses
	return pod, k8s.Status().Update(ctx, pod)
}

// collectPods removes the pods of Jobs that are gone, as the cluster's
// garbage collector does once they have stopped.
func (s *simulator) collectPods(ctx context.Context) {
	var pods corev1.PodList
	if err := k8s.List(ctx, &pods, client.HasLabels{"job-name"}); err != nil {
		return
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		err := k8s.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: pod.Labels["job-name"]}, &batchv1.Job{})
		if apierrors.IsNotFound(err) {
			_ = k8s.Delete(ctx, pod, client.GracePeriodSeconds(0))
		}
	}
}

func (s *simulator) job(ctx context.Context, job *batchv1.Job) {
	if finished(job) || !job.DeletionTimestamp.IsZero() {
		return
	}
	spec := job.Spec.Template.Spec
	ok, output, words := true, "", ""
	switch job.Labels[v1alpha1.LabelComponent] {
	case "connection-job":
		c := spec.Containers[0]
		env := containerEnv(ctx, job.Namespace, c)
		var stdout, stderr bytes.Buffer
		exit := fakeconnector.Run(ctx, fakeconnector.Options{
			Args: c.Args, Getenv: func(name string) string { return env[name] }, Stdout: &stdout, Stderr: &stderr,
			ReadFile: func(path string) ([]byte, error) { return mounted(ctx, job.Namespace, spec, c, path) },
		})
		ok, output = exit == 0, stdout.String()+stderr.String()
	case "network-connector-enroll":
		ok, output = s.setup(ctx, job)
	default:
		return
	}

	// The pod a Job controller would have made, with what it printed.
	status := corev1.PodStatus{Phase: corev1.PodSucceeded}
	if !ok {
		status.Phase = corev1.PodFailed
	}
	if words != "" {
		status.ContainerStatuses = []corev1.ContainerStatus{{Name: "run", State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: words},
		}}}
	}
	pod, err := s.pod(ctx, job, status)
	if err != nil {
		if !apierrors.IsConflict(err) {
			fmt.Fprintln(os.Stderr, "simulator: the pod of job", job.Name, err)
		}
		return
	}
	s.mu.Lock()
	s.logs[job.Namespace+"/"+pod.Name] = output
	s.mu.Unlock()

	now := metav1.Now()
	job.Status.StartTime = &now
	if ok {
		job.Status.Succeeded = 1
		job.Status.CompletionTime = &now
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
	} else {
		job.Status.Failed = 1
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
	}
	if err := k8s.Status().Update(ctx, job); err != nil && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
		fmt.Fprintln(os.Stderr, "simulator: finishing job", job.Name, err)
	}
}

// setup plays a connector set-up Job (creating the key, or enrolling): it
// runs the fake connector in a scratch state directory and saves that
// directory the way the helper does.
func (s *simulator) setup(ctx context.Context, job *batchv1.Job) (bool, string) {
	spec := job.Spec.Template.Spec
	save := spec.Containers[0]
	dir, err := os.MkdirTemp("", "connector-state-")
	if err != nil {
		return false, err.Error()
	}
	defer os.RemoveAll(dir)
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	var output bytes.Buffer
	var running []chan int
	for _, step := range spec.InitContainers {
		if len(step.Command) > 1 && step.Command[1] == "seed" {
			// helper seed <from> <to> [file ...]
			for _, name := range step.Command[4:] {
				if content, err := mounted(ctx, job.Namespace, spec, step, step.Command[2]+"/"+name); err == nil {
					_ = os.WriteFile(dir+"/"+name, content, 0o600)
				}
			}
			continue
		}
		env := containerEnv(ctx, job.Namespace, step)
		env["FS_TUNNEL_STATE_DIR"] = dir
		opts := fakeconnector.Options{
			Args: step.Args, Getenv: func(name string) string { return env[name] }, Stdout: &output, Stderr: &output,
			ReadFile: func(path string) ([]byte, error) { return mounted(ctx, job.Namespace, spec, step, path) },
			Interval: 50 * time.Millisecond,
		}
		if step.RestartPolicy == nil {
			if fakeconnector.Run(runCtx, opts) != 0 {
				return false, output.String()
			}
			continue
		}
		done := make(chan int, 1)
		running = append(running, done)
		go func() { done <- fakeconnector.Run(runCtx, opts) }()
	}
	args := map[string]string{}
	for i := 2; i+1 < len(save.Command); i += 2 {
		args[save.Command[i]] = save.Command[i+1]
	}
	err = helper.Save(ctx, dir, args["--wait-for"], 2*time.Second, func(data map[string][]byte) error {
		secret := &corev1.Secret{}
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: args["--namespace"], Name: args["--secret"]}, secret); err != nil {
			return err
		}
		secret.Data = data
		if name, value, ok := strings.Cut(args["--annotate"], "="); ok {
			if secret.Annotations == nil {
				secret.Annotations = map[string]string{}
			}
			secret.Annotations[name] = value
		}
		return k8s.Update(ctx, secret)
	})
	stop()
	for _, done := range running {
		<-done
	}
	return err == nil, output.String()
}

// deployment reports a connector Deployment as available when the fake
// platform accepts what it would connect as.
func (s *simulator) deployment(ctx context.Context, d *appsv1.Deployment) {
	component := d.Labels[v1alpha1.LabelComponent]
	if component != "connector" && component != "network-connector" {
		return
	}
	s.mu.Lock()
	blocked := s.noConnectors
	s.mu.Unlock()
	if blocked || (d.Status.ObservedGeneration == d.Generation && d.Status.AvailableReplicas > 0) {
		return
	}
	c := d.Spec.Template.Spec.Containers[0]
	env := containerEnv(ctx, d.Namespace, c)
	if component == "connector" {
		// A relay is ready once the platform grants it its connection.
		body, _ := json.Marshal(map[string]string{"backend": env["FS_BACKEND"], "environment": env["FS_ENVIRONMENT"], "target": env["FS_TUNNEL_TARGET"]})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, env["FARTHERSHORE_API_URL"]+"/v1/runtime/ephemeral-relay/connect-grant", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+env["FS_SECRET_KEY"])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return
		}
	}
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: want, UpdatedReplicas: want, ReadyReplicas: want, AvailableReplicas: want}
	_ = k8s.Status().Update(ctx, d)
}

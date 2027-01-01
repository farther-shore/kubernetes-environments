package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/stack"
	"github.com/farther-shore/kubernetes-environments/phase"
)

const (
	networkPolicyName = "environment-isolation"
	resourceQuotaName = "environment-quota"
)

// privateRanges are never reachable from an environment, even when internet
// egress is allowed: other tenants, the cluster's own services and the
// cloud's metadata address all live in them.
var (
	privateRangesV4 = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16"}
	privateRangesV6 = []string{"fc00::/7", "fe80::/10"}
)

// namespaceConflictError means the environment's namespace name is taken.
type namespaceConflictError struct{ message string }

func (e *namespaceConflictError) Error() string { return e.message }

func environmentLabels(env *v1alpha1.Environment) map[string]string {
	return map[string]string{
		v1alpha1.LabelManagedBy:        v1alpha1.ManagedByValue,
		v1alpha1.LabelEnvironment:      env.Name,
		v1alpha1.LabelProject:          env.Spec.ProjectRef.Name,
		v1alpha1.LabelProjectNamespace: env.Spec.ProjectRef.Namespace,
		v1alpha1.LabelKind:             string(env.Spec.Kind),
	}
}

// ownsNamespace reports whether ns is the namespace the operator created for
// env. Labels prove nothing: anyone who may create a namespace can put them
// on it, and would be handed the project's secrets.
func ownsNamespace(env *v1alpha1.Environment, ns *corev1.Namespace) bool {
	if env.Status.NamespaceUID != "" {
		return ns.UID == env.Status.NamespaceUID
	}
	token := ns.Annotations[v1alpha1.AnnotationNamespaceClaim]
	return token != "" && env.Status.NamespaceClaim == claimOf(token)
}

func claimOf(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ensureNamespace creates the environment's namespace, or checks that the
// existing one is the one it created. It never adopts a namespace someone
// else made. Only an administrator can say that another one is the
// environment's, by writing its UID to status.namespaceUID.
func (r *EnvironmentReconciler) ensureNamespace(ctx context.Context, env, before *v1alpha1.Environment, project *v1alpha1.Project) error {
	labels, annotations := r.namespaceMetadata(env, project)
	record := func(uid types.UID, claim string) error {
		if env.Status.NamespaceUID == uid && env.Status.NamespaceClaim == claim {
			return nil
		}
		return r.patchStatusNow(ctx, env, before, map[string]any{"namespaceUID": uid, "namespaceClaim": claim},
			func(status *v1alpha1.EnvironmentStatus) { status.NamespaceUID, status.NamespaceClaim = uid, claim })
	}

	ns := &corev1.Namespace{}
	err := r.APIReader.Get(ctx, client.ObjectKey{Name: env.Name}, ns)
	if apierrors.IsNotFound(err) {
		token := rand.Text()
		if err := record("", claimOf(token)); err != nil {
			return err
		}
		annotations[v1alpha1.AnnotationNamespaceClaim] = token
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env.Name, Labels: labels, Annotations: annotations}}
		if err := r.Create(ctx, ns); err != nil {
			return err
		}
		return record(ns.UID, env.Status.NamespaceClaim)
	}
	if err != nil {
		return err
	}
	if !ownsNamespace(env, ns) {
		return &namespaceConflictError{fmt.Sprintf(
			"namespace %q already exists and is not the one on record for this environment, so nothing in it is touched. "+
				"If somebody else made it, give the project another name. If it is this environment's own, for example because the cluster was restored from a backup, "+
				"do not delete it: an administrator can hand it back, see \"After restoring a cluster\" in docs/security.md", env.Name)}
	}
	if err := record(ns.UID, env.Status.NamespaceClaim); err != nil {
		return err
	}
	if !ns.DeletionTimestamp.IsZero() {
		return &namespaceConflictError{fmt.Sprintf(
			"namespace %q is being deleted; waiting for it to go", env.Name)}
	}
	unchanged := ns.DeepCopy()
	if ns.Labels == nil {
		ns.Labels = map[string]string{}
	}
	// Only what is wanted is written: a label or annotation somebody added
	// afterwards stays.
	for k, v := range labels {
		ns.Labels[k] = v
	}
	if len(annotations) > 0 && ns.Annotations == nil {
		ns.Annotations = map[string]string{}
	}
	for k, v := range annotations {
		ns.Annotations[k] = v
	}
	if equality.Semantic.DeepEqual(unchanged.Labels, ns.Labels) && equality.Semantic.DeepEqual(unchanged.Annotations, ns.Annotations) {
		return nil
	}
	return r.Patch(ctx, ns, client.MergeFrom(unchanged))
}

// namespaceMetadata is what the environment's namespace is labelled and
// annotated with: what whoever runs the operator set for every namespace,
// then what the Project adds where Projects may, then the operator's own
// labels, which nothing replaces. The operator's own annotation, the claim,
// is not among them: it is written once, when the namespace is created.
func (r *EnvironmentReconciler) namespaceMetadata(env *v1alpha1.Environment, project *v1alpha1.Project) (labels, annotations map[string]string) {
	labels, annotations = map[string]string{}, map[string]string{}
	maps.Copy(labels, r.NamespaceLabels)
	maps.Copy(annotations, r.NamespaceAnnotations)
	if r.TrustProjects && project != nil && project.Spec.Namespace != nil {
		maps.Copy(labels, project.Spec.Namespace.Labels)
		maps.Copy(annotations, project.Spec.Namespace.Annotations)
	}
	maps.Copy(labels, environmentLabels(env))
	labels["pod-security.kubernetes.io/enforce"] = "baseline"
	delete(annotations, v1alpha1.AnnotationNamespaceClaim)
	return labels, annotations
}

// deleteNamespace deletes the environment's namespace and reports whether it
// is gone. A namespace that is not ours is left alone.
func (r *EnvironmentReconciler) deleteNamespace(ctx context.Context, env *v1alpha1.Environment) (gone bool, err error) {
	ns := &corev1.Namespace{}
	err = r.APIReader.Get(ctx, client.ObjectKey{Name: env.Name}, ns)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !ownsNamespace(env, ns) {
		return true, nil
	}
	if ns.DeletionTimestamp.IsZero() {
		// Exactly this namespace, not one that took its name meanwhile.
		err := r.Delete(ctx, ns, client.Preconditions{UID: &ns.UID})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return false, err
		}
	}
	return false, nil
}

// isolation is the NetworkPolicy of an environment's namespace. Its pods
// reach each other, DNS and, unless that is turned off, public addresses.
// Nothing private, in the cluster or around it, but the places an
// administrator named: for every environment in the operator's settings,
// and for some of a Project's in the Project. A stack file names none.
func (r *EnvironmentReconciler) isolation(env *v1alpha1.Environment, project *v1alpha1.Project) *networkingv1.NetworkPolicy {
	sameNamespace := []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}
	// Names are looked up at the cluster's DNS and nowhere else: "port 53,
	// anywhere" would be a way out for anything that speaks on port 53.
	egress := []networkingv1.NetworkPolicyEgressRule{{To: sameNamespace}, phase.DNSEgress()}
	if r.AllowInternetEgress {
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{
			{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: privateRangesV4}},
			{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: privateRangesV6}},
		}})
	}
	peers := append([]phase.Peer(nil), r.ExtraEgress...)
	if r.TrustProjects {
		for _, rule := range project.Spec.Egress {
			if phase.Receives(env, rule.Environments) {
				peers = append(peers, phase.Peer{CIDR: rule.CIDR, Namespace: rule.Namespace, Ports: rule.Ports})
			}
		}
	}
	egress = append(egress, phase.PeerRules(peers...)...)
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: networkPolicyName, Namespace: env.Name, Labels: environmentLabels(env)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: sameNamespace}},
			Egress:      egress,
		},
	}
}

// ensureIsolation applies the namespace's NetworkPolicy and, for previews
// with a configured quota, its ResourceQuota.
func (r *EnvironmentReconciler) ensureIsolation(ctx context.Context, env *v1alpha1.Environment, project *v1alpha1.Project) error {
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: env.Name, Labels: environmentLabels(env)}
	}
	policy := r.isolation(env, project)
	if err := phase.Apply(ctx, r.Client, policy, fieldOwner); err != nil {
		return err
	}

	quota := &corev1.ResourceQuota{ObjectMeta: meta(resourceQuotaName)}
	hard := project.Spec.Previews.Overrides.ResourceQuota
	if env.Spec.Kind != v1alpha1.KindPreview || len(hard) == 0 {
		return client.IgnoreNotFound(r.Delete(ctx, quota))
	}
	quota.Spec.Hard = hard
	return phase.Apply(ctx, r.Client, quota, fieldOwner)
}

// secretCopy is one Secret of the Project's namespace that an environment
// gets a copy of.
type secretCopy struct {
	// what describes it in messages; from and to are the names of the
	// Secret and of its copy.
	what, from, to string
	// pull: it has to be a registry login.
	pull bool
	// referred: a preview gets it only because its reference environment
	// does. The business's key is left out of the copy: which one previews
	// use is a setting of its own.
	referred bool
}

// What LabelProjectSecret says on the copies of project secrets and of
// registry logins.
const (
	copyOfSecret      = "true"
	copyOfPullSecret  = "image-pull"
	copyOfBusinessKey = "business"
	copyOfReference   = "reference"
)

// copyProjectSecrets copies the project's shared Secrets that are meant for
// this environment into its namespace and removes copies that are no longer
// listed (or no longer meant for it). It returns the names of the copies,
// apart from them those a preview gets only because its reference
// environment does, and a description of each one it could not make.
func (r *EnvironmentReconciler) copyProjectSecrets(ctx context.Context, env *v1alpha1.Environment, project *v1alpha1.Project) (copied, referred, problems []string, err error) {
	var wanted []secretCopy
	var refused []string
	byReference := map[string]bool{}
	for _, ps := range project.Spec.Secrets {
		byReference[ps.Name] = phase.ReceivesByReference(project, env, ps.Environments)
		if !byReference[ps.Name] && !phase.Receives(env, ps.Environments) {
			continue
		}
		if _, reserved := stack.ReservedName(ps.Name); reserved {
			refused = append(refused, fmt.Sprintf("project secret %q: the name is one the operator uses for its own Secrets; give it another name", ps.Name))
			continue
		}
		wanted = append(wanted, secretCopy{what: fmt.Sprintf("project secret %q", ps.Name), from: ps.SecretRef.Name, to: ps.Name, referred: byReference[ps.Name]})
	}
	all, problems, err := r.copySecrets(ctx, env, project, copyOfSecret, wanted)
	for _, name := range all {
		if byReference[name] {
			referred = append(referred, name)
		} else {
			copied = append(copied, name)
		}
	}
	return copied, referred, append(refused, problems...), err
}

// copyReferenceValues gives a preview the values its services ask for that
// a person put into the environment previews refer to: what that
// environment's own Secret for the service, the one named after it, holds
// of the service's secretEnv, and nothing else of it. The business's key is
// left out: which one previews use is a setting of its own. from is the
// namespace the values are looked for in, "" when the preview has no such
// environment; missing says that there should be one and is not.
func (r *EnvironmentReconciler) copyReferenceValues(ctx context.Context, env *v1alpha1.Environment, project *v1alpha1.Project,
	declared *v1alpha1.Stack) (from, missing string, err error) {
	if env.Spec.Kind != v1alpha1.KindPreview {
		return "", "", nil
	}
	reference, err := r.referenceOf(ctx, env, project)
	if err != nil {
		return "", "", err
	}
	wanted := map[string]bool{}
	if reference != nil {
		from = reference.Name
		theirs := &secretResolver{reader: r.Client, namespace: from}
		for _, svc := range declared.Services {
			if env.Spec.Skips(svc.Name) {
				continue
			}
			values, err := theirs.own(ctx, svc.Name)
			if err != nil {
				return "", "", err
			}
			data := map[string][]byte{}
			for _, key := range svc.SecretEnv {
				if value, ok := values[key]; ok && key != v1alpha1.BusinessSecretKey {
					data[key] = value
				}
			}
			if len(data) == 0 {
				continue
			}
			given := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: stack.ReferencePrefix + svc.Name, Namespace: env.Name, Labels: environmentLabels(env)},
				Type: corev1.SecretTypeOpaque, Data: data}
			given.Labels[v1alpha1.LabelProjectSecret] = copyOfReference
			if err := phase.Apply(ctx, r.Client, given, fieldOwner); err != nil {
				return "", "", err
			}
			wanted[given.Name] = true
		}
	} else if name := phase.Reference(project, env); name != "" {
		missing = fmt.Sprintf("the environment %q, which previews take values from (spec.previews.reference), is not there yet", name)
		if name == v1alpha1.AudienceProduction && !productionEnabled(project) {
			missing += ": this cluster does not run production (spec.production.enabled is false), so previews cannot take values from it here"
		} else if name == v1alpha1.AudienceProduction && project.Spec.Production.Trigger != v1alpha1.TriggerPush {
			missing += ": production goes out with the first published release"
		}
	}
	return from, missing, r.dropCopies(ctx, env, copyOfReference, wanted)
}

// referenceOf returns the environment a preview takes values from, once the
// operator has made it, and nil otherwise. It is always one of the same
// Project, in the namespace the operator created for it: another one of that
// name could hold somebody else's secrets.
func (r *EnvironmentReconciler) referenceOf(ctx context.Context, env *v1alpha1.Environment, project *v1alpha1.Project) (*v1alpha1.Environment, error) {
	name := phase.Reference(project, env)
	if name == "" {
		return nil, nil
	}
	var all v1alpha1.EnvironmentList
	if err := r.List(ctx, &all, client.MatchingFields{projectRefIndex: project.Namespace + "/" + project.Name}); err != nil {
		return nil, err
	}
	for i := range all.Items {
		reference := &all.Items[i]
		if reference.Spec.Kind == v1alpha1.KindPreview || reference.Spec.Audience() != name {
			continue
		}
		ns := &corev1.Namespace{}
		if err := r.APIReader.Get(ctx, client.ObjectKey{Name: reference.Name}, ns); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		if ownsNamespace(reference, ns) {
			return reference, nil
		}
	}
	return nil, nil
}

// copyPullSecrets does the same for the logins the services' images are
// pulled with. The copies are used by the cluster's nodes only: no service
// can ask for them in its secretEnv.
func (r *EnvironmentReconciler) copyPullSecrets(ctx context.Context, env *v1alpha1.Environment, project *v1alpha1.Project) (copied, problems []string, err error) {
	var wanted []secretCopy
	for _, login := range project.Spec.ImagePullSecrets {
		if phase.Receives(env, login.Environments) || phase.ReceivesByReference(project, env, login.Environments) {
			wanted = append(wanted, secretCopy{what: fmt.Sprintf("image pull secret %q", login.Name), from: login.Name, to: stack.ImagePullPrefix + login.Name, pull: true})
		}
	}
	return r.copySecrets(ctx, env, project, copyOfPullSecret, wanted)
}

func (r *EnvironmentReconciler) copySecrets(ctx context.Context, env *v1alpha1.Environment, project *v1alpha1.Project,
	kind string, list []secretCopy) (copied, problems []string, err error) {
	wanted := map[string]bool{}
	for _, item := range list {
		wanted[item.to] = true
		source := &corev1.Secret{}
		err := r.Get(ctx, client.ObjectKey{Namespace: project.Namespace, Name: item.from}, source)
		if apierrors.IsNotFound(err) {
			problems = append(problems, fmt.Sprintf("%s: Secret %q does not exist in namespace %q", item.what, item.from, project.Namespace))
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if item.pull && source.Type != corev1.SecretTypeDockerConfigJson && source.Type != corev1.SecretTypeDockercfg {
			problems = append(problems, fmt.Sprintf("%s: the Secret in namespace %q is not a registry login; make it with \"kubectl create secret docker-registry\"", item.what, project.Namespace))
			continue
		}
		data := source.Data
		if item.referred {
			data = maps.Clone(data)
			delete(data, v1alpha1.BusinessSecretKey)
		}
		// A Secret of that name that is not such a copy is somebody's own,
		// most likely the one a person made for a service. It is never
		// written over, and never becomes the operator's.
		theirs := &corev1.Secret{}
		err = r.Get(ctx, client.ObjectKey{Namespace: env.Name, Name: item.to}, theirs)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, nil, err
		}
		if err == nil && (theirs.Labels[v1alpha1.LabelManagedBy] != v1alpha1.ManagedByValue || theirs.Labels[v1alpha1.LabelProjectSecret] != kind) {
			problems = append(problems, fmt.Sprintf("%s: namespace %q already has a Secret named %q that the operator did not copy there, so it is left as it is and the copy is not made. "+
				"Give one of the two another name", item.what, env.Name, item.to))
			continue
		}
		labels := environmentLabels(env)
		labels[v1alpha1.LabelProjectSecret] = kind
		copy := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: item.to, Namespace: env.Name, Labels: labels},
			Type:       source.Type,
			Data:       data,
		}
		if err := phase.Apply(ctx, r.Client, copy, fieldOwner); err != nil {
			return nil, nil, err
		}
		copied = append(copied, item.to)
	}
	return copied, problems, r.dropCopies(ctx, env, kind, wanted)
}

// dropCopies removes the environment's copies of one kind but the wanted ones.
func (r *EnvironmentReconciler) dropCopies(ctx context.Context, env *v1alpha1.Environment, kind string, wanted map[string]bool) error {
	var existing corev1.SecretList
	if err := r.List(ctx, &existing, client.InNamespace(env.Name), client.MatchingLabels{v1alpha1.LabelProjectSecret: kind}); err != nil {
		return err
	}
	for i := range existing.Items {
		if !wanted[existing.Items[i].Name] {
			if err := r.Delete(ctx, &existing.Items[i]); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

// businessKeyRef is the key a Project names for the environment, or nil.
func businessKeyRef(env *v1alpha1.Environment, project *v1alpha1.Project) *v1alpha1.BusinessKeyRef {
	switch business := project.Spec.Business; {
	case business == nil:
		return nil
	case env.Spec.Kind == v1alpha1.KindProduction:
		return &business.SecretKeyRef
	default:
		return business.PreviewSecretKeyRef
	}
}

// dropBusinessKey removes the environment's copy of a business key when its
// Project names none for it any more.
func (r *EnvironmentReconciler) dropBusinessKey(ctx context.Context, env *v1alpha1.Environment, project *v1alpha1.Project) error {
	if businessKeyRef(env, project) != nil {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.BusinessSecretName, Namespace: env.Name}}))
}

// copyBusinessKey gives the environment its project's Farther Shore secret
// key: a Secret named v1alpha1.BusinessSecretName holding FS_SECRET_KEY,
// always read from the Project's own namespace. Production gets the key
// secretKeyRef names. Any other gets the key previewSecretKeyRef names and
// never production's: without one it gets no key at all, and any copy it
// had is removed (see dropBusinessKey). It returns the name of the copy (""
// when there is none) and, when the key cannot be found, what to fix.
func (r *EnvironmentReconciler) copyBusinessKey(ctx context.Context, env *v1alpha1.Environment, project *v1alpha1.Project) (name, problem string, err error) {
	copy := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.BusinessSecretName, Namespace: env.Name}}
	named := businessKeyRef(env, project)
	if named == nil {
		return "", "", nil
	}
	ref := *named
	if ref.Key == "" {
		ref.Key = v1alpha1.BusinessSecretKey
	}
	data, err := secretData(ctx, r.Client, project.Namespace, ref.Name)
	if err != nil {
		return "", "", err
	}
	if len(data[ref.Key]) == 0 {
		return "", fmt.Sprintf("the project's business key: Secret %q in namespace %q must hold the Farther Shore secret key under the key %q",
			ref.Name, project.Namespace, ref.Key), nil
	}
	copy.Labels = environmentLabels(env)
	copy.Labels[v1alpha1.LabelProjectSecret] = copyOfBusinessKey
	copy.Type = corev1.SecretTypeOpaque
	copy.Data = map[string][]byte{v1alpha1.BusinessSecretKey: data[ref.Key]}
	if err := phase.Apply(ctx, r.Client, copy, fieldOwner); err != nil {
		return "", "", err
	}
	return copy.Name, "", nil
}

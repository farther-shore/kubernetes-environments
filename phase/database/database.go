// Package database is the phase that gives every environment its own
// database: production its own, each preview the branch that belongs to its
// pull request. A DatabaseBinding says which provider holds the branches;
// the phase writes the connection details into a Secret of the
// environment's namespace, where every service receives them as environment
// variables. See docs/database.md.
package database

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/dbprovider"
	"github.com/farther-shore/kubernetes-environments/internal/netguard"
	"github.com/farther-shore/kubernetes-environments/phase"
)

const (
	// Name is the phase's name and its key in spec.phases.
	Name = "database"

	fieldOwner = client.FieldOwner("kubernetes-environments-database")

	stateName = "database-state"
	component = "database"

	// AnnotationBranch, on the Secret the phase writes, names the provider
	// branch the connection details belong to.
	AnnotationBranch = "environments.farthershore.com/database-branch"
	// AnnotationBinding names the DatabaseBinding the Secret came from.
	AnnotationBinding = "environments.farthershore.com/database-binding"

	defaultNeonProduction = "main"
	// defaultNeonTemplate names a preview's branch after its environment,
	// whose name no other environment in the cluster has. A name made of
	// the pull request's number alone is shared by every Project that keeps
	// its previews in the same Neon project: their pull requests have the
	// same numbers.
	defaultNeonTemplate = "preview/{{.Environment}}"
	// earlierNeonTemplate was the default before. An environment that
	// already has its branch under that name keeps it.
	earlierNeonTemplate     = "preview/pr-{{.PullRequest}}"
	defaultSupabaseTemplate = "{{.Branch}}"
)

// defaultKeys maps what a provider returns to the Secret keys it is written to.
var defaultKeys = map[string]string{
	dbprovider.ValueURL:         "DATABASE_URL",
	dbprovider.ValueDirectURL:   "DATABASE_URL_UNPOOLED",
	dbprovider.ValueSupabaseURL: "SUPABASE_URL",
	dbprovider.ValueJWTSecret:   "SUPABASE_JWT_SECRET",
}

// Config is spec.phases.database of a Project.
type Config struct {
	// BindingRef names one DatabaseBinding in the Project's namespace.
	BindingRef *BindingRef `json:"bindingRef,omitempty"`
	// Bindings names several, for projects with more than one database.
	Bindings []BindingRef `json:"bindings,omitempty"`
}

// BindingRef names a DatabaseBinding.
type BindingRef struct {
	Name string `json:"name"`
	// Prefix is put in front of every Secret key of this binding, so that
	// two databases do not both claim DATABASE_URL.
	Prefix string `json:"prefix,omitempty"`
}

// Options are the operator's own settings for the phase.
type Options struct {
	// HTTPClient talks to the providers. Default: one with a timeout that
	// keeps to Guard.
	HTTPClient *http.Client
	// Guard decides which provider URLs a DatabaseBinding may name. The
	// operator holds the provider's token, so it only sends it to a public
	// https address unless told otherwise.
	Guard *netguard.Policy
	// Events, when set, receives a warning for a branch the operator
	// created and can no longer delete.
	Events record.EventRecorder
}

// New returns the phase with defaults filled in.
func New(opts Options) Phase {
	if opts.HTTPClient == nil {
		opts.HTTPClient = opts.Guard.Client(30 * time.Second)
	}
	return Phase{opts}
}

// Phase is the database phase.
type Phase struct{ Options }

// Name implements phase.Phase.
func (Phase) Name() string { return Name }

// Enabled implements phase.Phase.
func (Phase) Enabled(req phase.Request) bool { return len(req.Config.Raw) > 0 }

// state is what the phase remembers about an environment, by binding name.
type state struct {
	Branches map[string]branch `json:"branches,omitempty"`
	// Replaced are branches the operator created for a binding and then
	// moved away from, because the binding's branchTemplate gives another
	// name now. They are deleted once every service uses the new branch.
	Replaced map[string][]branch `json:"replaced,omitempty"`
}

// replace makes b the binding's branch. One the operator created before
// under another name is kept on record, to be deleted.
func (st *state) replace(binding string, b branch) {
	if known := st.Branches[binding]; known.ours() && known.Name != b.Name {
		if st.Replaced == nil {
			st.Replaced = map[string][]branch{}
		}
		st.Replaced[binding] = append(st.Replaced[binding], known)
	}
	st.Branches[binding] = b
}

// settle looks at the branch on record for a binding before the provider is
// asked. A branch is a branch of one provider project: when the binding
// names another project, or another provider, than the branch was created
// in, the branch on record is not the one that will be found there under
// the same name. It is set aside, to be deleted where it is, instead of
// being written over by its namesake. A record written before the operator
// kept track of this is taken to belong where the binding points now.
func (st *state) settle(binding, provider, project string) {
	for i, old := range st.Replaced[binding] {
		if old.Provider == "" {
			st.Replaced[binding][i].Provider, st.Replaced[binding][i].Project = provider, project
		}
	}
	known, ok := st.Branches[binding]
	if !ok {
		return
	}
	if known.Provider == "" {
		known.Provider, known.Project = provider, project
		st.Branches[binding] = known
		return
	}
	if known.in(provider, project) {
		return
	}
	delete(st.Branches, binding)
	if known.ours() {
		if st.Replaced == nil {
			st.Replaced = map[string][]branch{}
		}
		st.Replaced[binding] = append(st.Replaced[binding], known)
	}
}

// takeBack makes a replaced branch the binding's own again when it is the
// one that is wanted now: the same name, in the same provider project.
func (st *state) takeBack(binding, name, provider, project string) {
	for i, old := range st.Replaced[binding] {
		if old.Name == name && old.in(provider, project) {
			st.Replaced[binding] = slices.Delete(st.Replaced[binding], i, i+1)
			st.replace(binding, old)
			return
		}
	}
}

// branch is a provider branch the operator created (or was about to).
type branch struct {
	Name string `json:"name"`
	ID   string `json:"id,omitempty"`
	// Created: the operator created it, so the operator deletes it.
	Created bool `json:"created,omitempty"`
	// Intent: the operator saw that no such branch existed and was about to
	// create it. This is written down BEFORE the provider is asked, because
	// the answer can be lost (a timeout, a restart) after the branch was
	// made. A branch with this name found later is therefore the operator's.
	// It is taken back when the provider says that it did not create it.
	Intent bool `json:"intent,omitempty"`
	// Provider and Project say where the branch is: the provider, and the
	// Neon project id or Supabase project ref it was created in. The
	// binding may point somewhere else later; the branch stays where it is.
	Provider string `json:"provider,omitempty"`
	Project  string `json:"project,omitempty"`
	// Reported: a warning that it cannot be deleted has been sent.
	Reported bool `json:"reported,omitempty"`
}

// ours reports whether the operator has to delete the branch.
func (b branch) ours() bool { return b.Created || b.Intent }

// in reports whether the branch is in the given provider project.
func (b branch) in(provider, project string) bool {
	return b.Provider == provider && b.Project == project
}

// same reports whether two records are of one branch.
func (b branch) same(other branch) bool {
	return b.Name == other.Name && b.Provider == other.Provider && b.Project == other.Project
}

// backoff asks less often the longer an environment has been waiting for
// something another system has to do. Short waits (the provider is busy)
// stay short.
func backoff(retry, waited time.Duration) time.Duration {
	switch {
	case retry < 30*time.Second:
		return retry
	case waited > time.Hour:
		return max(retry, 5*time.Minute)
	case waited > 10*time.Minute:
		return max(retry, 2*time.Minute)
	}
	return retry
}

func refs(cfg Config) []BindingRef {
	var out []BindingRef
	if cfg.BindingRef != nil {
		out = append(out, *cfg.BindingRef)
	}
	return append(out, cfg.Bindings...)
}

// Reconcile implements phase.Phase.
func (p Phase) Reconcile(ctx context.Context, req phase.Request) (phase.Result, error) {
	failed := func(format string, args ...any) (phase.Result, error) {
		return phase.Result{Failed: true, Message: fmt.Sprintf(format, args...)}, nil
	}
	var cfg Config
	if err := phase.DecodeConfig(req.Config, &cfg); err != nil {
		return failed("invalid configuration: %v", err)
	}
	bindings := refs(cfg)
	if len(bindings) == 0 {
		return failed("invalid configuration: name a DatabaseBinding in bindingRef")
	}
	var st state
	if err := phase.LoadState(ctx, req, stateName, &st); err != nil {
		return phase.Result{}, err
	}
	if st.Branches == nil {
		st.Branches = map[string]branch{}
	}

	result := phase.Result{Ready: true}
	secrets := map[string]string{}
	for _, ref := range bindings {
		if ref.Name == "" {
			return failed("invalid configuration: a binding has no name")
		}
		binding := &v1alpha1.DatabaseBinding{}
		// Always the Project's own namespace: a Project cannot name another's binding.
		err := req.Client.Get(ctx, client.ObjectKey{Namespace: req.Project.Namespace, Name: ref.Name}, binding)
		if apierrors.IsNotFound(err) {
			return phase.Result{Message: fmt.Sprintf("waiting for DatabaseBinding %q in namespace %q", ref.Name, req.Project.Namespace)}, nil
		}
		if err != nil {
			return phase.Result{}, err
		}
		secretName := binding.Spec.SecretName
		if secretName == "" {
			secretName = "database"
		}
		if other, taken := secrets[secretName]; taken {
			return failed("invalid configuration: DatabaseBindings %q and %q both write Secret %q; set spec.secretName on one of them", other, ref.Name, secretName)
		}
		secrets[secretName] = ref.Name
		// The Secret is written whole on every pass. A project secret of
		// the same name is too, by the operator itself: each would undo
		// the other.
		for _, shared := range req.Project.Spec.Secrets {
			if shared.Name == secretName && (phase.Receives(req.Environment, shared.Environments) ||
				phase.ReceivesByReference(req.Project, req.Environment, shared.Environments)) {
				return failed("invalid configuration: DatabaseBinding %q writes Secret %q, which is also the name of a project secret; "+
					"set spec.secretName of the binding, or give the project secret another name", ref.Name, secretName)
			}
		}

		if binding.Spec.APIURL != "" {
			if err := p.Guard.CheckURL("apiURL", binding.Spec.APIURL); err != nil {
				return failed("DatabaseBinding %q: %v", ref.Name, strings.TrimSuffix(err.Error(), " ("+netguard.ErrForbidden.Error()+")"))
			}
		}
		got, err := p.resolve(ctx, req, binding, &st)
		// What was created is written down before anything else can go wrong.
		if saveErr := phase.SaveState(ctx, req, st); saveErr != nil {
			return phase.Result{}, saveErr
		}
		var limited *dbprovider.RateLimitError
		var refused *dbprovider.HTTPError
		switch {
		case errors.As(err, &limited):
			return phase.Result{Message: fmt.Sprintf("database %q: %v", ref.Name, err), RequeueAfter: limited.RetryAfter}, nil
		case errors.As(err, &refused):
			return phase.Result{Message: fmt.Sprintf("database %q: the provider refused the request: %v", ref.Name, err), RequeueAfter: 2 * time.Minute}, nil
		case err != nil:
			var problem *problem
			if errors.As(err, &problem) {
				return phase.Result{Message: fmt.Sprintf("database %q: %s", ref.Name, problem.message), Failed: problem.failed, RequeueAfter: time.Minute}, nil
			}
			// A network error: say so and try again; nothing secret is in it.
			return phase.Result{Message: fmt.Sprintf("database %q: the provider could not be reached; trying again", ref.Name), RequeueAfter: 30 * time.Second}, nil
		}
		if !got.Ready {
			return phase.Result{Message: got.Message, RequeueAfter: backoff(got.RetryAfter, time.Since(req.Environment.CreationTimestamp.Time))}, nil
		}

		data := map[string][]byte{}
		for name, value := range got.Values {
			key := defaultKeys[name]
			if renamed, ok := binding.Spec.Keys[name]; ok {
				key = renamed
			}
			if key == "" {
				key = name // a copied Secret: its keys are kept as they are
			}
			if key == "-" {
				continue
			}
			data[ref.Prefix+key] = []byte(value)
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: secretName, Namespace: req.Namespace, Labels: phase.Labels(req.Environment, component),
				Annotations: map[string]string{AnnotationBinding: ref.Name, AnnotationBranch: got.BranchName},
			},
			Type: corev1.SecretTypeOpaque,
			Data: data,
		}
		if err := replaceSecret(ctx, req.Client, secret); err != nil {
			var theirs *notOurs
			if errors.As(err, &theirs) {
				return failed("database %q: Secret %q in namespace %q was not written by the operator's database phase and is left as it is. "+
					"Set spec.secretName of DatabaseBinding %q to a name nothing else uses, or remove that Secret", ref.Name, secretName, req.Namespace, ref.Name)
			}
			return phase.Result{}, err
		}
		result.SecretEnvFrom = append(result.SecretEnvFrom, secretName)
	}
	return result, nil
}

// Settle implements phase.Settler: every service uses the branch it was
// given, so those the environment had before can go. One that cannot be
// deleted now is tried again later, at the latest when the environment is
// removed.
func (p Phase) Settle(ctx context.Context, req phase.Request) error {
	var st state
	if err := phase.LoadState(ctx, req, stateName, &st); err != nil {
		return err
	}
	for _, binding := range slices.Sorted(maps.Keys(st.Replaced)) {
		var kept []branch
		changed := false
		for _, old := range st.Replaced[binding] {
			note, wait, err := p.deleteBranch(ctx, req, binding, old)
			if err != nil {
				return err
			}
			if note != "" && !old.Reported {
				// It stays on record, so that the pull request is told
				// too when the environment goes.
				if p.Events != nil {
					p.Events.Event(req.Environment, corev1.EventTypeWarning, "DatabaseBranchLeft", note)
				}
				old.Reported, changed = true, true
			}
			if note != "" || wait != "" {
				kept = append(kept, old)
			}
		}
		if changed || len(kept) != len(st.Replaced[binding]) {
			st.Replaced[binding] = kept
			if err := phase.SaveState(ctx, req, st); err != nil {
				return err
			}
		}
	}
	return nil
}

// notOurs is the refusal to write over a Secret the phase did not write.
type notOurs struct{ name string }

func (e *notOurs) Error() string {
	return fmt.Sprintf("Secret %q was not written by the database phase", e.name)
}

// replaceSecret writes a Secret whole, so that keys that are no longer
// wanted go away. Only a Secret the phase wrote itself is written over: one
// a person made, or another part of the operator, is refused with notOurs.
func replaceSecret(ctx context.Context, c client.Client, secret *corev1.Secret) error {
	existing := &corev1.Secret{}
	err := c.Get(ctx, client.ObjectKeyFromObject(secret), existing)
	if apierrors.IsNotFound(err) {
		err = c.Create(ctx, secret)
		if apierrors.IsAlreadyExists(err) {
			return &notOurs{secret.Name} // made in between: looked at again next time
		}
		return err
	}
	if err != nil {
		return err
	}
	labels := existing.Labels
	if labels[v1alpha1.LabelManagedBy] != v1alpha1.ManagedByValue || labels[v1alpha1.LabelComponent] != component ||
		labels[v1alpha1.LabelEnvironment] != secret.Labels[v1alpha1.LabelEnvironment] {
		return &notOurs{secret.Name}
	}
	secret.ResourceVersion = existing.ResourceVersion
	return c.Update(ctx, secret)
}

// databaseOf returns what a binding says about an environment that lives on
// beside production, with the branch it uses filled in: the Neon branch
// called like the environment, or its Git branch, which is what a Supabase
// branch belongs to.
func databaseOf(spec v1alpha1.DatabaseBindingSpec, name, gitBranch string) v1alpha1.DatabaseEnvironment {
	entry := v1alpha1.DatabaseEnvironment{Name: name}
	for _, listed := range spec.Environments {
		if listed.Name == name {
			entry = listed
		}
	}
	if entry.Branch == "" {
		if entry.Branch = name; spec.Provider == v1alpha1.DatabaseSupabase {
			entry.Branch = gitBranch
		}
	}
	return entry
}

// ownerOf returns the environment that lives on whose database branch is
// called name, "" when there is none. No preview may use or delete it.
func ownerOf(project *v1alpha1.Project, spec v1alpha1.DatabaseBindingSpec, name string) string {
	for _, env := range project.Spec.Environments {
		if entry := databaseOf(spec, env.Name, env.Branch); entry.SecretRef == nil && entry.Branch == name {
			return env.Name
		}
	}
	return ""
}

// problem is something a person has to fix, in words fit to show.
type problem struct {
	message string
	failed  bool
}

func (p *problem) Error() string { return p.message }

func broken(format string, args ...any) error {
	return &problem{message: fmt.Sprintf(format, args...), failed: true}
}

func missing(format string, args ...any) error {
	return &problem{message: fmt.Sprintf(format, args...)}
}

// resolve finds the connection details of one binding for one environment.
func (p Phase) resolve(ctx context.Context, req phase.Request, binding *v1alpha1.DatabaseBinding, st *state) (dbprovider.Outcome, error) {
	spec, env := binding.Spec, req.Environment
	production, persistent := phase.IsProduction(env), env.Spec.Kind == v1alpha1.KindPersistent
	data := phase.DataFor(env)
	own := databaseOf(spec, env.Spec.Name, env.Spec.Branch)

	copySecret := func(ref *corev1.LocalObjectReference, field string) (dbprovider.Outcome, error) {
		if ref == nil || ref.Name == "" {
			return dbprovider.Outcome{}, broken("DatabaseBinding %q needs %s for the %s provider", binding.Name, field, spec.Provider)
		}
		source, err := phase.SecretData(ctx, req.Client, binding.Namespace, ref.Name)
		if err != nil {
			return dbprovider.Outcome{}, err
		}
		if source == nil {
			return dbprovider.Outcome{Message: fmt.Sprintf("waiting for Secret %q in namespace %q", ref.Name, binding.Namespace), RetryAfter: 30 * time.Second}, nil
		}
		values := map[string]string{}
		for key, value := range source {
			values[key] = string(value)
		}
		return dbprovider.Outcome{Ready: true, Values: values}, nil
	}

	token := func() (string, error) {
		ref := spec.CredentialsSecretRef
		if ref == nil || ref.Name == "" {
			return "", broken("DatabaseBinding %q needs credentialsSecretRef", binding.Name)
		}
		key := ref.Key
		if key == "" {
			key = "token"
		}
		source, err := phase.SecretData(ctx, req.Client, binding.Namespace, ref.Name)
		if err != nil {
			return "", err
		}
		if len(source[key]) == 0 {
			return "", missing("waiting for Secret %q in namespace %q to hold the provider's API token under the key %q", ref.Name, binding.Namespace, key)
		}
		return strings.TrimSpace(string(source[key])), nil
	}

	render := func(fallback string) (string, error) {
		text := spec.Previews.BranchTemplate
		if text == "" {
			text = fallback
		}
		name, err := phase.Render(text, data)
		if err != nil || name == "" {
			return "", broken("DatabaseBinding %q: previews.branchTemplate %q cannot be used: %v", binding.Name, text, err)
		}
		return name, nil
	}

	// where the binding's branches are: the provider and its project.
	provider, project := string(spec.Provider), ""
	switch {
	case spec.Provider == v1alpha1.DatabaseNeon && spec.Neon != nil:
		project = spec.Neon.ProjectID
	case spec.Provider == v1alpha1.DatabaseSupabase && spec.Supabase != nil:
		project = spec.Supabase.ProjectRef
	}
	if !production && !persistent {
		st.settle(binding.Name, provider, project)
	}

	// remember notes what became of the branch called name, if the operator
	// created it. A branch somebody else made is not noted: it is theirs.
	remember := func(name string, out dbprovider.Outcome) {
		if !out.Created && out.BranchName != name {
			return // found by its pull request: another branch, not the operator's
		}
		known := st.Branches[binding.Name]
		if known.Name != name || !known.ours() {
			if !out.Created {
				return
			}
			known = branch{Name: name, Provider: provider, Project: project}
		}
		if out.BranchID != "" {
			known.ID = out.BranchID
		}
		if out.Created || (known.Intent && out.BranchID != "") {
			// Created just now, or found after its creation was announced
			// and never confirmed.
			known.Created = true
		}
		st.replace(binding.Name, known)
	}
	// create asks the provider for the branch, after writing down, durably,
	// that the operator is about to. When it is certain that this did not
	// create it, that is taken back: a branch of that name that turns up
	// later is somebody else's. What an earlier attempt wrote down stays,
	// because what became of that one is not known.
	create := func(name string, resolve func() (dbprovider.Outcome, error)) (dbprovider.Outcome, error) {
		known := st.Branches[binding.Name]
		announced := known.Name != name || !known.ours()
		if announced {
			st.replace(binding.Name, branch{Name: name, Intent: true, Provider: provider, Project: project})
			if err := phase.SaveState(ctx, req, *st); err != nil {
				return dbprovider.Outcome{}, err
			}
		}
		out, err := resolve()
		if announced && !out.Created && !out.Unsure {
			delete(st.Branches, binding.Name)
		}
		remember(name, out)
		return out, err
	}

	// notProductions explains a preview whose branch is production's.
	notProductions := func(name string, err error) error {
		if !errors.Is(err, dbprovider.ErrProduction) {
			return err
		}
		return broken("the preview's branch would be %q, which is production's; a preview never uses production's database. "+
			"Set previews.branchTemplate of DatabaseBinding %q to a name that only previews have, such as %q", name, binding.Name, defaultNeonTemplate)
	}

	// anothers explains a preview whose branch is that of an environment
	// that lives on.
	anothers := func(name string) error {
		if owner := ownerOf(req.Project, spec, name); owner != "" {
			return broken("the preview's branch would be %q, which is the database of environment %q; a preview has a database of its own. "+
				"Set previews.branchTemplate of DatabaseBinding %q to a name that only previews have, such as %q", name, owner, binding.Name, defaultNeonTemplate)
		}
		return nil
	}
	// productions explains the same mistake for such an environment.
	productions := func(err error) error {
		if !errors.Is(err, dbprovider.ErrProduction) {
			return err
		}
		return broken("the branch of environment %q would be %q, which is production's. "+
			"Name another one under environments of DatabaseBinding %q", env.Spec.Name, own.Branch, binding.Name)
	}
	if persistent && (own.SecretRef != nil || spec.Provider == v1alpha1.DatabaseStatic) {
		return copySecret(own.SecretRef, fmt.Sprintf("a secretRef for %q under environments", env.Spec.Name))
	}

	switch spec.Provider {
	case v1alpha1.DatabaseStatic:
		if production {
			return copySecret(spec.Production.SecretRef, "production.secretRef")
		}
		return copySecret(spec.Previews.SecretRef, "previews.secretRef")

	case v1alpha1.DatabaseNeon:
		if spec.Neon == nil {
			return dbprovider.Outcome{}, broken("DatabaseBinding %q needs the neon block", binding.Name)
		}
		key, err := token()
		if err != nil {
			return dbprovider.Outcome{}, err
		}
		neon := dbprovider.NewNeon(dbprovider.NeonOptions{BaseURL: spec.APIURL, Token: key, HTTPClient: p.HTTPClient})
		request := dbprovider.NeonRequest{ProjectID: spec.Neon.ProjectID, Database: spec.Neon.Database, Role: spec.Neon.Role}
		if production {
			request.Branch, request.Pooled = spec.Production.Branch, spec.Production.Pooled == nil || *spec.Production.Pooled
			if request.Branch == "" {
				request.Branch = defaultNeonProduction
			}
			return neon.Resolve(ctx, request)
		}
		if persistent {
			if own.Branch == cmp.Or(spec.Production.Branch, defaultNeonProduction) {
				return dbprovider.Outcome{}, productions(dbprovider.ErrProduction)
			}
			// Preview: the provider's own default branch is refused as well.
			request.Branch, request.Preview, request.Pooled = own.Branch, true, spec.Production.Pooled == nil || *spec.Production.Pooled
			out, err := neon.Resolve(ctx, request)
			return out, productions(err)
		}
		if request.Branch, err = render(defaultNeonTemplate); err != nil {
			return dbprovider.Outcome{}, err
		}
		if spec.Previews.BranchTemplate == "" {
			// An environment that has its branch under the earlier default
			// name keeps it: a new name would be a new, empty database.
			earlier, err := phase.Render(earlierNeonTemplate, data)
			if err != nil {
				return dbprovider.Outcome{}, err
			}
			has, err := p.hasBranch(ctx, req, binding, st, earlier)
			if err != nil {
				return dbprovider.Outcome{}, err
			}
			if has {
				request.Branch = earlier
			}
		}
		if request.Branch == cmp.Or(spec.Production.Branch, defaultNeonProduction) {
			return dbprovider.Outcome{}, notProductions(request.Branch, dbprovider.ErrProduction)
		}
		if err := anothers(request.Branch); err != nil {
			return dbprovider.Outcome{}, err
		}
		st.takeBack(binding.Name, request.Branch, provider, project)
		request.Preview = true
		request.Pooled = spec.Previews.Pooled == nil || *spec.Previews.Pooled
		request.Parent = spec.Previews.Parent
		// Look first. Only a branch that was seen to be missing is created,
		// and only such a branch is ever deleted again.
		out, err := neon.Resolve(ctx, request)
		if err != nil || out.Ready || out.BranchID != "" || !spec.Previews.Create {
			remember(request.Branch, out)
			return out, notProductions(request.Branch, err)
		}
		request.Create = true
		out, err = create(request.Branch, func() (dbprovider.Outcome, error) { return neon.Resolve(ctx, request) })
		return out, notProductions(request.Branch, err)

	case v1alpha1.DatabaseSupabase:
		if spec.Supabase == nil {
			return dbprovider.Outcome{}, broken("DatabaseBinding %q needs the supabase block", binding.Name)
		}
		if production {
			return copySecret(spec.Production.SecretRef, "production.secretRef")
		}
		key, err := token()
		if err != nil {
			return dbprovider.Outcome{}, err
		}
		supabase := dbprovider.NewSupabase(dbprovider.SupabaseOptions{BaseURL: spec.APIURL, Token: key, HTTPClient: p.HTTPClient})
		request := dbprovider.SupabaseRequest{ProjectRef: spec.Supabase.ProjectRef, PullRequest: env.Spec.PullRequest,
			Production: req.Project.Spec.Production.Branch}
		if persistent {
			request.GitBranch = own.Branch
			out, err := supabase.Resolve(ctx, request)
			return out, productions(err)
		}
		if request.GitBranch, err = render(defaultSupabaseTemplate); err != nil {
			return dbprovider.Outcome{}, err
		}
		if env.Spec.Fork {
			// The name of a fork's Git branch is chosen by the fork's
			// author, and may be the name of a branch of the repository
			// itself. A fork's preview therefore never looks for, or
			// creates, a branch under that bare name: it would be handed
			// the database of whoever owns the name. Its branch is the one
			// Supabase made for its pull request, or one under a name that
			// says whose it is.
			request.Asked = request.GitBranch
			request.GitBranch = forkBranch(env.Spec.PullRequest, request.GitBranch)
		}
		if err := anothers(request.GitBranch); err != nil {
			return dbprovider.Outcome{}, err
		}
		st.takeBack(binding.Name, request.GitBranch, provider, project)
		out, err := supabase.Resolve(ctx, request)
		if err != nil || out.Ready || out.BranchID != "" || !spec.Previews.Create {
			remember(request.GitBranch, out)
			return out, notProductions(asked(request), err)
		}
		request.Create = true
		out, err = create(request.GitBranch, func() (dbprovider.Outcome, error) { return supabase.Resolve(ctx, request) })
		return out, notProductions(asked(request), err)
	}
	return dbprovider.Outcome{}, broken("DatabaseBinding %q: unknown provider %q", binding.Name, spec.Provider)
}

// asked is the Git branch the preview was opened from.
func asked(request dbprovider.SupabaseRequest) string {
	if request.Asked != "" {
		return request.Asked
	}
	return request.GitBranch
}

// forkBranch is the name of the Supabase branch of a fork's pull request.
func forkBranch(pullRequest int, name string) string {
	return fmt.Sprintf("fork/pr-%d/%s", pullRequest, name)
}

// hasBranch reports whether the environment already uses the branch called
// name for a binding: the operator has it on record, or the Secret the
// phase wrote for the binding says so.
func (p Phase) hasBranch(ctx context.Context, req phase.Request, binding *v1alpha1.DatabaseBinding, st *state, name string) (bool, error) {
	if st.Branches[binding.Name].Name == name {
		return true, nil
	}
	secretName := cmp.Or(binding.Spec.SecretName, "database")
	secret := &corev1.Secret{}
	err := req.Client.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: secretName}, secret)
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return secret.Labels[v1alpha1.LabelComponent] == component && secret.Annotations[AnnotationBinding] == binding.Name &&
		secret.Annotations[AnnotationBranch] == name, nil
}

// Finalize implements phase.Phase.
func (p Phase) Finalize(ctx context.Context, req phase.Request) (bool, error) {
	teardown, err := p.Teardown(ctx, req)
	return teardown.Done, err
}

// Teardown implements phase.Finalizer: it deletes the branches the operator
// created for the environment, and nothing else.
func (p Phase) Teardown(ctx context.Context, req phase.Request) (phase.Teardown, error) {
	var st state
	if err := phase.LoadState(ctx, req, stateName, &st); err != nil {
		return phase.Teardown{}, err
	}
	type left struct {
		binding string
		branch
	}
	var all []left
	for name, known := range st.Branches {
		if known.ours() {
			all = append(all, left{name, known})
		}
	}
	for name, replaced := range st.Replaced {
		for _, old := range replaced {
			all = append(all, left{name, old})
		}
	}
	slices.SortFunc(all, func(a, b left) int {
		return cmp.Or(cmp.Compare(a.binding, b.binding), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Project, b.Project))
	})
	var notes []string
	for _, known := range all {
		note, wait, err := p.deleteBranch(ctx, req, known.binding, known.branch)
		if err != nil {
			return phase.Teardown{}, err
		}
		if wait != "" {
			return phase.Teardown{Message: wait, RequeueAfter: 30 * time.Second}, nil
		}
		if note != "" {
			notes = append(notes, note)
		}
		if st.Branches[known.binding].same(known.branch) {
			delete(st.Branches, known.binding)
		}
		if replaced := st.Replaced[known.binding]; replaced != nil {
			st.Replaced[known.binding] = slices.DeleteFunc(replaced, func(b branch) bool { return b.same(known.branch) })
		}
		if err := phase.SaveState(ctx, req, st); err != nil {
			return phase.Teardown{}, client.IgnoreNotFound(err)
		}
	}
	// The Secrets the phase wrote go too: this also runs when the phase is
	// turned off for an environment that lives on.
	if err := req.Client.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace(req.Namespace),
		client.MatchingLabels(phase.Labels(req.Environment, component))); err != nil && !apierrors.IsNotFound(err) {
		return phase.Teardown{}, err
	}
	return phase.Teardown{Done: true, Notes: notes}, nil
}

// deleteBranch deletes one branch the operator created. note is set when
// it could not and the environment is deleted anyway; wait when it will be
// tried again.
func (p Phase) deleteBranch(ctx context.Context, req phase.Request, name string, known branch) (note, wait string, err error) {
	where := ""
	if known.Project != "" {
		where = fmt.Sprintf(" in %s project %q", known.Provider, known.Project)
	}
	left := func(why string) string {
		return fmt.Sprintf("Database branch %q%s, which the operator created for this environment, was not deleted: %s. Delete it by hand.", known.Name, where, why)
	}
	if req.Project == nil {
		return left("the Project is gone"), "", nil
	}
	binding := &v1alpha1.DatabaseBinding{}
	err = req.Client.Get(ctx, client.ObjectKey{Namespace: req.Project.Namespace, Name: name}, binding)
	if apierrors.IsNotFound(err) {
		return left(fmt.Sprintf("DatabaseBinding %q is gone", name)), "", nil
	}
	if err != nil {
		return "", "", err
	}
	spec := binding.Spec
	if spec.CredentialsSecretRef == nil {
		return left("the binding has no credentials"), "", nil
	}
	key := spec.CredentialsSecretRef.Key
	if key == "" {
		key = "token"
	}
	source, err := phase.SecretData(ctx, req.Client, binding.Namespace, spec.CredentialsSecretRef.Name)
	if err != nil {
		return "", "", err
	}
	token := strings.TrimSpace(string(source[key]))
	if token == "" {
		return left("the provider's API token is gone"), "", nil
	}
	if spec.APIURL != "" {
		if err := p.Guard.CheckURL("apiURL", spec.APIURL); err != nil {
			return left("the binding's apiURL is not allowed"), "", nil
		}
	}
	// The branch is deleted where it was created. The binding may name
	// another project by now; its token is tried there all the same. With
	// another provider there is nothing to try it on.
	if known.Provider != "" && known.Provider != string(spec.Provider) {
		return left(fmt.Sprintf("DatabaseBinding %q uses the %s provider now, and its token is not for %s", name, spec.Provider, known.Provider)), "", nil
	}
	neonProject, supabaseProject := "", ""
	if spec.Neon != nil {
		neonProject = spec.Neon.ProjectID
	}
	if spec.Supabase != nil {
		supabaseProject = spec.Supabase.ProjectRef
	}
	moved := false
	if known.Project != "" {
		moved = known.Project != cmp.Or(neonProject, supabaseProject)
		if spec.Provider == v1alpha1.DatabaseNeon {
			moved, neonProject = known.Project != neonProject, known.Project
		} else if spec.Provider == v1alpha1.DatabaseSupabase {
			moved, supabaseProject = known.Project != supabaseProject, known.Project
		}
	}
	// Neon branches are named after what the binding says, Supabase's after
	// the Git branch.
	production := cmp.Or(spec.Production.Branch, defaultNeonProduction)
	if spec.Provider == v1alpha1.DatabaseSupabase {
		production = cmp.Or(req.Project.Spec.Production.Branch, "main")
	}
	if known.Name == production && !moved {
		return left("it is production's branch now"), "", nil
	}
	if owner := ownerOf(req.Project, spec, known.Name); owner != "" && !moved {
		return left(fmt.Sprintf("it is the branch of environment %q now", owner)), "", nil
	}
	// A branch whose creation was announced but never confirmed has no id
	// on record: it is looked up by name. Not there means never created.
	switch {
	case spec.Provider == v1alpha1.DatabaseNeon && spec.Neon != nil:
		neon := dbprovider.NewNeon(dbprovider.NeonOptions{BaseURL: spec.APIURL, Token: token, HTTPClient: p.HTTPClient})
		if known.ID == "" || moved {
			// In a project the binding no longer names, "not found" could
			// mean that the token does not reach the project at all. The
			// branch is looked up first, so that the two can be told apart.
			var found string
			found, err = neon.FindBranchID(ctx, neonProject, known.Name)
			if moved && err != nil && !isBusy(err) {
				return left(fmt.Sprintf("the token of DatabaseBinding %q cannot read that project any more", name)), "", nil
			}
			if err == nil {
				known.ID = found
			}
		}
		if err == nil && known.ID != "" {
			err = neon.DeleteBranch(ctx, neonProject, known.ID)
		}
	case spec.Provider == v1alpha1.DatabaseSupabase && spec.Supabase != nil:
		supabase := dbprovider.NewSupabase(dbprovider.SupabaseOptions{BaseURL: spec.APIURL, Token: token, HTTPClient: p.HTTPClient})
		if known.ID == "" {
			// Not by pull request: that would find the branch Supabase's own
			// Git integration made.
			known.ID, err = supabase.FindBranchID(ctx, dbprovider.SupabaseRequest{ProjectRef: supabaseProject, GitBranch: known.Name})
		}
		if moved && err != nil && !isBusy(err) {
			return left(fmt.Sprintf("the token of DatabaseBinding %q cannot read that project any more", name)), "", nil
		}
		if err == nil && known.ID != "" {
			err = supabase.DeleteBranch(ctx, known.ID)
		}
	default:
		return "", "", nil
	}
	var refused *dbprovider.HTTPError
	switch {
	case err == nil:
		return "", "", nil
	case errors.As(err, &refused) && refused.Status == http.StatusNotFound && moved && spec.Provider == v1alpha1.DatabaseSupabase:
		// Deleted by its id alone, in a project the binding no longer
		// names: the token may simply not reach it.
		return left(fmt.Sprintf("the token of DatabaseBinding %q does not find it any more", name)), "", nil
	case errors.As(err, &refused) && refused.Status == http.StatusNotFound:
		return "", "", nil // already gone
	case errors.As(err, &refused) && refused.Status >= 400 && refused.Status < 500 && refused.Status != http.StatusTooManyRequests && refused.Status != http.StatusConflict && refused.Status != http.StatusLocked:
		return left(fmt.Sprintf("the provider refused (HTTP %d)", refused.Status)), "", nil
	}
	return "", fmt.Sprintf("deleting database branch %q: the provider is not ready for it yet; trying again", known.Name), nil
}

// isBusy reports an answer that is worth asking for again: the provider was
// not reached, is limiting requests, or failed on its side.
func isBusy(err error) bool {
	var limited *dbprovider.RateLimitError
	var refused *dbprovider.HTTPError
	switch {
	case errors.As(err, &limited):
		return true
	case errors.As(err, &refused):
		return refused.Status >= 500 || refused.Status == http.StatusTooManyRequests || refused.Status == http.StatusConflict || refused.Status == http.StatusLocked
	}
	return true
}

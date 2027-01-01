// Package stack reads, checks, templates and compares stack files.
package stack

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	yamlv3 "go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	kjson "sigs.k8s.io/json"
	"sigs.k8s.io/yaml"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

// Problem is one thing wrong with a stack file.
type Problem struct {
	// Line in the file, or 0 when unknown.
	Line int
	// Path of the offending field, e.g. "services[1].port". May be empty.
	Path    string
	Message string
}

func (p Problem) String() string {
	var b strings.Builder
	if p.Line > 0 {
		fmt.Fprintf(&b, "line %d: ", p.Line)
	}
	if p.Path != "" {
		b.WriteString(p.Path + ": ")
	}
	b.WriteString(p.Message)
	return b.String()
}

// Problems is the error returned for an unusable stack file.
type Problems []Problem

func (ps Problems) Error() string {
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = p.String()
	}
	return strings.Join(parts, "; ")
}

// file is the on-disk shape: a Stack with a version header.
type file struct {
	APIVersion     string `json:"apiVersion"`
	Kind           string `json:"kind"`
	v1alpha1.Stack `json:",inline"`
}

var (
	strictFieldError = regexp.MustCompile(`^(unknown|duplicate) field "(.+)"$`)
	yamlLineError    = regexp.MustCompile(`line (\d+): (.*)`)
	typeError        = regexp.MustCompile(`cannot unmarshal (\w+) into Go struct field \S*?([\w.]+) of type (\S+)`)
)

// MaxFileBytes is the largest stack file that is read. A stack file comes
// from a pull request, so its size is not left to its author.
const MaxFileBytes = 256 << 10

// MaxServices is the most services one stack may have.
const MaxServices = 100

// reservedNames are names the operator and its phases use for their own
// objects in an environment's namespace. A service takes the name of its
// Deployment, its Service and the Secret it reads its own values from, so
// it cannot have one of these.
var reservedNames = map[string]string{
	v1alpha1.BusinessSecretName: "the business's secret key",
	"connection-state":          "the connection phase",
	"connector":                 "the connection phase",
}

// maxCronName is how long the cluster lets the name of a CronJob be: it adds
// to it to name the Jobs.
const maxCronName = 52

// ImagePullPrefix begins the names of the copies of a project's registry logins.
const ImagePullPrefix = "image-pull-"

// ReferencePrefix, followed by a service's name, names the Secret in a
// preview that holds the values the service takes from the environment that
// previews refer to.
const ReferencePrefix = "reference-"

// reservedPrefixes are the beginnings of such names.
var reservedPrefixes = map[string]string{
	"connector-":    "the connection phase",
	"connection-":   "the connection phase",
	ImagePullPrefix: "the project's registry logins",
	ReferencePrefix: "the values previews take from their reference environment",
}

// ReservedName says whether a service may not be called name, and who uses
// that name.
func ReservedName(name string) (usedBy string, reserved bool) {
	if usedBy, reserved = reservedNames[name]; reserved {
		return usedBy, true
	}
	for prefix, usedBy := range reservedPrefixes {
		if strings.HasPrefix(name, prefix) {
			return usedBy, true
		}
	}
	return "", false
}

// Parse reads a stack file strictly: unknown or repeated fields, wrong types
// and invalid values are all errors, reported with the line they are on.
// Defaults are filled in. The returned error is a Problems.
func Parse(data []byte) (*v1alpha1.Stack, error) {
	if len(data) > MaxFileBytes {
		return nil, Problems{{Message: fmt.Sprintf("the stack file is too large: %d bytes, the limit is %d", len(data), MaxFileBytes)}}
	}
	var root yamlv3.Node
	if err := yamlv3.Unmarshal(data, &root); err != nil {
		return nil, Problems{yamlProblem(err)}
	}
	if len(root.Content) == 0 {
		return nil, Problems{{Message: "the stack file is empty"}}
	}
	doc := root.Content[0]

	jsonData, err := yaml.YAMLToJSONStrict(data)
	if err != nil {
		return nil, Problems{yamlProblem(err)}
	}
	var f file
	strict, err := kjson.UnmarshalStrict(jsonData, &f)
	if err != nil {
		p := Problem{Message: strings.TrimPrefix(err.Error(), "json: ")}
		if m := typeError.FindStringSubmatch(err.Error()); m != nil {
			path := m[2][strings.Index(m[2], "Stack.")+len("Stack."):]
			field := path[strings.LastIndex(path, ".")+1:]
			p = Problem{Path: path, Line: lineOfField(doc, field, m[1]), Message: fmt.Sprintf("expected %s, found a %s", m[3], m[1])}
		}
		return nil, Problems{p}
	}
	var problems Problems
	for _, e := range strict {
		p := Problem{Message: e.Error()}
		if m := strictFieldError.FindStringSubmatch(e.Error()); m != nil {
			p = Problem{Path: m[2], Line: lineOf(doc, m[2]), Message: m[1] + " field"}
		}
		problems = append(problems, p)
	}
	if f.APIVersion != v1alpha1.GroupVersion.String() {
		problems = append(problems, Problem{Path: "apiVersion", Line: lineOf(doc, "apiVersion"),
			Message: fmt.Sprintf("must be %q", v1alpha1.GroupVersion.String())})
	}
	if f.Kind != v1alpha1.StackKind {
		problems = append(problems, Problem{Path: "kind", Line: lineOf(doc, "kind"),
			Message: fmt.Sprintf("must be %q", v1alpha1.StackKind)})
	}
	s := &f.Stack
	Default(s)
	for _, p := range Validate(s) {
		p.Line = lineOf(doc, p.Path)
		problems = append(problems, p)
	}
	if len(problems) > 0 {
		return nil, problems
	}
	return s, nil
}

// Default fills in the values a stack file may leave out.
func Default(s *v1alpha1.Stack) {
	for i := range s.Services {
		svc := &s.Services[i]
		if svc.Type == "" {
			svc.Type = v1alpha1.ServiceWeb
		}
		if svc.Autoscaling != nil && svc.Autoscaling.TargetCPU == 0 {
			svc.Autoscaling.TargetCPU = 80
		}
	}
}

// Validate checks a defaulted stack, its environments blocks included, and returns everything wrong with it.
// Problems carry a Path but no Line.
func Validate(s *v1alpha1.Stack) Problems {
	var problems Problems
	add := func(path, format string, args ...any) {
		problems = append(problems, Problem{Path: path, Message: fmt.Sprintf(format, args...)})
	}
	if len(s.Services) == 0 {
		add("services", "at least one service is required")
	}
	if len(s.Services) > MaxServices {
		add("services", "a stack can have at most %d services; this one has %d", MaxServices, len(s.Services))
		return problems
	}
	seen := map[string]bool{}
	for i, svc := range s.Services {
		at := func(field string) string { return fmt.Sprintf("services[%d].%s", i, field) }
		if errs := validation.IsDNS1035Label(svc.Name); len(errs) > 0 {
			add(at("name"), "%q is not a valid service name: %s", svc.Name, errs[0])
		}
		if svc.Type == v1alpha1.ServiceCron && len(svc.Name) > maxCronName {
			add(at("name"), "%q is too long: the name of a cron service is at most %d characters", svc.Name, maxCronName)
		}
		if usedBy, reserved := ReservedName(svc.Name); reserved {
			add(at("name"), "%q cannot be a service name: the name is used by %s; pick another", svc.Name, usedBy)
		}
		if seen[svc.Name] {
			add(at("name"), "service %q is defined twice", svc.Name)
		}
		seen[svc.Name] = true
		if svc.Image == "" {
			add(at("image"), "an image is required")
		}
		if svc.Replicas != nil && *svc.Replicas < 0 {
			add(at("replicas"), "must not be negative")
		}
		switch svc.Type {
		case v1alpha1.ServiceWeb:
			if svc.Port < 1 || svc.Port > 65535 {
				add(at("port"), "a web service needs a port between 1 and 65535")
			}
		case v1alpha1.ServiceWorker, v1alpha1.ServiceCron:
			if svc.Port != 0 {
				add(at("port"), "only web services have a port")
			}
			if svc.Public {
				add(at("public"), "only web services can be public")
			}
			if svc.HealthPath != "" {
				add(at("healthPath"), "only web services have a health path")
			}
		default:
			add(at("type"), "%q is not one of web, worker, cron", svc.Type)
		}
		if svc.HealthPath != "" && !strings.HasPrefix(svc.HealthPath, "/") {
			add(at("healthPath"), "must start with /")
		}
		if svc.Type == v1alpha1.ServiceCron {
			if svc.Schedule == "" {
				add(at("schedule"), "a cron service needs a schedule")
			} else if err := checkSchedule(svc.Schedule); err != nil {
				add(at("schedule"), "%q is not a valid schedule: %v", svc.Schedule, err)
			}
			if svc.Replicas != nil {
				add(at("replicas"), "cron services do not have replicas")
			}
			if svc.Autoscaling != nil {
				add(at("autoscaling"), "cron services cannot autoscale")
			}
		} else if svc.Schedule != "" {
			add(at("schedule"), "only cron services have a schedule")
		}
		if a := svc.Autoscaling; a != nil {
			if a.Min < 1 || a.Max < a.Min {
				add(at("autoscaling"), "needs 1 <= min <= max")
			}
			if a.TargetCPU < 1 || a.TargetCPU > 100 {
				add(at("autoscaling.targetCPU"), "must be between 1 and 100")
			}
			if svc.Resources == nil || svc.Resources.Requests.Cpu().IsZero() {
				add(at("autoscaling"), "autoscaling on CPU needs resources.requests.cpu")
			}
		}
		if svc.Resources != nil {
			for _, problem := range checkResources(svc.Resources) {
				add(at("resources"), "%s", problem)
			}
		}
		for name := range svc.Env {
			if errs := validation.IsEnvVarName(name); len(errs) > 0 {
				add(at("env."+name), "not a valid environment variable name")
			}
		}
		named := map[string]bool{}
		for j, name := range svc.SecretEnv {
			if errs := validation.IsEnvVarName(name); len(errs) > 0 {
				add(fmt.Sprintf("services[%d].secretEnv[%d]", i, j), "%q is not a valid environment variable name", name)
			}
			if named[name] {
				add(fmt.Sprintf("services[%d].secretEnv[%d]", i, j), "%q is listed twice", name)
			}
			named[name] = true
			if _, both := svc.Env[name]; both {
				add(fmt.Sprintf("services[%d].secretEnv[%d]", i, j), "%q is also set in env", name)
			}
		}
		for j, pattern := range svc.WatchPaths {
			if err := checkWatchPath(pattern); err != nil {
				add(fmt.Sprintf("services[%d].watchPaths[%d]", i, j), "%v", err)
			}
		}
	}
	if len(problems) > 0 {
		return problems
	}
	// Structure is sound; make sure every template renders.
	rendered, err := Render(s, sampleData)
	if err != nil {
		return err.(Problems)
	}
	for i, svc := range rendered.Services {
		if svc.Image == "" || strings.ContainsAny(svc.Image, " \t\r\n") {
			add(fmt.Sprintf("services[%d].image", i), "once filled in, the image is %q: an image name is not empty and has no spaces in it", svc.Image)
		}
	}
	if len(problems) > 0 {
		return problems
	}
	return validateOverrides(s)
}

// checkResources finds what the cluster would refuse in a service's
// resources: a negative amount, a limit under its request, a name that is
// not a resource.
func checkResources(r *corev1.ResourceRequirements) []string {
	var problems []string
	if len(r.Claims) > 0 {
		problems = append(problems, "claims are not supported")
	}
	for kind, list := range map[string]corev1.ResourceList{"requests": r.Requests, "limits": r.Limits} {
		for _, name := range sortedNames(list) {
			quantity := list[corev1.ResourceName(name)]
			if errs := validation.IsQualifiedName(name); len(errs) > 0 || !strings.Contains(name, "/") && !standardResource(name) {
				problems = append(problems, fmt.Sprintf("%s: %q is not a resource name", kind, name))
			}
			if quantity.Sign() < 0 {
				problems = append(problems, fmt.Sprintf("%s.%s must not be negative", kind, name))
			}
		}
	}
	for _, name := range sortedNames(r.Limits) {
		limit := r.Limits[corev1.ResourceName(name)]
		if request, both := r.Requests[corev1.ResourceName(name)]; both && limit.Cmp(request) < 0 {
			problems = append(problems, fmt.Sprintf("limits.%s (%s) is less than requests.%s (%s)", name, limit.String(), name, request.String()))
		}
	}
	return problems
}

// standardResource reports whether a name without a domain is a resource of
// containers. Anything else a cluster offers has one: example.com/gpu.
func standardResource(name string) bool {
	switch corev1.ResourceName(name) {
	case corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage:
		return true
	}
	return strings.HasPrefix(name, corev1.ResourceHugePagesPrefix)
}

func sortedNames(list corev1.ResourceList) []string {
	names := make([]string, 0, len(list))
	for name := range list {
		names = append(names, string(name))
	}
	sort.Strings(names)
	return names
}

func yamlProblem(err error) Problem {
	msg := strings.TrimPrefix(err.Error(), "yaml: ")
	msg = strings.TrimPrefix(msg, "error converting YAML to JSON: yaml: ")
	if m := yamlLineError.FindStringSubmatch(msg); m != nil {
		line, _ := strconv.Atoi(m[1])
		return Problem{Line: line, Message: m[2]}
	}
	return Problem{Message: msg}
}

var pathStep = regexp.MustCompile(`([^.\[\]]+)|\[(\d+)\]`)

// lineOf finds the line of the field at path ("services[1].env.KEY"). When
// the path does not fully exist it returns the line of its deepest existing
// parent, so a missing field is reported where it should have been.
func lineOf(node *yamlv3.Node, path string) int {
	line := node.Line
	for _, step := range pathStep.FindAllStringSubmatch(path, -1) {
		var next *yamlv3.Node
		switch {
		case step[1] != "" && node.Kind == yamlv3.MappingNode:
			for i := 0; i+1 < len(node.Content); i += 2 {
				if node.Content[i].Value == step[1] {
					line, next = node.Content[i].Line, node.Content[i+1]
				}
			}
		case step[2] != "" && node.Kind == yamlv3.SequenceNode:
			if i, _ := strconv.Atoi(step[2]); i < len(node.Content) {
				next = node.Content[i]
				line = next.Line
			}
		}
		if next == nil {
			break
		}
		node = next
	}
	return line
}

// lineOfField finds the line of a key called name whose value is of the
// given JSON kind ("string", "number", "bool", "object", "array"): enough to
// point at a field whose value has the wrong type. It falls back to the
// first key with that name.
func lineOfField(node *yamlv3.Node, name, jsonKind string) int {
	first := 0
	var walk func(n *yamlv3.Node) int
	walk = func(n *yamlv3.Node) int {
		if n.Kind == yamlv3.MappingNode {
			for i := 0; i+1 < len(n.Content); i += 2 {
				if n.Content[i].Value != name {
					continue
				}
				if first == 0 {
					first = n.Content[i].Line
				}
				if jsonKindOf(n.Content[i+1]) == jsonKind {
					return n.Content[i].Line
				}
			}
		}
		for _, child := range n.Content {
			if line := walk(child); line > 0 {
				return line
			}
		}
		return 0
	}
	if line := walk(node); line > 0 {
		return line
	}
	return first
}

func jsonKindOf(n *yamlv3.Node) string {
	switch n.Kind {
	case yamlv3.MappingNode:
		return "object"
	case yamlv3.SequenceNode:
		return "array"
	}
	switch n.Tag {
	case "!!bool":
		return "bool"
	case "!!int", "!!float":
		return "number"
	}
	return "string"
}

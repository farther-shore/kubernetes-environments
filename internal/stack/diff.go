package stack

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

// ChangeType says what happens to a service.
type ChangeType string

const (
	Added   ChangeType = "added"
	Removed ChangeType = "removed"
	Changed ChangeType = "changed"
)

// Change is the difference of one service between two stacks.
type Change struct {
	Service string
	Type    ChangeType
	// Fields lists what differs, for a Changed service.
	Fields []FieldChange
}

// FieldChange is one differing field; From or To is empty when the field is
// absent on that side.
type FieldChange struct {
	Field string
	From  string
	To    string
}

// Diff says how to get from one stack to another, service by service, in
// name order. It compares the stacks as written (templates unfilled), so a
// commit placeholder in an image is not reported as a change.
func Diff(from, to *v1alpha1.Stack) []Change {
	old, next := byName(from), byName(to)
	names := map[string]bool{}
	for name := range old {
		names[name] = true
	}
	for name := range next {
		names[name] = true
	}
	var changes []Change
	for _, name := range sortedKeys(names) {
		a, inOld := old[name]
		b, inNew := next[name]
		switch {
		case !inOld:
			changes = append(changes, Change{Service: name, Type: Added})
		case !inNew:
			changes = append(changes, Change{Service: name, Type: Removed})
		default:
			if fields := diffService(a, b); len(fields) > 0 {
				changes = append(changes, Change{Service: name, Type: Changed, Fields: fields})
			}
		}
	}
	return changes
}

func diffService(a, b v1alpha1.Service) []FieldChange {
	var fields []FieldChange
	compare := func(name string, x, y any) {
		if !reflect.DeepEqual(x, y) {
			fields = append(fields, FieldChange{Field: name, From: show(x), To: show(y)})
		}
	}
	compare("type", a.Type, b.Type)
	compare("image", a.Image, b.Image)
	compare("command", a.Command, b.Command)
	compare("args", a.Args, b.Args)
	compare("port", a.Port, b.Port)
	compare("public", a.Public, b.Public)
	envNames := map[string]bool{}
	for name := range a.Env {
		envNames[name] = true
	}
	for name := range b.Env {
		envNames[name] = true
	}
	for _, name := range sortedKeys(envNames) {
		compare("env."+name, a.Env[name], b.Env[name])
	}
	compare("secretEnv", sorted(a.SecretEnv), sorted(b.SecretEnv))
	compare("replicas", a.Replicas, b.Replicas)
	if show(a.Resources) != show(b.Resources) { // quantities compare by value, not representation
		compare("resources", a.Resources, b.Resources)
	}
	compare("healthPath", a.HealthPath, b.HealthPath)
	compare("schedule", a.Schedule, b.Schedule)
	compare("autoscaling", a.Autoscaling, b.Autoscaling)
	compare("relaxedSecurity", a.RelaxedSecurity, b.RelaxedSecurity)
	return fields
}

// show renders a field value for people: empty for unset, plain for scalars,
// JSON for anything structured.
func show(v any) string {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() || rv.IsZero() {
		return ""
	}
	if rv.Kind() == reflect.Pointer {
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.String, reflect.Bool, reflect.Int32, reflect.Int:
		return fmt.Sprint(rv.Interface())
	}
	data, err := json.Marshal(rv.Interface())
	if err != nil {
		return fmt.Sprint(rv.Interface())
	}
	return string(data)
}

func byName(s *v1alpha1.Stack) map[string]v1alpha1.Service {
	m := map[string]v1alpha1.Service{}
	if s != nil {
		for _, svc := range s.Services {
			m[svc.Name] = svc
		}
	}
	return m
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

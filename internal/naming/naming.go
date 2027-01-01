// Package naming derives the names of environments and their namespaces.
package naming

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

// maxLength is the longest DNS label: an environment's name is also the name
// of the namespace it owns.
const maxLength = 63

// EnvironmentName returns the name of a project's environment, which is also
// the name of the namespace that environment owns:
//
//	<project>-production   or   <project>-pr-<n>
//
// PersistentName gives that of an environment the project lists itself.
// A project outside the operator's own namespace gets a short hash of its
// namespace after the project name, so two projects with the same name in
// different namespaces never share an environment. Names longer than a DNS
// label are cut and given a hash of the full name instead.
func EnvironmentName(operatorNamespace, projectNamespace, project string, kind v1alpha1.EnvironmentKind, pullRequest int) string {
	suffix := "-production"
	if kind == v1alpha1.KindPreview {
		suffix = fmt.Sprintf("-pr-%d", pullRequest)
	}
	return withSuffix(operatorNamespace, projectNamespace, project, suffix)
}

// PersistentName returns the name of an environment in the project's
// spec.environments: <project>-<name>. Such a name is a letter followed by
// letters and digits, so it is always the last part of the whole, and never
// that of a pull request.
func PersistentName(operatorNamespace, projectNamespace, project, name string) string {
	return withSuffix(operatorNamespace, projectNamespace, project, "-"+name)
}

func withSuffix(operatorNamespace, projectNamespace, project, suffix string) string {
	base := project
	if projectNamespace != operatorNamespace {
		base += "-" + shortHash(projectNamespace)
	}
	name := base + suffix
	if len(name) <= maxLength {
		return name
	}
	hash := "-" + shortHash(name)
	return name[:maxLength-len(hash)-len(suffix)] + hash + suffix
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:6]
}

package naming

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

func TestEnvironmentName(t *testing.T) {
	const op = "environments-system"
	if got := EnvironmentName(op, op, "shop", v1alpha1.KindProduction, 0); got != "shop-production" {
		t.Errorf("production = %q", got)
	}
	if got := EnvironmentName(op, op, "shop", v1alpha1.KindPreview, 42); got != "shop-pr-42" {
		t.Errorf("preview = %q", got)
	}
}

func TestSameProjectNameInTwoNamespacesDoesNotCollide(t *testing.T) {
	const op = "environments-system"
	a := EnvironmentName(op, "team-a", "shop", v1alpha1.KindPreview, 7)
	b := EnvironmentName(op, "team-b", "shop", v1alpha1.KindPreview, 7)
	inOp := EnvironmentName(op, op, "shop", v1alpha1.KindPreview, 7)
	if a == b || a == inOp || b == inOp {
		t.Fatalf("names collide: %q %q %q", a, b, inOp)
	}
	if !strings.HasPrefix(a, "shop-") || !strings.HasSuffix(a, "-pr-7") {
		t.Errorf("unexpected shape %q", a)
	}
}

func TestLongNamesAreTruncatedWithAHash(t *testing.T) {
	const op = "environments-system"
	long := strings.Repeat("a", 63)
	other := strings.Repeat("a", 62) + "b"
	for _, kind := range []v1alpha1.EnvironmentKind{v1alpha1.KindProduction, v1alpha1.KindPreview} {
		name := EnvironmentName(op, op, long, kind, 123456)
		if len(name) > 63 {
			t.Errorf("%s name is %d characters", kind, len(name))
		}
		if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
			t.Errorf("%q is not a DNS label: %v", name, errs)
		}
		if name == EnvironmentName(op, op, other, kind, 123456) {
			t.Errorf("two long project names produced the same %s name", kind)
		}
		if name != EnvironmentName(op, op, long, kind, 123456) {
			t.Errorf("name is not stable")
		}
	}
	if got := EnvironmentName(op, op, long, v1alpha1.KindPreview, 9); !strings.HasSuffix(got, "-pr-9") {
		t.Errorf("truncation lost the pull request suffix: %q", got)
	}
}

func TestPersistentName(t *testing.T) {
	const op = "environments-system"
	if got := PersistentName(op, op, "shop", "staging"); got != "shop-staging" {
		t.Errorf("name = %q", got)
	}
	if a, b := PersistentName(op, "team-a", "shop", "staging"), PersistentName(op, "team-b", "shop", "staging"); a == b {
		t.Errorf("two namespaces share %q", a)
	}
	long := PersistentName(op, op, strings.Repeat("a", 63), strings.Repeat("s", 20))
	if errs := validation.IsDNS1123Label(long); len(errs) > 0 || !strings.HasSuffix(long, strings.Repeat("s", 20)) {
		t.Errorf("%q: %v", long, errs)
	}
}

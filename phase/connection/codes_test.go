package connection

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/farther-shore/kubernetes-environments/test/fakeplatform"
)

// envelope is what the connector prints, without a terminal, when a rule
// command is refused: a JSON document over several lines.
func envelope(message string) string {
	return "{\n  \"schema_version\": 1,\n  \"ok\": false,\n  \"op\": \"tunnels.rules.add\",\n  \"error\": {\n    \"code\": \"INTERNAL_ERROR\",\n    \"message\": \"" +
		message + "\",\n    \"retryable\": false\n  }\n}\n"
}

// The codes the operator acts on are the platform's own. This reads the
// platform's list where the operator is built inside the platform's
// repository, and fails when the two differ.
func TestTheCodesAreThePlatformsOwn(t *testing.T) {
	source, err := os.ReadFile("../../../../packages/contracts/src/backend-connections.ts")
	if err != nil {
		t.Skipf("the platform's contract is not beside this module: %v", err)
	}
	block := regexp.MustCompile(`(?s)BACKEND_CONNECTION_ERROR_CODES = \[(.*?)\] as const`).FindSubmatch(source)
	if block == nil {
		t.Fatal("BACKEND_CONNECTION_ERROR_CODES was not found in the platform's contract")
	}
	var theirs []string
	for _, match := range regexp.MustCompile(`(?m)^\s*"([A-Z_]+)",?\s*$`).FindAllSubmatch(block[1], -1) {
		theirs = append(theirs, string(match[1]))
	}
	ours := slices.Clone(platformCodes)
	slices.Sort(ours)
	slices.Sort(theirs)
	if !slices.Equal(ours, theirs) {
		t.Errorf("the operator knows %v\nthe platform sends %v", ours, theirs)
	}
	// The fake platform answers with the same codes.
	for _, code := range []string{fakeplatform.CodeTargetUnknown, fakeplatform.CodeIdentityMismatch, fakeplatform.CodeRuleConflict,
		fakeplatform.CodeNetworkScopeMismatch, fakeplatform.CodeEnvironmentInactive, fakeplatform.CodeTargetRequired} {
		if !slices.Contains(theirs, code) {
			t.Errorf("the fake platform answers %s, which the platform never sends", code)
		}
	}
}

func TestARefusalIsReadFromTheConnectorsJSON(t *testing.T) {
	for message, want := range map[string]string{
		"Rule prepare refused (TARGET_UNKNOWN). Verify your secret key, backend, environment, and network capacity.": `waiting for environment "pr-1" to exist on Farther Shore`,
		"Rule prepare refused (ENVIRONMENT_INACTIVE).":                                                               `waiting for environment "pr-1" to be active`,
		"Rule prepare refused (NETWORK_NOT_READY).":                                                                  "waiting for the network to finish being set up",
		"Rule prepare refused (OUTCOME_UNCERTAIN).":                                                                  "cannot say yet (OUTCOME_UNCERTAIN)",
		// Stage 2026-12-31: an environment whose build had failed read as
		// "cannot say yet" for twenty minutes.
		`Rule prepare refused (ENVIRONMENT_NOT_BUILT). Environment \"pr-1\" has no contract yet: its first build is running.`:                                                             `waiting for Farther Shore to build environment "pr-1"`,
		`Rule prepare refused (ENVIRONMENT_BUILD_FAILED). BUILD_FAILED: Starting the build environment failed. Environment \"pr-1\" serves nothing until a build of its branch succeeds.`: `Farther Shore's build of environment "pr-1" failed: BUILD_FAILED: Starting the build environment failed.`,
		// A connector older than the code prints its own advice, not the reason.
		"Rule prepare refused (ENVIRONMENT_BUILD_FAILED). Verify your secret key, backend, environment, and network capacity.": "Farther Shore's build of environment \"pr-1\" failed; `farthershore environments list <business>` says why",
		"Rule prepare refused (RULE_CONFLICT).":          "already has a rule on Farther Shore",
		"Rule prepare refused (NETWORK_SCOPE_MISMATCH).": "the network is not there for this business",
		// Lower case: the check of the key, before the rule is looked at.
		"Rule prepare refused (capability_not_granted). Create a secret key with --operations gateway_verification,metering,health,tunnel.": "lacks the `tunnel` operation",
		"Rule prepare refused (invalid_token).": "does not accept the business's secret key",
		"Something nobody foresaw":              `the rule for backend "api" could not be added: Something nobody foresaw`,
	} {
		got := explainRuleFailure(envelope(message), "api", "pr-1")
		if !strings.Contains(got, want) {
			t.Errorf("%q is explained as %q, want it to contain %q", message, got, want)
		}
		if strings.Contains(got, "}") || strings.Contains(got, "INTERNAL_ERROR") {
			t.Errorf("%q is explained with a piece of the JSON: %q", message, got)
		}
	}
	if got := explainRemovalFailure(envelope("Rule removal refused (capability_not_granted).")); !strings.Contains(got, "lacks the `tunnel` operation") {
		t.Errorf("explainRemovalFailure = %q", got)
	}
	if got := lastLine("one\n  }\n}\n"); got != "one" {
		t.Errorf("lastLine = %q, want the last line that says something", got)
	}
}

// What a refused removal means. Only IDENTITY_MISMATCH leaves it open
// whether the rule is still there: the platform answers so for a rule that
// is gone and for one that is another key's.
func TestWhatARefusedRemovalMeans(t *testing.T) {
	for message, want := range map[string]removal{
		"Rule removal refused (IDENTITY_MISMATCH). Verify your secret key and rule ID.": removalUnsure,
		// The network is gone, or not this business's: looked into the same way.
		"Rule removal refused (NETWORK_SCOPE_MISMATCH).": removalUnsure,
		"Rule removal refused (capability_not_granted).": removalFailed,
		"Rule removal refused (invalid_token).":          removalFailed,
		"Rule removal refused (OUTCOME_UNCERTAIN).":      removalFailed,
		"": removalFailed,
	} {
		if got := ruleRemoval(envelope(message)); got != want {
			t.Errorf("ruleRemoval(%q) = %v, want %v", message, got, want)
		}
	}
	for message, want := range map[string]check{
		"Rule prepare refused (TARGET_UNKNOWN).":    checkAbsent,
		"Rule prepare refused (RULE_CONFLICT).":     checkForeign,
		"Rule prepare refused (OUTCOME_UNCERTAIN).": checkLater,
		// No contract yet: the platform looked at no rule, so nothing is
		// known about the one on record.
		"Rule prepare refused (ENVIRONMENT_NOT_BUILT).":    checkLater,
		"Rule prepare refused (ENVIRONMENT_BUILD_FAILED).": checkLater,
		"Rule prepare refused (IDENTITY_MISMATCH).":        checkFailed,
		"Rule prepare refused (invalid_token).":            checkFailed,
	} {
		if got := ruleCheck(envelope(message)); got != want {
			t.Errorf("ruleCheck(%q) = %v, want %v", message, got, want)
		}
	}
}

// An environment without a built contract is waited for, whatever the
// reason. Only a build still running ends without anybody doing anything.
func TestAnEnvironmentWithoutAContractIsWaitedFor(t *testing.T) {
	for message, passes := range map[string]bool{
		"Rule prepare refused (ENVIRONMENT_NOT_BUILT).":    true,
		"Rule prepare refused (ENVIRONMENT_BUILD_FAILED).": false,
		"Rule prepare refused (OUTCOME_UNCERTAIN).":        true,
	} {
		f := readFailure(envelope(message))
		if !f.transient() {
			t.Errorf("%q is not tried again as a transient failure", message)
		}
		if f.passes() != passes {
			t.Errorf("%q passes by itself = %v, want %v", message, f.passes(), passes)
		}
		if later := f.later(); strings.Contains(later, "could not be reached") {
			t.Errorf("%q is explained as an unreachable platform: %q", message, later)
		}
	}
	got := readFailure(envelope("Rule prepare refused (ENVIRONMENT_BUILD_FAILED). BUILD_FAILED: Starting the build environment failed.")).later()
	if want := "Farther Shore's build of the environment failed: BUILD_FAILED: Starting the build environment failed. Trying again"; got != want {
		t.Errorf("later = %q, want %q", got, want)
	}
}

func TestAnImagePullFailureSaysWhatToDo(t *testing.T) {
	message := explainImage(DefaultImage, "ErrImagePull")
	for _, want := range []string{DefaultImage, "copy the released image", "connection.image", "imagePullSecrets"} {
		if !strings.Contains(message, want) {
			t.Errorf("explainImage = %q, want it to name %q", message, want)
		}
	}
}

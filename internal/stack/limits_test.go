package stack

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const header = "apiVersion: environments.farthershore.com/v1alpha1\nkind: Stack\nservices:\n"

// A stack file comes from a pull request. Whatever it holds, reading it
// takes little time and little memory.
func TestStackFilesCannotExhaustTheOperator(t *testing.T) {
	cases := map[string]struct{ text, want string }{
		"printf width": {header + "  - name: w\n    image: img:1\n    port: 1\n    env:\n      A: '{{ printf \"%1000000000d\" 1 }}'\n",
			`the function "printf" cannot be used here`},
		"endless loop": {header + "  - name: w\n    image: '{{ range 1000000000000 }}{{ end }}img'\n    port: 1\n",
			"templates cannot loop"},
		"huge file": {header + "  - name: w\n    image: img:1\n    port: 1\n    env:\n      A: " + strings.Repeat("x", MaxFileBytes) + "\n",
			"the stack file is too large"},
		"too many services": {header + strings.Repeat("  - {name: w, image: img:1, port: 1}\n", MaxServices+1),
			"at most 100 services"},
	}
	// Many values, each under its own limit, that are too much together.
	var many strings.Builder
	many.WriteString(header + "  - name: w\n    image: img:1\n    port: 1\n    env:\n")
	for i := range 30 {
		fmt.Fprintf(&many, "      A%d: '%s'\n", i, strings.Repeat("{{.Commit}}", 300))
	}
	text := many.String()
	cases["large together"] = struct{ text, want string }{text, "too long once filled in"}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			_, err := Parse([]byte(tc.text))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v does not contain %q", err, tc.want)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("took %s", took)
			}
		})
	}
}

// What the cluster would refuse is found when the file is read, so that it
// is reported on the pull request.
func TestWhatTheClusterWouldRefuseIsFoundEarly(t *testing.T) {
	service := func(extra string) string {
		return header + "  - name: w\n    image: img:1\n    port: 1\n" + extra
	}
	cron := func(schedule string) string {
		return header + "  - name: job\n    type: cron\n    image: img:1\n    schedule: '" + schedule + "'\n"
	}
	cases := map[string]struct{ text, want string }{
		"duplicate secretEnv":  {service("    secretEnv: [KEY, OTHER, KEY]\n"), `services[0].secretEnv[2]: "KEY" is listed twice`},
		"limit under request":  {service("    resources: {requests: {memory: 2Gi}, limits: {memory: 1Gi}}\n"), "limits.memory (1Gi) is less than requests.memory (2Gi)"},
		"negative quantity":    {service("    resources: {requests: {cpu: -1}}\n"), "requests.cpu must not be negative"},
		"bad resource name":    {service("    resources: {requests: {'not a name': 1}}\n"), `"not a name" is not a resource name`},
		"misspelt resource":    {service("    resources: {limits: {memroy: 1Gi}}\n"), `limits: "memroy" is not a resource name`},
		"long cron name":       {strings.Replace(cron("0 3 * * *"), "job", strings.Repeat("j", 53), 1), "the name of a cron service is at most 52 characters"},
		"schedule: six fields": {cron("0 0 3 * * *"), "it has 6 fields"},
		"schedule: range":      {cron("61 3 * * *"), `minute "61": 61 is outside 0-59`},
		"schedule: word":       {cron("@sometimes"), "is not a valid schedule"},
		"schedule: step":       {cron("*/0 * * * *"), "is not a number above zero"},
		"schedule: time zone":  {cron("CRON_TZ=UTC 0 3 * * *"), "time zone"},
		"image with a space":   {header + "  - name: w\n    image: 'img :1'\n    port: 1\n", "has no spaces in it"},
		"reserved name":        {header + "  - name: farthershore-business\n    image: img:1\n    port: 1\n", `"farthershore-business" cannot be a service name: the name is used by the business's secret key`},
		"reserved prefix":      {header + "  - name: connector-api\n    image: img:1\n    port: 1\n", "the name is used by the connection phase"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.text))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v does not contain %q", err, tc.want)
			}
		})
	}
	for _, text := range []string{
		service("    resources: {limits: {cpu: 1, memory: 1Gi, ephemeral-storage: 1Gi, hugepages-2Mi: 2Mi, example.com/gpu: 1}}\n"),
		strings.Replace(cron("0 3 * * *"), "job", strings.Repeat("j", 52), 1),
	} {
		if _, err := Parse([]byte(text)); err != nil {
			t.Errorf("%s: %v", text, err)
		}
	}
	for _, schedule := range []string{"0 3 * * *", "*/5 * * * *", "0 0 1,15 * mon-fri", "@daily", "@every 1h30m", "0 9-17/2 * jan,jul ?"} {
		if _, err := Parse([]byte(cron(schedule))); err != nil {
			t.Errorf("schedule %q was refused: %v", schedule, err)
		}
	}
}

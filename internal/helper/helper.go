// Package helper is the small program the operator runs inside pods it
// starts for an environment: it copies itself into a pod, prepares a
// connector's state and hands it back. It is
// built as its own static binary (cmd/helper) so that it can be copied into
// any image and run there without a shell.
package helper

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

// TerminationLog is where a container leaves its last words; Kubernetes
// shows them in the pod's status, where the operator reads them.
const TerminationLog = "/dev/termination-log"

// maxMessage keeps what is written to the termination log under the 4096
// bytes Kubernetes keeps.
const maxMessage = 3500

// Main runs one helper command and returns the process exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: helper install|save|seed ...")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	var err error
	switch args[0] {
	case "install":
		err = install(args[1:])
	case "save":
		err = save(ctx, args[1:], stdout)
	case "seed":
		err = seed(args[1:])
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err == nil {
		return 0
	}
	var failed *failure
	if errors.As(err, &failed) {
		leaveMessage(failed.message)
		fmt.Fprintln(stderr, failed.message)
		return 1
	}
	message := Redact(err.Error(), nil)
	leaveMessage(message)
	fmt.Fprintln(stderr, message)
	return 1
}

// failure is an error whose message is already fit to show to people.
type failure struct{ message string }

func (f *failure) Error() string { return f.message }

// leaveMessage writes the container's last words. Failing to is not an error:
// outside a pod the file does not exist.
func leaveMessage(message string) {
	if len(message) > maxMessage {
		message = "…" + message[len(message)-maxMessage:]
	}
	_ = os.WriteFile(TerminationLog, []byte(message), 0o644)
}

// install copies this program into a directory other containers of the pod
// mount, so that it can run inside an image that does not have it.
func install(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: helper install <directory>")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	return copyFile(self, filepath.Join(args[0], "helper"), 0o755)
}

func copyFile(from, to string, mode os.FileMode) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// seed copies regular files of one directory into another, readable by
// this user only: the files named, or all of them. It turns a read-only
// mounted Secret into a state directory a program may write to.
func seed(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: helper seed <from> <to> [file ...]")
	}
	only := map[string]bool{}
	for _, name := range args[2:] {
		only[name] = true
	}
	entries, err := os.ReadDir(args[0])
	if err != nil {
		return err
	}
	// The destination is made here, private to this user, when it is a
	// folder inside a mounted volume that does not exist yet.
	if err := os.MkdirAll(args[1], 0o700); err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || (len(only) > 0 && !only[entry.Name()]) {
			continue // the bookkeeping entries of a mounted Secret, or not asked for
		}
		info, err := os.Stat(filepath.Join(args[0], entry.Name()))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := copyFile(filepath.Join(args[0], entry.Name()), filepath.Join(args[1], entry.Name()), 0o600); err != nil {
			return err
		}
	}
	return nil
}

var (
	// userinfo in a URL: scheme://user:password@host
	urlPassword = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^\s/@:]+:[^\s/@]+@`)
	// name = value pairs whose name says the value is a secret
	namedSecret = regexp.MustCompile(`(?i)([\w.-]*(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential)[\w.-]*"?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;]+)`)
	// long opaque strings that look like keys or tokens
	bearer = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{8,}`)
)

// Redact removes what obviously is a secret from text meant for people:
// the given values wherever they appear (as they are, base64-encoded, also
// inside a longer base64 text, and percent-encoded), passwords inside URLs,
// and values of settings whose name says they are secret. It is a safety
// net, not a guarantee: a value shorter than six characters, split over
// lines, compressed, hashed or encoded some other way gets through. Real
// secret values belong in Secrets, which are never printed.
func Redact(text string, values []string) string {
	// Longest first, so that a value which contains another is removed whole.
	forms := map[string]bool{}
	for _, value := range values {
		if len(value) < 6 {
			continue
		}
		// A tool that prints a secret often prints it encoded: base64 in
		// a header or a Kubernetes Secret, percent-encoded in a URL.
		forms[value] = true
		forms[url.QueryEscape(value)] = true
		forms[url.PathEscape(value)] = true
		for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			forms[encoding.EncodeToString([]byte(value))] = true
		}
		// Inside a longer base64 text (user:password, a JSON document)
		// the value shows up as one of three shifted encodings.
		for shift := 0; shift <= 2; shift++ {
			for _, encoding := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
				encoded := encoding.EncodeToString(append(make([]byte, shift), value...))
				// Drop the characters that depend on what comes before
				// and after the value.
				front := 0
				if shift > 0 {
					front = shift + 1
				}
				if len(encoded) >= front+2+8 {
					forms[encoded[front:len(encoded)-2]] = true
				}
			}
		}
	}
	ordered := make([]string, 0, len(forms))
	for form := range forms {
		if len(form) >= 6 {
			ordered = append(ordered, form)
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) > len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})
	for _, form := range ordered {
		text = strings.ReplaceAll(text, form, "[redacted]")
	}
	text = urlPassword.ReplaceAllString(text, "${1}[redacted]@")
	text = namedSecret.ReplaceAllString(text, "${1}[redacted]")
	return bearer.ReplaceAllString(text, "${1}[redacted]")
}

// RedactEnv names, comma separated, the environment variables whose values
// must never appear in what the helper reports.
const RedactEnv = "REDACT_ENV_NAMES"

// secretValues returns the values of the variables RedactEnv names.
func secretValues() []string {
	var values []string
	for _, name := range strings.Split(os.Getenv(RedactEnv), ",") {
		if value := os.Getenv(strings.TrimSpace(name)); value != "" {
			values = append(values, value)
		}
	}
	return values
}

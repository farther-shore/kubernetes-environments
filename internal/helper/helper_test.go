package helper

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRedactRemovesWhatLooksSecret(t *testing.T) {
	in := strings.Join([]string{
		"connecting to postgres://app:p4ssw0rd@db.internal:5432/app",
		`db_password = "hunter2"`,
		"API_KEY=abcdefghijkl",
		"Authorization: Bearer abc.def.ghi-123",
		"the value s3cr3t-value-from-env appeared",
		"region = eu-west-1",
	}, "\n")
	out := Redact(in, []string{"s3cr3t-value-from-env", "abc"})
	for _, secret := range []string{"p4ssw0rd", "hunter2", "abcdefghijkl", "abc.def.ghi-123", "s3cr3t-value-from-env"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q survived:\n%s", secret, out)
		}
	}
	for _, kept := range []string{"db.internal:5432/app", "region = eu-west-1", "db_password"} {
		if !strings.Contains(out, kept) {
			t.Errorf("%q should have been kept:\n%s", kept, out)
		}
	}
}

// A tool rarely prints a secret plainly. It prints it the way it sent it:
// base64 in a header or a Secret, percent-encoded in a URL.
func TestRedactRemovesEncodedSecrets(t *testing.T) {
	secret := "p@ss/word+with spaces&more"
	basic := base64.StdEncoding.EncodeToString([]byte("deploy:" + secret))
	document := base64.StdEncoding.EncodeToString([]byte(`{"a":1,"key":"` + secret + `","b":2}`))
	in := strings.Join([]string{
		"plain " + secret,
		"data: " + base64.StdEncoding.EncodeToString([]byte(secret)),
		"url-safe " + base64.RawURLEncoding.EncodeToString([]byte(secret)),
		"GET https://example.test/?key=" + url.QueryEscape(secret),
		"path /v1/" + url.PathEscape(secret) + "/x",
		"Authorization: Basic " + basic,
		"body " + document,
	}, "\n")
	out := Redact(in, []string{secret})
	leaked := func(text string) bool {
		// Decode everything that decodes, and look for most of the secret.
		for _, field := range strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || r == '\n' || r == '=' || r == '/' || r == '?' }) {
			candidates := []string{field}
			if unescaped, err := url.QueryUnescape(field); err == nil {
				candidates = append(candidates, unescaped)
			}
			for _, encoding := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
				if decoded, err := encoding.DecodeString(strings.TrimRight(field, "=")); err == nil {
					candidates = append(candidates, string(decoded))
				}
			}
			for _, candidate := range candidates {
				if strings.Contains(candidate, secret[3:len(secret)-3]) {
					return true
				}
			}
		}
		return false
	}
	if !leaked(in) {
		t.Fatal("the check itself does not find the secret in the input")
	}
	if leaked(out) {
		t.Errorf("an encoded form of the secret survived:\n%s", out)
	}
	for _, encoded := range []string{basic, document} {
		if strings.Contains(out, encoded) {
			t.Errorf("a base64 text holding the secret survived whole:\n%s", out)
		}
	}
	if !strings.Contains(out, "https://example.test/") || !strings.Contains(out, "path /v1/") {
		t.Errorf("too much was removed:\n%s", out)
	}
}

func TestSaveWaitsForTheFileAndHandsOverTheDirectory(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "machine-key.pem"), []byte("key"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, ".hidden"), []byte("x"), 0o600)
	_ = os.Mkdir(filepath.Join(dir, "sub"), 0o700)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(dir, "credential-office.json"), []byte("{}"), 0o600)
	}()
	var saved map[string][]byte
	err := Save(context.Background(), dir, "credential-*.json", 5*time.Second, func(data map[string][]byte) error {
		saved = data
		return nil
	})
	if err != nil || len(saved) != 2 || string(saved["machine-key.pem"]) != "key" || string(saved["credential-office.json"]) != "{}" {
		t.Errorf("saved = %v, %v", saved, err)
	}
	err = Save(context.Background(), dir, "never-*.json", 300*time.Millisecond, func(map[string][]byte) error {
		t.Error("nothing to save")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "did not finish in time") {
		t.Errorf("a connector that never finishes: %v", err)
	}
}

func TestSeedCopiesOnlyTheFilesAskedFor(t *testing.T) {
	from, to := t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(from, "machine-key.pem"), []byte("key"), 0o444)
	_ = os.WriteFile(filepath.Join(from, "credential-office.json"), []byte("old"), 0o444)
	_ = os.WriteFile(filepath.Join(from, "..data"), []byte("x"), 0o444)
	var stdout, stderr bytes.Buffer
	if code := Main([]string{"seed", from, to, "machine-key.pem"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	entries, _ := os.ReadDir(to)
	if len(entries) != 1 || entries[0].Name() != "machine-key.pem" {
		t.Errorf("copied %v", entries)
	}
	info, _ := os.Stat(filepath.Join(to, "machine-key.pem"))
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want writable by its owner only", info.Mode().Perm())
	}
	if code := Main([]string{"nonsense"}, &stdout, &stderr); code == 0 {
		t.Error("an unknown command must fail")
	}
}

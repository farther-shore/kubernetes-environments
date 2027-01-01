package helper

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// save runs next to (or after) a connector that is setting itself up. It
// waits for the connector to write a file into the state directory the two
// share (its key, or its credential) and then saves that directory to a
// Secret, where it outlives the pod. It never prints the files.
func save(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("save", flag.ContinueOnError)
	dir := flags.String("state-dir", "", "the connector's state directory")
	pattern := flags.String("wait-for", "", "file name pattern that shows the connector is done")
	namespace := flags.String("namespace", "", "namespace of the Secret")
	secret := flags.String("secret", "", "Secret to save the state to")
	annotation := flags.String("annotate", "", "name=value to set on the Secret")
	timeout := flags.Duration("timeout", 4*time.Minute, "how long to wait")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *pattern == "" || *namespace == "" || *secret == "" {
		return errors.New("usage: helper save --state-dir d --wait-for pattern --namespace n --secret s")
	}
	writer, err := InClusterWriter()
	if err != nil {
		return err
	}
	annotations := map[string]string{}
	if name, value, ok := strings.Cut(*annotation, "="); ok {
		annotations[name] = value
	}
	return Save(ctx, *dir, *pattern, *timeout, func(data map[string][]byte) error {
		fmt.Fprintf(stdout, "saving the connector's state (%d files) to Secret %s\n", len(data), *secret)
		return writer.Replace(ctx, *namespace, *secret, data, annotations)
	})
}

// Save waits until a file matching pattern exists in dir and has stopped
// changing, then hands every regular file of dir to store.
func Save(ctx context.Context, dir, pattern string, timeout time.Duration, store func(map[string][]byte) error) error {
	deadline := time.Now().Add(timeout)
	for {
		matches, _ := filepath.Glob(filepath.Join(dir, pattern))
		if len(matches) > 0 {
			break
		}
		if time.Now().After(deadline) {
			return &failure{"the connector did not finish in time"}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	// One more moment, so that a file still being written is complete.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(500 * time.Millisecond):
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	data := map[string][]byte{}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		content, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return fmt.Errorf("reading the connector's state: %w", err)
		}
		data[entry.Name()] = content
	}
	return store(data)
}

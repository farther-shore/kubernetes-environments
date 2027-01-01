// Command fakeconnector is the test stand-in for the connector image. Like
// the real image, its arguments start at the subcommand.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/farther-shore/kubernetes-environments/test/fakeconnector"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	// What the real image presets.
	presets := map[string]string{"FS_TUNNEL_HEALTH_HOST": "0.0.0.0", "FS_TUNNEL_HEALTH_PORT": "8080", "FS_TUNNEL_STATE_DIR": "/var/lib/farthershore"}
	getenv := func(name string) string {
		if value := os.Getenv(name); value != "" {
			return value
		}
		return presets[name]
	}
	os.Exit(fakeconnector.Run(ctx, fakeconnector.Options{
		Args: os.Args[1:], Getenv: getenv, Stdout: os.Stdout, Stderr: os.Stderr,
	}))
}

// Command runner tests one snapshot inside a container started by Nomad.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/clock"
	"github.com/lspaya05/nomad-mcp/internal/runner"
	"github.com/lspaya05/nomad-mcp/internal/version"
)

// The job template in jobs/ sets these.
const (
	envHubURL  = "NOMAD_META_hub_url"
	envRunID   = "NOMAD_META_run_id"
	envDigest  = "NOMAD_META_digest"
	envSecrets = "NOMAD_SECRETS_DIR"
	envTimeout = "PANE_CLUSTER_TEST_TIMEOUT"

	tokenFile      = "nomad_hub.jwt" // the identity named "hub"
	defaultTimeout = 30 * time.Minute
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println("runner", version.Version)
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "runner:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config(os.Environ())
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runner.Run(ctx, cfg)
}

// config maps what Nomad puts in the environment to the runner's settings.
func config(environ []string) (runner.Config, error) {
	env := map[string]string{}
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	timeout := defaultTimeout
	if s := env[envTimeout]; s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			return runner.Config{}, fmt.Errorf("%s: %w", envTimeout, err)
		}
		timeout = d
	}
	return runner.Config{
		HubURL:    env[envHubURL],
		RunID:     env[envRunID],
		Digest:    env[envDigest],
		TokenFile: filepath.Join(env[envSecrets], tokenFile),
		Timeout:   timeout,
		Go:        "go",
		Env:       environ,
		Clock:     clock.System{},
	}, nil
}

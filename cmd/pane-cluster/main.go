// Command pane-cluster is the MCP bridge that runs inside a Pane. It also
// installs and updates itself.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lspaya05/nomad-mcp/internal/bridge"
	"github.com/lspaya05/nomad-mcp/internal/clock"
	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/install"
	"github.com/lspaya05/nomad-mcp/internal/join"
	"github.com/lspaya05/nomad-mcp/internal/secretfile"
	"github.com/lspaya05/nomad-mcp/internal/version"
)

const usage = `usage:
  pane-cluster bridge --hub URL --credential-file PATH
  pane-cluster prove --machine NAME --repo NAME --agent claude|codex --revision SHA --branch NAME [--out DIR]
  pane-cluster install --hub URL [--package DIR] [--schedule]
  pane-cluster update
  pane-cluster rollback
  pane-cluster uninstall
  pane-cluster join CODE
  pane-cluster doctor
  pane-cluster version
`

func main() {
	if code, launched := launch(os.Args[1:], os.Stderr); launched {
		os.Exit(code)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run returns the exit code. Stdout carries only what a command promises: for
// bridge that is MCP, so every diagnostic goes to stderr.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var cmd func(context.Context, []string, io.Writer) error
	if len(args) > 0 {
		switch args[0] {
		case "bridge":
			cmd = serve
		case "prove":
			cmd = prove
		case "install":
			cmd = installCmd
		case "update":
			cmd = manage("update", (*install.Env).Update)
		case "rollback":
			cmd = manage("rollback", (*install.Env).Rollback)
		case "uninstall":
			cmd = noArgs((*join.Client).Uninstall)
		case "join":
			cmd = joinCmd
		case "doctor":
			cmd = noArgs((*join.Client).Doctor)
		case "worker-setup":
			cmd = workerSetup
		case "worker-remove":
			cmd = noArgs((*join.Client).WorkerRemove)
		case "version":
			if len(args) == 1 {
				fmt.Fprintf(stdout, "pane-cluster %s %s/%s\n", version.Version, runtime.GOOS, runtime.GOARCH)
				return 0
			}
		}
	}
	if cmd == nil {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err := cmd(ctx, args[1:], stderr); err != nil {
		fmt.Fprintln(stderr, "pane-cluster:", err)
		return 1
	}
	return 0
}

func parse(f *flag.FlagSet, args []string, stderr io.Writer) error {
	f.SetOutput(stderr)
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return errors.New("unexpected argument " + f.Arg(0))
	}
	return nil
}

func serve(ctx context.Context, args []string, stderr io.Writer) error {
	f := flag.NewFlagSet("bridge", flag.ContinueOnError)
	hubURL := f.String("hub", "", "hub URL (https)")
	credential := f.String("credential-file", "", "file holding this client's token, readable only by you")
	if err := parse(f, args, stderr); err != nil {
		return err
	}
	scope, err := contract.ScopeFromEnv(os.LookupEnv)
	if err != nil {
		return err
	}
	// Keep an update from removing the version this bridge runs.
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	done, err := install.Hold(exe)
	if err != nil {
		return err
	}
	defer done()
	token, err := secretfile.ReadToken(*credential)
	if err != nil {
		return err
	}
	hub, err := bridge.NewHTTPClient(*hubURL, token, scope, nil)
	if err != nil {
		return err
	}
	root, err := bridge.WorktreeRoot(os.LookupEnv)
	if err != nil {
		return err
	}
	server := &bridge.Server{Hub: hub, Snapshots: bridge.NewSnapshotBuilder(root), Log: slog.New(slog.NewTextHandler(stderr, nil))}
	ctx, cancel := context.WithCancel(ctx)
	if sessionID, ok := scope.Lead(); ok {
		server.Spawn = spawner(ctx, hub, sessionID, root, server.Log)
		if server.Spawn != nil {
			defer server.Spawn.Wait()
		}
	}
	defer cancel() // before the wait above
	return server.MCP(ctx).Run(ctx, &mcp.StdioTransport{})
}

func prove(ctx context.Context, args []string, stderr io.Writer) error {
	cfg := bridge.ProveConfig{SessionID: os.Getenv(contract.EnvOrchestrationSessionID), Clock: clock.System{}, Log: stderr}
	f := flag.NewFlagSet("prove", flag.ContinueOnError)
	f.StringVar(&cfg.Machine, "machine", "", "machine name from `runpane workspace list`; if Pane saved it under another label, the label")
	f.StringVar(&cfg.Repo, "repo", "", "saved repository on that machine")
	f.StringVar(&cfg.Agent, "agent", "", "claude or codex")
	f.StringVar(&cfg.Revision, "revision", "", "full commit SHA")
	f.StringVar(&cfg.Branch, "branch", "", "branch that holds the commit")
	f.StringVar(&cfg.OutDir, "out", "prove-out", "directory for sanitized command output")
	if err := parse(f, args, stderr); err != nil {
		return err
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	cfg.StateDir = filepath.Join(config, "pane-cluster", "prove")
	var nonce [4]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	cfg.Nonce = hex.EncodeToString(nonce[:])
	runpane, err := bridge.FindRunpane(os.LookupEnv)
	if err != nil {
		return err
	}
	cfg.Runpane = runpane
	return bridge.Prove(ctx, cfg)
}

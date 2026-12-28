package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"

	"github.com/lspaya05/nomad-mcp/internal/join"
	"github.com/lspaya05/nomad-mcp/internal/system"
	"github.com/lspaya05/nomad-mcp/internal/version"
)

// joiner builds what join, doctor and uninstall work on.
func joiner(stderr io.Writer) (*join.Client, error) {
	env, err := environment(stderr)
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return &join.Client{
		Install: env, Version: version.Version, Self: self,
		M: &system.Machine{
			Arch: runtime.GOARCH, Run: system.Exec, LookPath: exec.LookPath,
			Confirm: system.Ask, Out: stderr, Wait: system.Sleep,
		},
	}, nil
}

func joinCmd(ctx context.Context, args []string, stderr io.Writer) error {
	if len(args) != 1 {
		return errors.New("use: pane-cluster join CODE")
	}
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		return errors.New("run join as your own user, not as root: it asks for sudo where it needs it")
	}
	c, err := joiner(stderr)
	if err != nil {
		return err
	}
	return c.Join(ctx, args[0])
}

// noArgs runs a command of the joiner that takes no arguments.
func noArgs(f func(*join.Client, context.Context) error) func(context.Context, []string, io.Writer) error {
	return func(ctx context.Context, args []string, stderr io.Writer) error {
		if len(args) != 0 {
			return errors.New("unexpected argument " + args[0])
		}
		c, err := joiner(stderr)
		if err != nil {
			return err
		}
		return f(c, ctx)
	}
}

// workerSetup is the part of join that runs as root.
func workerSetup(ctx context.Context, args []string, stderr io.Writer) error {
	openUmask()
	input, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
	if err != nil {
		return err
	}
	return noArgs(func(c *join.Client, ctx context.Context) error { return c.WorkerSetup(ctx, input) })(ctx, args, stderr)
}

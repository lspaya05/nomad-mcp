package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/hub"
	"github.com/lspaya05/nomad-mcp/internal/hubsetup"
	"github.com/lspaya05/nomad-mcp/internal/install"
	"github.com/lspaya05/nomad-mcp/internal/release"
	"github.com/lspaya05/nomad-mcp/internal/system"
	"github.com/lspaya05/nomad-mcp/internal/version"
)

// elevate runs this program again through sudo.
func elevate(ctx context.Context, args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "sudo", append([]string{exe}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// manage runs setup, invite, uninstall and doctor, which need root on a Linux
// machine.
func manage(ctx context.Context, verb string, args []string, stderr io.Writer) error {
	openUmask()
	f := flag.NewFlagSet(verb, flag.ContinueOnError)
	f.SetOutput(stderr)
	var yes, worker, deleteData bool
	switch verb {
	case "setup":
		f.BoolVar(&yes, "yes", false, "do not ask before changing anything")
	case "invite":
		f.BoolVar(&worker, "worker", false, "the computer will run tests")
	case "uninstall":
		f.BoolVar(&yes, "yes", false, "do not ask")
		f.BoolVar(&deleteData, "delete-data", false, "also delete the run history and certificates")
	}
	if err := f.Parse(args); err != nil || f.NArg() != 0 {
		return errUsage
	}
	if runtime.GOOS != "linux" {
		return errors.New(verb + " runs on the Linux machine that is the hub")
	}
	if os.Geteuid() != 0 {
		return elevate(ctx, append([]string{verb}, args...))
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	keys, err := release.CompiledKeys()
	if err != nil {
		return err
	}
	machine := &system.Machine{
		Arch: runtime.GOARCH, Run: system.Exec, LookPath: exec.LookPath,
		Confirm: system.Ask, Out: stderr, Wait: system.Sleep,
	}
	env := &install.Env{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Getenv: os.Getenv, Keys: keys, Releases: install.DefaultReleases, Out: stderr}
	setup := &hubsetup.Setup{
		M: machine, Person: os.Getenv("SUDO_USER"), Self: self, Version: version.Version, Now: time.Now,
		Release: func(ctx context.Context) (hubsetup.Release, error) {
			r, err := env.Fetch(ctx, version.Version)
			if err != nil {
				return nil, err
			}
			return r, nil
		},
		PortFree: func(addr string) bool {
			l, err := net.Listen("tcp", addr)
			if err != nil {
				return false
			}
			l.Close()
			return true
		},
	}
	switch verb {
	case "setup":
		return setup.Run(ctx, yes)
	case "invite":
		return setup.Invite(ctx, worker)
	case "uninstall":
		return setup.Uninstall(ctx, yes, deleteData)
	}
	return setup.Doctor(ctx)
}

// inviteStore records the invite that `invite` wrote to stdin. It runs as the
// hub's user, so that the database stays the hub's.
func inviteStore(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer) error {
	f := flag.NewFlagSet("invite-store", flag.ContinueOnError)
	dir, err := flags(f, args, stderr)
	if err != nil {
		return err
	}
	var v hub.Invite
	if err := json.NewDecoder(io.LimitReader(stdin, 64<<10)).Decode(&v); err != nil {
		return fmt.Errorf("read the invite: %w", err)
	}
	store, err := hub.OpenStore(ctx, dir)
	if err != nil {
		return err
	}
	defer store.Close()
	return store.AddInvite(ctx, v, time.Now())
}

// dbCopy writes a copy of the database for an upgrade, as the hub's user.
func dbCopy(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("db-copy", flag.ContinueOnError)
	dir, err := flags(f, args, stderr)
	if err != nil {
		return err
	}
	return hub.CopyDatabase(ctx, dir, stdout)
}

// certList prints the workers' certificates for `doctor`, as the hub's user.
func certList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("cert-list", flag.ContinueOnError)
	dir, err := flags(f, args, stderr)
	if err != nil {
		return err
	}
	store, err := hub.OpenStore(ctx, dir)
	if err != nil {
		return err
	}
	defer store.Close()
	certs, err := store.Certificates(ctx, time.Now())
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(certs)
}

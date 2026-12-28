package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/term"

	"github.com/lspaya05/nomad-mcp/internal/bridge"
	"github.com/lspaya05/nomad-mcp/internal/install"
	"github.com/lspaya05/nomad-mcp/internal/release"
)

// launch starts the installed version when this program is the launcher, and
// reports whether it did.
func launch(args []string, stderr io.Writer) (code int, launched bool) {
	exe, err := os.Executable()
	if err != nil {
		return 0, false
	}
	target, isLauncher, err := install.Target(exe)
	if !isLauncher {
		return 0, false
	}
	if err == nil {
		code, err = execute(target, args)
	}
	if err != nil {
		fmt.Fprintln(stderr, "pane-cluster:", err)
		return 1, true
	}
	return code, true
}

// runChild runs the target with this process's streams and returns its exit code.
// The child gets the console's Ctrl+C itself. tie binds the child to this
// process.
func runChild(target string, args []string, tie func(*os.Process) error) (int, error) {
	signal.Ignore(os.Interrupt)
	cmd := exec.Command(target, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	// The child runs either way; without the tie it ends when its stdin does.
	if err := tie(cmd.Process); err != nil {
		fmt.Fprintln(os.Stderr, "pane-cluster: the program may outlive this launcher:", err)
	}
	err := cmd.Wait()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}

func environment(stderr io.Writer) (*install.Env, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	keys, err := release.CompiledKeys()
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	root, _ := install.RootOf(exe)
	return &install.Env{
		RootDir: root,
		GOOS:    runtime.GOOS, GOARCH: runtime.GOARCH, Home: home,
		Getenv: os.Getenv, LookPath: exec.LookPath,
		Command: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		},
		NewHub: func(url, token string) (install.Hub, error) {
			return bridge.NewHTTPClient(url, token, "", nil)
		},
		Keys: keys, Releases: install.DefaultReleases, Out: stderr,
	}, nil
}

// readToken asks at a terminal without echo, and otherwise reads one line.
func readToken(stderr io.Writer) func() (string, error) {
	return func() (string, error) {
		if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
			fmt.Fprint(stderr, "Device token: ")
			data, err := term.ReadPassword(fd)
			fmt.Fprintln(stderr)
			return strings.TrimSpace(string(data)), err
		}
		line, err := bufio.NewReader(io.LimitReader(os.Stdin, 8192)).ReadString('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
		return strings.TrimSpace(line), err
	}
}

func installCmd(ctx context.Context, args []string, stderr io.Writer) error {
	f := flag.NewFlagSet("install", flag.ContinueOnError)
	hubURL := f.String("hub", "", "hub URL (https)")
	dir := f.String("package", "", "directory holding the release files (default: where this program is)")
	schedule := f.Bool("schedule", false, "also check for the pinned version hourly")
	if err := parse(f, args, stderr); err != nil {
		return err
	}
	if *hubURL == "" {
		return errors.New("set --hub")
	}
	env, err := environment(stderr)
	if err != nil {
		return err
	}
	if *dir == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		*dir = filepath.Dir(exe)
	}
	return env.Install(ctx, install.Options{Hub: *hubURL, Package: *dir, Schedule: *schedule, Token: readToken(stderr)})
}

// manage runs a command that takes no arguments.
func manage(name string, f func(*install.Env, context.Context) error) func(context.Context, []string, io.Writer) error {
	return func(ctx context.Context, args []string, stderr io.Writer) error {
		if err := parse(flag.NewFlagSet(name, flag.ContinueOnError), args, stderr); err != nil {
			return err
		}
		env, err := environment(stderr)
		if err != nil {
			return err
		}
		return f(env, ctx)
	}
}

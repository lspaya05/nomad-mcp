package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	// asBridge makes the test binary run as the real program.
	asBridge  = "PANE_CLUSTER_TEST_BRIDGE"
	asProgram = "PANE_CLUSTER_TEST_PROGRAM"
)

// With asProgram set the test binary stands in for pane-cluster: it launches as
// main does, and otherwise says which file it is.
func TestMain(m *testing.M) {
	if os.Getenv(asBridge) != "" {
		main()
	}
	if os.Getenv(asProgram) == "" {
		os.Exit(m.Run())
	}
	if code, launched := launch(os.Args[1:], os.Stderr); launched {
		os.Exit(code)
	}
	exe, _ := os.Executable()
	fmt.Println(filepath.Base(filepath.Dir(exe)), strings.Join(os.Args[1:], " "))
	os.Exit(3)
}

func TestLauncher(t *testing.T) {
	t.Parallel()
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	name := "pane-cluster"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	for _, dir := range []string{"bin", "versions/v1.0.0", "versions/v1.1.0"} {
		dir = filepath.Join(root, dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), self, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The same launcher follows the pointer, passing arguments and the exit code.
	for _, version := range []string{"v1.0.0", "v1.1.0"} {
		pointer := fmt.Sprintf(`{"current":%q}`, version)
		if err := os.WriteFile(filepath.Join(root, "bin", "pane-cluster.version"), []byte(pointer), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), filepath.Join(root, "bin", name), "bridge", "--hub", "x")
		cmd.Env = append(os.Environ(), asProgram+"=1")
		out, err := cmd.Output()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 3 || strings.TrimSpace(string(out)) != version+" bridge --hub x" {
			t.Errorf("%s: %q, %v", version, out, err)
		}
	}
}

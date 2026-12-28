package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/install"
	"github.com/lspaya05/nomad-mcp/internal/secretfile"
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
	// "wait" stays until killed, or until stdin ends.
	if len(os.Args) == 2 && os.Args[1] == "wait" {
		fmt.Println(os.Getpid())
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	exe, _ := os.Executable()
	fmt.Println(filepath.Base(filepath.Dir(exe)), strings.Join(os.Args[1:], " "))
	os.Exit(3)
}

// layout places the test binary as a launcher and as each version, as install
// does, and points the launcher at the first.
func layout(t *testing.T, versions ...string) (root string) {
	t.Helper()
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	root = t.TempDir()
	dirs := []string{"bin"}
	for _, v := range versions {
		dirs = append(dirs, "versions/"+v)
	}
	for _, dir := range dirs {
		dir = filepath.Join(root, dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, programName()), self, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	point(t, root, versions[0])
	return root
}

func point(t *testing.T, root, version string) {
	t.Helper()
	pointer := fmt.Sprintf(`{"current":%q}`, version)
	if err := os.WriteFile(filepath.Join(root, "bin", "pane-cluster.version"), []byte(pointer), 0o600); err != nil {
		t.Fatal(err)
	}
}

func programName() string {
	if runtime.GOOS == "windows" {
		return "pane-cluster.exe"
	}
	return "pane-cluster"
}

func TestLauncher(t *testing.T) {
	t.Parallel()
	root := layout(t, "v1.0.0", "v1.1.0")
	// The same launcher follows the pointer, passing arguments and the exit code.
	for _, version := range []string{"v1.0.0", "v1.1.0"} {
		point(t, root, version)
		cmd := exec.CommandContext(t.Context(), filepath.Join(root, "bin", programName()), "bridge", "--hub", "x")
		cmd.Env = append(os.Environ(), asProgram+"=1")
		out, err := cmd.Output()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 3 || strings.TrimSpace(string(out)) != version+" bridge --hub x" {
			t.Errorf("%s: %q, %v", version, out, err)
		}
	}
}

// The real bridge keeps its version on disk while it runs, so that no update or
// uninstall removes it.
func TestBridgeHoldsItsVersion(t *testing.T) {
	t.Parallel()
	root := layout(t, "v1.0.0")
	work, token := t.TempDir(), filepath.Join(t.TempDir(), "token")
	if err := secretfile.Write(token, []byte("t\n")); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(root, "versions", "v1.0.0", programName())
	// Nothing calls the hub before a tool is used.
	cmd := exec.CommandContext(t.Context(), program, "bridge", "--hub", "https://hub.invalid", "--credential-file", token)
	cmd.Env = append(os.Environ(), asBridge+"=1", "PANE_SESSION_ID=p", "PANE_WORKSPACE_PATH="+work)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(stdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	// An answer means serve is past everything it does before serving.
	if _, err := bufio.NewReader(stdout).ReadString('\n'); err != nil {
		t.Fatal(err)
	}

	env := &install.Env{GOOS: runtime.GOOS, RootDir: root, Home: t.TempDir(), Getenv: func(string) string { return "" }, Out: io.Discard}
	if err := env.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(program); err != nil {
		t.Errorf("a running bridge's version was removed: %v", err)
	}
	stdin.Close()
	_ = cmd.Wait()
	if err := env.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(program); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the version is left after the bridge ended: %v", err)
	}
}

package bridge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const fakeRunpane = "fake-runpane"

// TestMain lets the test binary stand in for runpane: it prints its arguments.
// It is reached through a link on Unix and through a .cmd shim on Windows, the
// way Pane ships runpane there.
func TestMain(m *testing.M) {
	args := os.Args[1:]
	named := filepath.Base(os.Args[0]) == fakeRunpane
	if !named && len(args) > 0 && args[0] == fakeRunpane {
		args, named = args[1:], true
	}
	if !named {
		os.Exit(m.Run())
	}
	out, _ := json.Marshal(map[string]any{"args": args, "path": os.Getenv("PATH")})
	fmt.Println(string(out))
	if slices.Contains(args, "fail") {
		fmt.Fprintln(os.Stderr, "boom")
		os.Exit(3)
	}
	os.Exit(0)
}

func fakeBin(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A space in the folder checks that the program's own path is quoted.
	dir := filepath.Join(t.TempDir(), "with space")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		bin := filepath.Join(dir, fakeRunpane)
		if err := os.Symlink(exe, bin); err != nil {
			t.Fatal(err)
		}
		return bin
	}
	bin := filepath.Join(dir, "runpane.cmd")
	shim := "@echo off\r\nsetlocal\r\n\"" + exe + "\" " + fakeRunpane + " %*\r\nexit /b %ERRORLEVEL%\r\n"
	if err := os.WriteFile(bin, []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestRunpaneArgumentsArrive(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"plain":      {"panes", "list", "--json"},
		"spaces":     {"--text", "two words  and more"},
		"operators":  {"a&b", "c|d", "<e>", "(f)", "g^h", "x & echo injected"},
		"quotes":     {"git -C 'C:\\a b' rev-parse 'HEAD^{commit}'"},
		"backslash":  {`C:\dir\`, `two\\`, "next"},
		"empty":      {"", "after"},
		"non-ASCII":  {"café"},
		"dash first": {"--", "-x"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, err := FindRunpane(func(string) (string, bool) { return fakeBin(t), true })
			if err != nil {
				t.Fatal(err)
			}
			out, err := r.Run(t.Context(), args...)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Args []string
				Path string
			}
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if !slices.Equal(got.Args, args) {
				t.Errorf("args = %q, want %q", got.Args, args)
			}
			if got.Path != os.Getenv("PATH") {
				t.Error("the environment did not pass through")
			}
		})
	}
}

func TestRunpaneFailureKeepsOutput(t *testing.T) {
	t.Parallel()
	out, err := (&Runpane{bin: fakeBin(t)}).Run(t.Context(), "fail")
	if err == nil || !strings.Contains(err.Error(), "boom") || !strings.Contains(string(out), `"fail"`) {
		t.Errorf("out = %s, err = %v", out, err)
	}
}

func TestBatchLine(t *testing.T) {
	t.Parallel()
	got, err := batchLine(`C:\cmd.exe`, `C:\a b\r.cmd`, []string{"x&y", `z\`})
	if want := `"C:\cmd.exe" /d /v:off /s /c ""C:\a b\r.cmd" "x&y" "z\\""`; err != nil || got != want {
		t.Errorf("line = %s, %v; want %s", got, err, want)
	}
	for _, bad := range []string{`say "hi"`, "%PATH%", "!x!", "a\nb", "a\rb", "a\x00b"} {
		if _, err := batchLine("cmd.exe", "r.cmd", []string{bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
		if _, err := batchLine("cmd.exe", bad, nil); err == nil {
			t.Errorf("script %q was accepted", bad)
		}
	}
}

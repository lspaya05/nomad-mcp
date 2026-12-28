package install

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// A tab on an older version must not make uninstall remove the version that the
// launcher starts, which is how the person runs uninstall again.
func TestUninstallWithATabOnAnOlderVersion(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	m.install("v1.0.0")
	b := m.startBridge()
	b.expect("running v1.0.0")
	m.pin("v1.1.0")
	m.update()
	if err := m.env.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := m.launched(); got != "v1.1.0" {
		t.Errorf("launched %s", got)
	}
	b.stop()
	if err := m.env.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.env.Root()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("root left: %v", err)
	}
}

// install runs again from the installed program, whose package is its own
// version folder.
func TestInstallAgainFromTheInstalledVersion(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	m.install("v1.0.0")
	o := Options{Hub: "https://other.example", Package: m.env.versionDir("v1.0.0"), Schedule: true,
		Token: func() (string, error) { return "", errors.New("asked again") }}
	if err := m.env.Install(t.Context(), o); err != nil {
		t.Fatalf("%v\n%s", err, m.out)
	}
	rec, err := m.env.readRecord()
	if err != nil || rec.Hub != o.Hub || !rec.Scheduled {
		t.Errorf("record %+v, %v", rec, err)
	}
	// It is still checked: a changed installed program is refused.
	program := filepath.Join(o.Package, m.env.exe())
	if err := os.Remove(program); err != nil {
		t.Fatal(err)
	}
	m.write(program, "changed")
	if err := m.env.Install(t.Context(), o); err == nil {
		t.Error("installed from a changed program")
	}
}

func TestHalfMadeSchedule(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		goos, fails string
	}{
		"linux, no user bus": {"linux", "systemctl"},
		"windows":            {"windows", "/Create"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, tc.goos)
			broken := true
			m.env.Command = func(ctx context.Context, program string, args ...string) ([]byte, error) {
				if broken && (program == tc.fails || slices.Contains(args, tc.fails)) {
					return nil, errors.New("Failed to connect to bus")
				}
				return m.command(ctx, program, args...)
			}
			o := m.options(makeRelease(t, "v1.0.0", tc.goos, nil))
			o.Schedule = true
			if err := m.env.Install(t.Context(), o); err == nil {
				t.Fatal("install did not report the failure")
			}
			units := []string{filepath.Join(m.env.unitDir(), service), filepath.Join(m.env.unitDir(), timer)}

			// Uninstall removes what was written.
			if err := m.env.Uninstall(t.Context()); err != nil {
				t.Fatalf("%v\n%s", err, m.out)
			}
			for _, unit := range units {
				if _, err := os.Stat(unit); err == nil {
					t.Errorf("%s left behind", unit)
				}
			}
			// A repeat after the failure finishes the schedule.
			if err := m.env.Install(t.Context(), o); err == nil {
				t.Fatal("still broken")
			}
			broken = false
			if err := m.env.Install(t.Context(), o); err != nil {
				t.Fatal(err)
			}
			if rec, err := m.env.readRecord(); err != nil || !rec.Scheduled {
				t.Errorf("record %+v, %v", rec, err)
			}
			if tc.goos == "windows" && !m.tasks[taskName] {
				t.Error("no task")
			}
		})
	}
}

func TestScheduleAgainAfterABusyUninstall(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	o := m.options(makeRelease(t, "v1.0.0", runtime.GOOS, nil))
	o.Schedule = true
	if err := m.env.Install(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	b := m.startBridge()
	b.expect("running v1.0.0")
	if err := m.env.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := len(m.commands)
	if err := m.env.Install(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	if len(m.commands) == before {
		t.Error("the schedule was not made again")
	}
	b.stop()
}

// Two commands never change the installation at once.
func TestUpdateWaitsForTheLock(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	m.install("v1.0.0")
	m.pin("v1.1.0")
	unlock, err := m.env.lock()
	if err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{})
	other := *m.env
	other.Out = writerFunc(func(p []byte) (int, error) {
		if strings.Contains(string(p), "waiting for another") {
			close(waiting)
		}
		return len(p), nil
	})
	done := make(chan error, 1)
	go func() { done <- other.Update(t.Context()) }()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("update did not wait for the lock: %v", err)
	}
	if got := m.launched(); got != "v1.0.0" {
		t.Errorf("changed to %s while locked", got)
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := m.launched(); got != "v1.1.0" {
		t.Errorf("launched %s", got)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A config that another program writes meanwhile is not overwritten.
func TestEditRefusesAChangedFile(t *testing.T) {
	t.Parallel()
	for name, during := range map[string]bool{"before apply": false, "during the backup": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config")
			if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			e, err := openEdit(path)
			if err != nil {
				t.Fatal(err)
			}
			e.after = []byte("ours")
			write := func() {
				if err := os.WriteFile(path, []byte("theirs"), 0o600); err != nil {
					t.Error(err)
				}
			}
			if during {
				e.backedUp = write
			} else {
				write()
			}
			if err := e.apply(); err == nil || !strings.Contains(err.Error(), "changed while") {
				t.Errorf("error %v", err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "theirs" {
				t.Errorf("content %q, %v", data, err)
			}
		})
	}
}

// Windows refuses a rename while another program has the file, which may write it
// and let go before the next attempt. That write must not be replaced.
func TestEveryRenameAttemptIsChecked(t *testing.T) {
	t.Parallel()
	busy, changed := errors.New("busy"), errors.New("changed")
	retry := func(op func() error) (err error) {
		for range 3 {
			if err = op(); !errors.Is(err, busy) {
				break
			}
		}
		return err
	}
	for name, tc := range map[string]struct {
		writes          bool  // the other program writes during the refused attempt
		checkErr        error // what the check says once it has
		renames, checks int
		want            error
	}{
		"written meanwhile":        {true, changed, 1, 2, changed},
		"only held":                {false, nil, 2, 2, nil},
		"check fails as busy does": {true, busy, 1, 2, busy},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			renames, checks, written := 0, 0, false
			err := renameChecked(retry, func() error {
				renames++
				if renames == 1 {
					written = tc.writes
					return busy
				}
				return nil
			}, func() error {
				checks++
				if written {
					return tc.checkErr
				}
				return nil
			})
			if !errors.Is(err, tc.want) || renames != tc.renames || checks != tc.checks {
				t.Errorf("error %v after %d renames and %d checks", err, renames, checks)
			}
		})
	}
}

func TestEditRefusesADanglingLink(t *testing.T) {
	t.Parallel()
	link := filepath.Join(t.TempDir(), "config")
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing", "config"), link); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if _, err := openEdit(link); err == nil {
		t.Error("accepted a link that leads nowhere")
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("the link changed: %v", err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDownloadRefusesARedirectToPlainHTTP(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	m.env.Releases = "https://releases.example"
	var asked []string
	m.env.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.String())
		status, header := http.StatusFound, http.Header{"Location": {"http://example.invalid/x"}}
		if r.URL.Scheme == "http" {
			status, header = http.StatusOK, http.Header{}
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})
	_, err := m.env.urlSource("v1.0.0")(t.Context(), "x")
	if err == nil || !strings.Contains(err.Error(), "https only") || len(asked) != 1 {
		t.Errorf("error %v, requests %v", err, asked)
	}
}

// Codex settings for one tool can sit anywhere in the file, and an editor can add
// a byte order mark. Neither may block a change or an uninstall.
func TestCodexLayouts(t *testing.T) {
	t.Parallel()
	const (
		other   = "[mcp_servers.pane]\ncommand = \"p\"\n\n"
		perTool = "[mcp_servers.cluster.tools.run]\napproval_mode = \"approve\"\n"
	)
	for name, arrange := range map[string]func(installed string) (changed, left string){
		"a subtable apart from ours": func(s string) (string, string) {
			return s + "\n[profiles.x]\nmodel = \"y\"\n\n" + perTool, "[profiles.x]"
		},
		"a byte order mark before our table": func(s string) (string, string) {
			return "\ufeff" + strings.TrimLeft(strings.TrimPrefix(s, other), "\n") + "\n" + other, "[mcp_servers.pane]"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, runtime.GOOS)
			m.write(m.env.codexConfig(), other)
			m.install("v1.0.0")
			changed, left := arrange(m.read(m.env.codexConfig()))
			m.write(m.env.codexConfig(), changed)

			o := m.options(makeRelease(t, "v1.0.0", runtime.GOOS, nil))
			o.Hub = "https://other.example"
			if err := m.env.Install(t.Context(), o); err != nil {
				t.Fatalf("%v\n%q", err, changed)
			}
			var doc map[string]any
			after := m.read(m.env.codexConfig())
			if _, err := toml.Decode(after, &doc); err != nil {
				t.Fatalf("%v\n%q", err, after)
			}
			entry := doc["mcp_servers"].(map[string]any)["cluster"].(map[string]any)
			if entry["args"].([]any)[2] != o.Hub || strings.Contains(changed, perTool) && entry["tools"] == nil {
				t.Errorf("entry %v", entry)
			}
			if err := m.env.Uninstall(t.Context()); err != nil {
				t.Fatal(err)
			}
			got := m.read(m.env.codexConfig())
			if strings.Contains(got, "cluster") || !strings.Contains(got, left) || !strings.Contains(got, "[mcp_servers.pane]\ncommand = \"p\"\n") {
				t.Errorf("after uninstall: %q", got)
			}
		})
	}
}

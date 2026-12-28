package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/release"
)

// A running bridge keeps its version, through updates that would otherwise
// remove it.
func TestUpdateWithARunningBridge(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	m.install("v1.0.0")
	old := m.startBridge()
	old.expect("running v1.0.0")

	for _, v := range []string{"v1.1.0", "v1.2.0"} {
		m.pin(v)
		m.update()
	}
	if got := m.launched(); got != "v1.2.0" {
		t.Errorf("new launches get %s", got)
	}
	if got := m.versions(); got != "v1.0.0 v1.1.0 v1.2.0" {
		t.Errorf("versions %q: the running one must stay", got)
	}
	if _, err := old.in.Write([]byte("ping\n")); err != nil {
		t.Fatal(err)
	}
	old.expect("still v1.0.0")
	old.stop()

	m.pin("v1.3.0")
	m.update()
	if got := m.versions(); got != "v1.2.0 v1.3.0" {
		t.Errorf("versions %q: only current and previous stay", got)
	}
	if got := m.hub.installed[len(m.hub.installed)-1]; got != "v1.3.0" {
		t.Errorf("the hub was told %q is installed", got)
	}
}

func TestUpdateRefuses(t *testing.T) {
	t.Parallel()
	const want = "v1.1.0"
	// serve publishes files under the pinned version and pins their manifest.
	serve := func(m *machine, p pack) {
		m.publish(want, p)
		m.hub.version, m.hub.digest = want, p.digest()
	}
	for name, tc := range map[string]struct {
		arrange func(t *testing.T, m *machine, p pack)
		err     string
	}{
		"manifest changed": {func(_ *testing.T, m *machine, p pack) {
			p[release.ManifestName] = append(p[release.ManifestName], ' ')
			serve(m, p)
		}, "signature is not valid"},
		"signature of another key": {func(_ *testing.T, m *machine, p pack) {
			_, other, _ := ed25519Key()
			p[release.SignatureName] = release.Sign(other, p[release.ManifestName])
			serve(m, p)
		}, "signature is not valid"},
		"program changed": {func(_ *testing.T, m *machine, p pack) {
			changed := append([]byte(nil), p[binaryName]...)
			changed[len(changed)/2] ^= 1
			p[binaryName] = changed
			serve(m, p)
		}, "does not match its SHA-256"},
		"program cut short": {func(_ *testing.T, m *machine, p pack) {
			p[binaryName] = p[binaryName][:1000]
			serve(m, p)
		}, "bytes long"},
		"program too long": {func(_ *testing.T, m *machine, p pack) {
			p[binaryName] = append(append([]byte(nil), p[binaryName]...), 0)
			serve(m, p)
		}, "bytes long"},
		"other platform only": {func(t *testing.T, m *machine, _ pack) {
			serve(m, makeRelease(t, want, "plan9", nil))
		}, "has no pane-cluster for"},
		"another version than the pin": {func(t *testing.T, m *machine, _ pack) {
			serve(m, makeRelease(t, "v1.2.0", runtime.GOOS, nil))
		}, "holds v1.2.0"},
		"program of another version": {func(t *testing.T, m *machine, _ pack) {
			other := program(t, "v1.2.0")
			p := makeRelease(t, want, runtime.GOOS, func(mf *release.Manifest) {
				mf.Files[0].Size, mf.Files[0].SHA256 = int64(len(other)), release.Digest(other)
			})
			p[binaryName] = other
			serve(m, p)
		}, "calls itself"},
		"pin digest differs": {func(_ *testing.T, m *machine, p pack) {
			serve(m, p)
			m.hub.digest = strings.Repeat("0", 64)
		}, "its digest differs"},
		"pin digest of the installed version differs": {func(_ *testing.T, m *machine, _ pack) {
			m.hub.version, m.hub.digest = "v1.0.0", strings.Repeat("0", 64)
		}, "digest differs from the installed"},
		"hub speaks a newer protocol": {func(_ *testing.T, m *machine, p pack) {
			serve(m, p)
			m.hub.min, m.hub.max = 3, 4
		}, "upgrade the hub first"},
		"unusable pinned version": {func(_ *testing.T, m *machine, p pack) {
			serve(m, p)
			m.hub.version = "../../x"
		}, "unusable pin"},
		"no release key": {func(_ *testing.T, m *machine, p pack) {
			serve(m, p)
			m.env.Keys = nil
		}, "no release public key"},
		"not published": {func(_ *testing.T, m *machine, p pack) {
			m.hub.version, m.hub.digest = want, p.digest()
		}, "HTTP 404"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, runtime.GOOS)
			m.install("v1.0.0")
			tc.arrange(t, m, makeRelease(t, want, runtime.GOOS, nil))
			before := m.tree()
			err := m.env.Update(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("error %v, want %q", err, tc.err)
			}
			if after := m.tree(); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Errorf("a refused update changed files:\n%v\n%v", before, after)
			}
		})
	}
}

// Plain HTTP is for loopback only, so a release can never arrive unencrypted
// from elsewhere.
func TestDownloadRefusesPlainHTTP(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	m.env.Releases = "http://releases.example"
	if _, err := m.env.urlSource("v1.0.0")(t.Context(), "x"); err == nil || !strings.Contains(err.Error(), "https only") {
		t.Errorf("error %v", err)
	}
}

const (
	homeEnv     = "PANE_CLUSTER_TEST_HOME"
	releasesEnv = "PANE_CLUSTER_TEST_RELEASES"
	keyEnv      = "PANE_CLUSTER_TEST_KEY"
	pinEnv      = "PANE_CLUSTER_TEST_PIN"
)

// crashingUpdate runs in a child process, which dies at one step of an update as
// if the machine had lost power: nothing is cleaned up.
func crashingUpdate() int {
	version, digest, _ := strings.Cut(os.Getenv(pinEnv), " ")
	keys, err := release.ParseKeys(os.Getenv(keyEnv))
	if err != nil {
		return 1
	}
	env := &Env{
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Home: os.Getenv(homeEnv),
		Getenv: func(string) string { return "" },
		Command: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			// The fake program must not see the variable that brought us here.
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Env = append(os.Environ(), crashEnv+"=")
			return cmd.CombinedOutput()
		},
		NewHub:   func(string, string) (Hub, error) { return &fakeHub{version: version, digest: digest}, nil },
		Keys:     keys,
		Releases: os.Getenv(releasesEnv),
		Out:      os.Stdout,
	}
	env.crash = func(step string) error {
		if step == os.Getenv(crashEnv) {
			os.Exit(crashCode)
		}
		return nil
	}
	if err := env.Update(context.Background()); err != nil {
		fmt.Println(err)
		return 1
	}
	return 0
}

func TestCrashAtEveryStep(t *testing.T) {
	t.Parallel()
	for step, switched := range map[string]bool{
		"staging":      false,
		"downloaded":   false,
		"smoke-tested": false,
		"renaming":     false,
		"staged":       false,
		"switched":     true,
	} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, runtime.GOOS)
			m.install("v1.0.0")
			m.pin("v1.1.0")

			// The child does not use the Env variables of this process, so XDG and
			// LOCALAPPDATA are unset there too.
			cmd := exec.CommandContext(t.Context(), os.Args[0])
			cmd.Env = append(os.Environ(), crashEnv+"="+step, homeEnv+"="+m.env.Home,
				releasesEnv+"="+m.env.Releases, keyEnv+"="+keyText(), pinEnv+"="+m.hub.version+" "+m.hub.digest)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != crashCode {
				t.Fatalf("the update did not crash at %s: %v\n%s", step, err, out)
			}

			want := "v1.0.0"
			if switched {
				want = "v1.1.0"
			}
			if got := m.launched(); got != want {
				t.Fatalf("after the crash new launches get %s, want %s", got, want)
			}
			// The next update finishes the job and clears what was left.
			m.update()
			if got := m.launched(); got != "v1.1.0" {
				t.Errorf("after the next update: %s", got)
			}
			if got := m.versions(); got != "v1.0.0 v1.1.0" {
				t.Errorf("versions %q", got)
			}
		})
	}
}

func TestTwoUpdatesAtOnce(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	m.install("v1.0.0")
	m.pin("v1.1.0")
	env := *m.env
	env.Out = &strings.Builder{}
	var wg sync.WaitGroup
	for _, e := range []*Env{m.env, &env} {
		wg.Go(func() {
			if err := e.Update(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if p := m.pointer(); p.Current != "v1.1.0" || p.Previous != "v1.0.0" {
		t.Errorf("pointer %+v", p)
	}
	if got := m.launched(); got != "v1.1.0" {
		t.Errorf("launched %s", got)
	}
}

func TestRollbackAndPins(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	m.install("v1.0.0")
	check := func(step, want string) {
		t.Helper()
		if got := m.launched(); got != want {
			t.Fatalf("%s: new launches get %s, want %s", step, got, want)
		}
	}
	if err := m.env.Rollback(t.Context()); err == nil || !strings.Contains(err.Error(), "no previous") {
		t.Errorf("rollback with one version: %v", err)
	}
	m.update()
	check("nothing pinned", "v1.0.0")

	m.pin("v1.1.0")
	m.update()
	check("update", "v1.1.0")
	if err := m.env.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	check("rollback", "v1.0.0")
	m.update()
	check("update holds after a rollback", "v1.0.0")

	m.pin("v1.2.0")
	m.update()
	check("a new pin moves on", "v1.2.0")

	// A downgrade happens when the pin says so, here to the kept version, which
	// needs no download.
	m.publish("v1.0.0", nil)
	m.hub.version, m.hub.digest = "v1.0.0", makeRelease(t, "v1.0.0", runtime.GOOS, nil).digest()
	m.update()
	check("pinned downgrade", "v1.0.0")

	// Rollback refuses a previous version that was changed on disk.
	program := filepath.Join(m.env.versionDir("v1.2.0"), m.env.exe())
	// Replaced, not rewritten: Linux can refuse to write a program it just ran.
	if err := os.Remove(program); err != nil {
		t.Fatal(err)
	}
	m.write(program, "broken")
	if err := m.env.Rollback(t.Context()); err == nil {
		t.Error("rolled back to a changed program")
	}
	check("after the refusal", "v1.0.0")
}

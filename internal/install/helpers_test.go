package install

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/release"
	"github.com/lspaya05/nomad-mcp/internal/secretfile"
)

// The test binary stands in for released programs: a "release" is a copy of it
// with its version appended, under the name pane-cluster.

const (
	trailer   = "\nfake-pane-cluster-version:"
	crashEnv  = "PANE_CLUSTER_TEST_CRASH"
	crashCode = 7
	token     = "test-token"
)

func TestMain(m *testing.M) {
	switch {
	case strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == release.Bridge:
		os.Exit(fakeProgram(os.Args[1:]))
	case os.Getenv(crashEnv) != "":
		os.Exit(crashingUpdate())
	}
	os.Exit(m.Run())
}

func fakeProgram(args []string) int {
	exe, err := os.Executable()
	if err != nil {
		return 1
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		return 1
	}
	version := string(data[bytes.LastIndex(data, []byte(trailer))+len(trailer):])
	switch {
	case len(args) == 1 && args[0] == "version":
		fmt.Printf("pane-cluster %s %s/%s\n", version, runtime.GOOS, runtime.GOARCH)
	case len(args) == 1 && args[0] == "bridge":
		// As the real bridge does: hold the version until the client closes stdin.
		done, err := Hold(exe)
		if err != nil {
			fmt.Println(err)
			return 1
		}
		defer done()
		fmt.Println("running", version)
		in := bufio.NewScanner(os.Stdin)
		for in.Scan() {
			fmt.Println("still", version)
		}
	default:
		return 2
	}
	return 0
}

var testPublic, testPrivate, _ = ed25519.GenerateKey(nil)

var programs sync.Map // version -> []byte

func program(t *testing.T, version string) []byte {
	t.Helper()
	load, _ := programs.LoadOrStore(version, sync.OnceValues(func() ([]byte, error) {
		data, err := os.ReadFile(os.Args[0])
		return append(data, (trailer + version)...), err
	}))
	data, err := load.(func() ([]byte, error))()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// pack is one release's files by name.
type pack map[string][]byte

const binaryName = "bridge-bin"

// makeRelease builds a signed release. change may alter the manifest before it
// is signed.
func makeRelease(t *testing.T, version, goos string, change func(*release.Manifest)) pack {
	t.Helper()
	data := program(t, version)
	m := release.Manifest{Version: version, Protocol: contract.Protocol, Files: []release.File{{
		Name: binaryName, Program: release.Bridge, OS: goos, Arch: runtime.GOARCH,
		Size: int64(len(data)), SHA256: release.Digest(data),
	}}}
	if change != nil {
		change(&m)
	}
	manifest, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return pack{
		release.ManifestName:  manifest,
		release.SignatureName: release.Sign(testPrivate, manifest),
		binaryName:            data,
	}
}

func (p pack) digest() string { return release.Digest(p[release.ManifestName]) }

func (p pack) dir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, data := range p {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

type fakeHub struct {
	mu        sync.Mutex
	version   string
	digest    string
	min, max  int
	installed []string
}

func (h *fakeHub) Pin(_ context.Context, installed string) (contract.PinResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.installed = append(h.installed, installed)
	out := contract.PinResponse{Version: h.version, ManifestDigest: h.digest,
		Protocol: contract.Protocol, MinProtocol: contract.MinProtocol}
	if h.max != 0 {
		out.MinProtocol, out.Protocol = h.min, h.max
	}
	return out, nil
}

// machine is a temporary home with a fake hub and release server.
type machine struct {
	t    *testing.T
	env  *Env
	hub  *fakeHub
	out  *bytes.Buffer
	vars map[string]string

	mu       sync.Mutex
	releases map[string]pack
	commands [][]string // system tools that were called
	tasks    map[string]bool
}

func newMachine(t *testing.T, goos string) *machine {
	t.Helper()
	m := &machine{t: t, hub: &fakeHub{}, out: &bytes.Buffer{}, vars: map[string]string{},
		releases: map[string]pack{}, tasks: map[string]bool{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		m.mu.Lock()
		data, ok := m.releases[version][name]
		m.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(data)
	}))
	t.Cleanup(server.Close)
	m.env = &Env{
		GOOS: goos, GOARCH: runtime.GOARCH, Home: t.TempDir(),
		Getenv:   func(k string) string { return m.vars[k] },
		LookPath: func(string) (string, error) { return "", fs.ErrNotExist },
		Command:  m.command,
		NewHub: func(_, got string) (Hub, error) {
			if got != token {
				return nil, errors.New("the hub rejected the credential")
			}
			return m.hub, nil
		},
		Keys:     release.Keys{testPublic},
		Releases: server.URL,
		Out:      m.out,
	}
	return m
}

// command runs the installed programs for real and only records system tools.
func (m *machine) command(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != "systemctl" && name != "schtasks" {
		if m.env.GOOS != runtime.GOOS {
			// A program for the other system cannot run here.
			data, err := os.ReadFile(name)
			if err != nil {
				return nil, err
			}
			version := string(data[bytes.LastIndex(data, []byte(trailer))+len(trailer):])
			return fmt.Appendf(nil, "pane-cluster %s %s/%s\n", version, m.env.GOOS, m.env.GOARCH), nil
		}
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commands = append(m.commands, append([]string{name}, args...))
	if name == "schtasks" {
		switch args[0] {
		case "/Query":
			if !m.tasks[args[2]] {
				return nil, errors.New("no such task")
			}
		case "/Create":
			m.tasks[args[2]] = true
		case "/Delete":
			delete(m.tasks, args[2])
		}
	}
	return nil, nil
}

// publish makes files downloadable as a version's release, or none with nil.
func (m *machine) publish(version string, p pack) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releases[version] = p
}

// pin publishes a release and pins it.
func (m *machine) pin(version string) {
	p := makeRelease(m.t, version, m.env.GOOS, nil)
	m.publish(version, p)
	m.hub.version, m.hub.digest = version, p.digest()
}

func (m *machine) options(p pack) Options {
	return Options{Hub: "https://hub.example", Package: p.dir(m.t), Token: func() (string, error) { return token, nil }}
}

func (m *machine) install(version string) {
	m.t.Helper()
	if err := m.env.Install(m.t.Context(), m.options(makeRelease(m.t, version, m.env.GOOS, nil))); err != nil {
		m.t.Fatalf("install: %v\n%s", err, m.out)
	}
}

func (m *machine) update() {
	m.t.Helper()
	if err := m.env.Update(m.t.Context()); err != nil {
		m.t.Fatalf("update: %v\n%s", err, m.out)
	}
}

func (m *machine) pointer() pointer {
	m.t.Helper()
	p, err := readPointer(filepath.Join(m.env.Root(), dirBin))
	if err != nil {
		m.t.Fatal(err)
	}
	return p
}

// versions lists what is under versions/, staging leftovers included.
func (m *machine) versions() string {
	m.t.Helper()
	entries, err := os.ReadDir(filepath.Join(m.env.Root(), dirVersions))
	if err != nil {
		m.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

// launched is the version that a new launch gets, checked by running it.
func (m *machine) launched() string {
	m.t.Helper()
	target, ok, err := Target(m.env.Launcher())
	if !ok || err != nil {
		m.t.Fatalf("launcher: %v %v", ok, err)
	}
	out, err := m.command(m.t.Context(), target, "version")
	if err != nil {
		m.t.Fatalf("%s: %v", target, err)
	}
	return strings.Fields(string(out))[1]
}

func (m *machine) write(path, content string) {
	m.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) read(path string) string {
	m.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		m.t.Fatal(err)
	}
	return string(data)
}

// tree is every file under the home folder with its content and time.
func (m *machine) tree() map[string]string {
	m.t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(m.env.Home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == updateLock || d.Name() == inUseName {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(m.env.Home, path)
		out[filepath.ToSlash(rel)] = info.ModTime().String() + " " + release.Digest(data)
		return err
	})
	if err != nil {
		m.t.Fatal(err)
	}
	return out
}

func keyText() string { return base64.StdEncoding.EncodeToString(testPublic) }

// bridge is a running fake bridge.
type bridge struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Scanner
	cmd *exec.Cmd
}

func (m *machine) startBridge() *bridge {
	m.t.Helper()
	target, _, err := Target(m.env.Launcher())
	if err != nil {
		m.t.Fatal(err)
	}
	cmd := exec.CommandContext(m.t.Context(), target, "bridge")
	in, err := cmd.StdinPipe()
	if err != nil {
		m.t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		m.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	b := &bridge{t: m.t, in: in, out: bufio.NewScanner(out), cmd: cmd}
	m.t.Cleanup(func() { b.in.Close(); _ = cmd.Wait() })
	return b
}

func (b *bridge) expect(line string) {
	b.t.Helper()
	if !b.out.Scan() || b.out.Text() != line {
		b.t.Fatalf("bridge said %q (%v), want %q", b.out.Text(), b.out.Err(), line)
	}
}

func (b *bridge) stop() {
	b.t.Helper()
	b.in.Close()
	if err := b.cmd.Wait(); err != nil {
		b.t.Fatal(err)
	}
}

func ed25519Key() (ed25519.PublicKey, ed25519.PrivateKey, error) { return ed25519.GenerateKey(nil) }

func writePrivate(path, content string) error { return secretfile.Write(path, []byte(content+"\n")) }

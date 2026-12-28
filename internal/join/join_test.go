package join

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/clock"
	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/hub"
	"github.com/lspaya05/nomad-mcp/internal/install"
	"github.com/lspaya05/nomad-mcp/internal/invite"
	"github.com/lspaya05/nomad-mcp/internal/release"
	"github.com/lspaya05/nomad-mcp/internal/system"
)

const (
	testVersion = "v1.0.0"
	hubHost     = "pi.example.ts.net"
)

var program = []byte("the signed bridge")

type pinned struct{ e *env }

func (p pinned) Pin(context.Context, string) (contract.PinResponse, error) {
	return contract.PinResponse{Protocol: contract.Protocol, MinProtocol: contract.MinProtocol, CertDays: p.e.certDays}, nil
}

// exe names a program as this system does.
func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type env struct {
	t      *testing.T
	client *Client
	store  *hub.Store
	home   string

	mu      sync.Mutex
	cmds    []system.Cmd
	fail    map[string]bool // command names that fail
	missing map[string]bool // programs not installed
	answer  bool            // to every question
	asked   []string
	out     bytes.Buffer
	// lose drops the hub's answer to the next join after the hub handled it.
	lose bool

	paths     []string // the Windows user Path, as the fake powershell keeps it
	scheduled bool     // the Windows task exists
	certDays  *int
}

func nomadZip(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	f, err := z.Create("nomad")
	if err == nil {
		_, err = f.Write([]byte("nomad program"))
	}
	if err = errors.Join(err, z.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, home: t.TempDir(), fail: map[string]bool{}, missing: map[string]bool{"nomad": true}}
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(program)
	asset := exe("pane-cluster_" + runtime.GOOS + "_amd64")
	manifest, err := release.Manifest{Version: testVersion, Protocol: contract.Protocol, Files: []release.File{
		{Name: asset, Program: release.Bridge, OS: runtime.GOOS, Arch: "amd64", Size: int64(len(program)), SHA256: hex.EncodeToString(sum[:])},
	}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"manifest.json": manifest, "manifest.json.sig": release.Sign(private, manifest), asset: program}
	releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(files[strings.TrimPrefix(r.URL.Path, "/"+testVersion+"/")])
	}))
	t.Cleanup(releases.Close)

	e.store, err = hub.OpenStore(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.store.Close() })
	handler := hub.New(e.store, hub.Policy{}, nil, clock.System{}, slog.New(slog.DiscardHandler)).Handler()
	archive := nomadZip(t)
	zipSum := sha256.Sum256(archive)

	root := t.TempDir()
	machine := &system.Machine{
		Root: root, Arch: "amd64", Out: &e.out, NomadSums: map[string]string{"amd64": hex.EncodeToString(zipSum[:])},
		Run: e.run,
		LookPath: func(name string) (string, error) {
			if e.missing[name] {
				return "", errors.New("not found")
			}
			return "/usr/bin/" + name, nil
		},
		Confirm: func(q string) (bool, error) { e.asked = append(e.asked, q); return e.answer, nil },
		Wait:    func(context.Context, time.Duration) error { return nil },
		Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "releases.hashicorp.com" {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(archive))}, nil
			}
			if r.URL.Host != hubHost+":8444" || r.URL.Scheme != "https" {
				return nil, errors.New("unexpected request to " + r.URL.String())
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if e.lose {
				e.lose = false
				return nil, errors.New("connection reset")
			}
			return w.Result(), nil
		}),
	}
	self := filepath.Join(t.TempDir(), exe("pane-cluster"))
	if err := os.WriteFile(self, program, 0o755); err != nil {
		t.Fatal(err)
	}
	e.client = &Client{M: machine, Version: testVersion, Self: self, Install: &install.Env{
		GOOS: runtime.GOOS, GOARCH: "amd64", Home: e.home,
		Getenv:   func(string) string { return "" },
		LookPath: func(name string) (string, error) { return "/usr/bin/" + name, nil },
		Command: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if slices.Equal(args, []string{"version"}) {
				return []byte("pane-cluster " + testVersion + " " + runtime.GOOS + "/amd64\n"), nil
			}
			if name == "schtasks" {
				switch {
				case args[0] == "/Create":
					e.scheduled = true
				case args[0] == "/Delete":
					e.scheduled = false
				case !e.scheduled:
					return nil, errors.New("no such task")
				}
			}
			return nil, nil
		},
		NewHub:   func(string, string) (install.Hub, error) { return pinned{e}, nil },
		Keys:     release.Keys{public},
		Releases: releases.URL, Out: &e.out,
	}}
	for path, content := range map[string]string{
		"/run/systemd/system/.keep":         "",
		"/sys/fs/cgroup/cgroup.controllers": "cpuset cpu io memory pids\n",
		"/proc/meminfo":                     "MemTotal:       32768000 kB\n",
	} {
		if err := machine.Write(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *env) run(_ context.Context, c system.Cmd) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cmds = append(e.cmds, c)
	if e.fail[c.Name] {
		return nil, errors.New("it failed")
	}
	switch {
	case c.Name == "powershell":
		var dir string
		for _, v := range c.Env {
			if rest, ok := strings.CutPrefix(v, "PANE_CLUSTER_BIN="); ok {
				dir = rest
			}
		}
		switch script := c.Args[len(c.Args)-1]; {
		case script == addScript:
			e.paths = append(e.paths, dir)
		case script == removeScript:
			e.paths = slices.DeleteFunc(e.paths, func(p string) bool { return p == dir })
		case slices.Contains(e.paths, dir):
			return []byte("there\r\n"), nil
		}
	case c.Name == "tailscale":
		return []byte(`{"BackendState":"Running","Self":{"DNSName":"box.example.ts.net.","TailscaleIPs":["100.64.0.9"]},"CertDomains":["box.example.ts.net"]}`), nil
	case c.Name == "systemctl" && c.Args[0] == "cat":
		return nil, errors.New("no such unit")
	}
	return nil, nil
}

func (e *env) ran(name string) []system.Cmd {
	var out []system.Cmd
	for _, c := range e.cmds {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

// invite does what `invite` on the Pi leaves on the hub.
func (e *env) invite(worker bool) (string, invite.Bundle) {
	e.t.Helper()
	code, err := invite.New(hubHost, worker)
	if err != nil {
		e.t.Fatal(err)
	}
	name := "c-" + code.ID()[:8]
	b := invite.Bundle{Client: name, Token: "token-" + name, Hub: "https://" + hubHost + ":8444"}
	if worker {
		b.Server, b.CA, b.Cert, b.Key = "100.64.0.1:4647", "CA PEM", certificate(e.t, time.Now().AddDate(1, 0, 0)), "KEY PEM"
	}
	var certExpires time.Time
	if worker {
		certExpires = time.Now().AddDate(1, 0, 0)
	}
	sealed, err := code.Seal(b)
	if err == nil {
		err = e.store.AddInvite(e.t.Context(), hub.Invite{Client: name, TokenHash: hub.TokenHash(b.Token), ID: code.ID(),
			Sealed: sealed, Expires: time.Now().Add(invite.TTL), CertExpires: certExpires}, time.Now())
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return code.String(), b
}

func (e *env) join(code string) error { return e.client.Join(e.t.Context(), code) }

func (e *env) token() string {
	data, _ := os.ReadFile(e.client.Install.TokenFile())
	return strings.TrimSpace(string(data))
}

func (e *env) link() string { return filepath.Join(e.home, ".local", "bin", "pane-cluster") }

// onUsersPath reports whether the person can type pane-cluster.
func (e *env) onUsersPath() bool {
	if runtime.GOOS == "windows" {
		return slices.Contains(e.paths, filepath.Dir(e.client.Install.Launcher()))
	}
	to, err := os.Readlink(e.link())
	return err == nil && to == e.client.Install.Launcher()
}

func certificate(t *testing.T, expires time.Time) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: expires.AddDate(-1, 0, 0), NotAfter: expires}
	der, err := x509.CreateCertificate(nil, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestJoinAsClientAndUninstall(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	code, b := e.invite(false)
	if err := e.join(code); err != nil {
		t.Fatal(err, e.out.String())
	}
	if e.token() != b.Token {
		t.Error("the token was not stored")
	}
	config, err := os.ReadFile(filepath.Join(e.home, ".claude.json"))
	if err != nil || !strings.Contains(string(config), `"cluster"`) || !strings.Contains(string(config), b.Hub) {
		t.Errorf("Claude Code was not registered: %s %v", config, err)
	}
	if !e.onUsersPath() {
		t.Error("pane-cluster is not on the PATH")
	}
	if _, err := os.Stat(e.client.pendingFile()); !os.IsNotExist(err) {
		t.Error("the pending bundle was left")
	}
	if len(e.ran("sudo")) != 0 {
		t.Error("a client needs no root")
	}
	if err := e.client.Doctor(t.Context()); err != nil {
		t.Errorf("doctor: %v\n%s", err, e.out.String())
	}

	if err := e.client.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if e.onUsersPath() || e.scheduled {
		t.Error("the PATH entry or the schedule was left")
	}
	for _, path := range []string{e.client.Install.TokenFile(), e.client.Install.Launcher(), e.client.stateFile()} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s was left", path)
		}
	}
}

// A tab keeps the programs, so it keeps the command that removes them too.
func TestUninstallWithATabOpen(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	code, _ := e.invite(false)
	if err := e.join(code); err != nil {
		t.Fatal(err)
	}
	done, err := install.Hold(filepath.Join(e.client.Install.Root(), "versions", testVersion, exe("pane-cluster")))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.client.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !e.onUsersPath() {
		t.Error("pane-cluster left the PATH while its programs stayed")
	}
	done()
	if err := e.client.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if e.onUsersPath() {
		t.Error("the PATH entry was left")
	}
}

// A second code on a joined machine replaces its credential.
func TestJoinAgainReplacesTheToken(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first, _ := e.invite(false)
	second, b := e.invite(false)
	if err := errors.Join(e.join(first), e.join(second)); err != nil {
		t.Fatal(err)
	}
	if e.token() != b.Token {
		t.Errorf("token is %q", e.token())
	}
}

func TestSpentAndWrongCodes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	code, _ := e.invite(false)
	if err := e.join(code); err != nil {
		t.Fatal(err)
	}
	other, _ := invite.New(hubHost, false)
	for name, c := range map[string]string{"used": code, "guessed": other.String()} {
		if err := e.join(c); contract.CodeOf(err) != contract.CodeInviteInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := e.join("nonsense"); err == nil {
		t.Error("nonsense was accepted")
	}
}

// Whatever can refuse does so before the code is spent.
func TestRefusalsLeaveTheCodeUnused(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		spoil func(*env) (undo func())
		says  string
	}{
		"Tailscale is down": {func(e *env) func() {
			e.fail["tailscale"] = true
			return func() { e.fail["tailscale"] = false }
		}, "tailscale"},
		"no release key": {func(e *env) func() {
			keys := e.client.Install.Keys
			e.client.Install.Keys = nil
			return func() { e.client.Install.Keys = keys }
		}, "no release public key"},
		"the program is not the signed one": {func(e *env) func() {
			os.WriteFile(e.client.Self, []byte("something else!!!"), 0o755)
			return func() { os.WriteFile(e.client.Self, program, 0o755) }
		}, "not the signed"},
		"a token set up by hand": {func(e *env) func() {
			path := e.client.Install.TokenFile()
			os.MkdirAll(filepath.Dir(path), 0o700)
			os.WriteFile(path, []byte("mine\n"), 0o600)
			return func() {
				if e.token() != "mine" {
					e.t.Error("the hand-made token changed")
				}
				os.Remove(path)
			}
		}, "did not store it"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			code, _ := e.invite(false)
			undo := c.spoil(e)
			if err := e.join(code); err == nil || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("got %v", err)
			}
			undo()
			if err := e.join(code); err != nil {
				t.Fatalf("the code was spent: %v", err)
			}
		})
	}
}

// A failure after the code was spent: the same line continues.
func TestSameLineContinuesAfterAFailure(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	config := filepath.Join(e.home, ".claude.json")
	if err := os.WriteFile(config, []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, b := e.invite(false)
	if err := e.join(code); err == nil || !strings.Contains(err.Error(), "run the same line again") {
		t.Fatalf("got %v", err)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := e.join(code); err != nil || e.token() != b.Token {
		t.Fatalf("rerun: %v", err)
	}
}

// The hub spends the code but its answer is lost: the person is told to invite
// again, and that works.
func TestLostAnswer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	code, _ := e.invite(false)
	e.lose = true
	err := e.join(code)
	if contract.CodeOf(err) != contract.CodeInviteInvalid || !strings.Contains(err.Error(), "run invite again") {
		t.Fatalf("got %v", err)
	}
	next, b := e.invite(false)
	if err := e.join(next); err != nil || e.token() != b.Token {
		t.Fatalf("after a new invite: %v", err)
	}
}

// A second code that cannot be installed leaves the machine as it was.
func TestFailedSecondJoinKeepsTheToken(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first, b := e.invite(false)
	if err := e.join(first); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.home, ".claude.json"), []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, _ := e.invite(false)
	if err := e.join(second); err == nil {
		t.Fatal("no error")
	}
	if e.token() != b.Token {
		t.Errorf("the token is %q", e.token())
	}
}

func TestDoctorWarnsAboutCertificates(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	code, _ := e.invite(false)
	if err := e.join(code); err != nil {
		t.Fatal(err)
	}
	days := 12
	e.certDays = &days
	if err := e.client.Doctor(t.Context()); err == nil || !strings.Contains(e.out.String(), "expires in 12 days") {
		t.Fatalf("doctor: %v\n%s", err, e.out.String())
	}
}

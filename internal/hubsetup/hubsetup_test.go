//go:build linux

package hubsetup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/hub"
	"github.com/lspaya05/nomad-mcp/internal/invite"
	"github.com/lspaya05/nomad-mcp/internal/system"
)

var testNow = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const (
	image     = "ghcr.io/x/runner@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	gossip    = "Z29zc2lwLWtleQ=="
	hubSecret = "hub-nomad-secret"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type release struct {
	image string
	bad   bool
}

func (r release) RunnerImage() string { return r.image }

func (r release) Check(string, string) error {
	if r.bad {
		return errors.New("this program is not the signed release")
	}
	return nil
}

func (r release) Package(_ context.Context, dir string) (string, error) {
	path := filepath.Join(dir, "pane-cluster_linux_arm64")
	return path, os.WriteFile(path, []byte("bridge"), 0o755)
}

// pi is a machine of fake programs with the state they would keep.
type pi struct {
	t     *testing.T
	setup *Setup
	out   bytes.Buffer

	cmds     []system.Cmd
	users    map[string]bool
	units    map[string]bool // enabled services
	pid      int             // of the running hub, 0 if it is stopped
	lastPID  int
	releases int // how often the release was fetched
	slow     int // commands that Nomad does not answer after a restart
	down     int
	nomadPEM []byte // the certificate Nomad's server was started with
	loaded   string // the hub's unit as systemd last read it
	ran      string // the unit the running hub was started with
	dies     string // "exits" or "loops": the hub does not stay up
	serve    map[string]string
	linger   bool
	boot     string // the management token Nomad was bootstrapped with
	https    bool
	missing  map[string]bool
	broken   string // a command line holding this fails once
	answers  []bool
	rel      release
	ports    map[string]bool // taken
	download []byte
	comments map[string]string // of the users
	certs    []hub.Cert        // the workers', as the hub lists them
}

func newPi(t *testing.T) *pi {
	t.Helper()
	p := &pi{t: t, users: map[string]bool{"sam": true}, units: map[string]bool{}, serve: map[string]string{"443": "http://127.0.0.1:3000"},
		comments: map[string]string{}, https: true, missing: map[string]bool{"nomad": true}, rel: release{image: image}, ports: map[string]bool{}}
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	f, err := z.Create("nomad")
	if err == nil {
		_, err = f.Write([]byte("nomad program"))
	}
	if err = errors.Join(err, z.Close()); err != nil {
		t.Fatal(err)
	}
	p.download = archive.Bytes()
	sum := sha256.Sum256(p.download)
	root := t.TempDir()
	machine := &system.Machine{
		Root: root, Arch: "arm64", Out: &p.out, NomadSums: map[string]string{"arm64": hex.EncodeToString(sum[:])},
		Run: p.run,
		LookPath: func(name string) (string, error) {
			if p.missing[name] {
				return "", errors.New("not found")
			}
			return "/usr/bin/" + name, nil
		},
		Confirm: func(string) (bool, error) {
			if len(p.answers) == 0 {
				return false, errors.New("asked more than expected")
			}
			a := p.answers[0]
			p.answers = p.answers[1:]
			return a, nil
		},
		Wait: func(_ context.Context, d time.Duration) error {
			switch {
			case d != hubSettle:
			case p.dies == "exits":
				p.pid = 0
			case p.dies == "loops" && p.pid != 0:
				p.pid = 0
				p.start("pane-cluster-hub")
			}
			return nil
		},
		Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(p.download))}, nil
		}),
	}
	self := filepath.Join(t.TempDir(), "self")
	if err := os.WriteFile(self, []byte("hub program"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"/run/systemd/system", "/tmp", "/etc/systemd/system", "/var/lib"} {
		if err := os.MkdirAll(machine.Path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p.setup = &Setup{
		M: machine, Person: "sam", Self: self, Version: "v1.0.0", Now: func() time.Time { return testNow },
		Release:  func(context.Context) (Release, error) { p.releases++; return p.rel, nil },
		PortFree: func(addr string) bool { return !p.ports[addr] },
	}
	return p
}

// certificate is valid for a year from now.
func certificate(t *testing.T, now time.Time, years int) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now, NotAfter: now.AddDate(years, 0, 0)}
	der, err := x509.CreateCertificate(nil, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func envValue(c system.Cmd, name string) string {
	for _, e := range c.Env {
		if v, ok := strings.CutPrefix(e, name+"="); ok {
			return v
		}
	}
	return ""
}

func (p *pi) run(_ context.Context, c system.Cmd) ([]byte, error) {
	p.cmds = append(p.cmds, c)
	line := c.Line()
	if p.broken != "" && strings.Contains(line, p.broken) {
		p.broken = ""
		return nil, errors.New("it failed")
	}
	args := c.Args
	switch filepath.Base(c.Name) {
	case "getent":
		if !p.users[args[1]] {
			return nil, errors.New("no such user")
		}
		return []byte(args[1] + ":x:1000:1000:" + p.comments[args[1]] + ":/home/" + args[1] + ":/bin/sh\n"), nil
	case "useradd":
		p.users[args[len(args)-1]] = true
		p.comments[args[len(args)-1]] = args[slices.Index(args, "--comment")+1]
	case "userdel":
		delete(p.users, args[0])
	case "tailscale":
		switch {
		case args[0] == "status":
			domains := `["pi.example.ts.net"]`
			if !p.https {
				domains = "null"
			}
			return []byte(`{"BackendState":"Running","Self":{"DNSName":"pi.example.ts.net.","TailscaleIPs":["fd7a::1","100.64.0.1"]},"CertDomains":` + domains + `}`), nil
		case args[1] == "status":
			tcp, web := map[string]any{}, map[string]any{}
			for port, to := range p.serve {
				tcp[port] = map[string]bool{"HTTPS": true}
				web["pi.example.ts.net:"+port] = map[string]any{"Handlers": map[string]any{"/": map[string]string{"Proxy": to}}}
			}
			return json.Marshal(map[string]any{"TCP": tcp, "Web": web})
		case args[len(args)-1] == "off":
			delete(p.serve, strings.TrimPrefix(args[1], "--https="))
		default:
			p.serve[strings.TrimPrefix(args[2], "--https=")] = args[3]
		}
	case "systemctl":
		if args[0] == "daemon-reload" {
			p.reload()
		}
		if slices.Contains(args, "nomad") && (args[0] == "restart" || slices.Contains(args, "--now") && !p.units["nomad"]) {
			p.nomadPEM, _ = p.setup.M.Read(nomadDir + "/tls/global-server-nomad.pem")
		}
		switch args[0] {
		case "cat":
			if !p.units[strings.TrimSuffix(args[1], ".service")] {
				return nil, errors.New("no such unit")
			}
		case "enable":
			p.units[args[len(args)-1]] = true
			if slices.Contains(args, "--now") {
				p.start(args[len(args)-1])
			}
		case "disable":
			delete(p.units, args[len(args)-1])
			p.stop(args[len(args)-1])
		case "start":
			p.start(args[1])
		case "stop":
			p.stop(args[1])
		case "restart":
			if args[1] == "nomad" {
				p.down = p.slow
			}
			p.stop(args[1])
			p.start(args[1])
		case "show":
			return []byte(strconv.Itoa(p.pid) + "\n"), nil
		case "is-active":
			if !p.units[args[1]] {
				return nil, errors.New("inactive")
			}
		}
	case "loginctl":
		switch args[0] {
		case "show-user":
			if p.linger {
				return []byte("Linger=yes\n"), nil
			}
			return []byte("Linger=no\n"), nil
		case "enable-linger":
			p.linger = true
		case "disable-linger":
			p.linger = false
		}
	case "nomad":
		return p.nomad(c)
	case "runuser":
		if i := slices.Index(args, "db-copy"); i >= 0 {
			// The hub's user runs it: root could lock the hub out of its database.
			if args[1] != serviceUsr {
				return nil, fmt.Errorf("copied as %s", args[1])
			}
			if dir, err := os.Stat(filepath.Dir(args[i-1])); err != nil || dir.Mode().Perm() != 0o755 {
				return nil, fmt.Errorf("another user cannot enter the program's folder: %v", err)
			}
			// Another user runs it, so it must be able to read the program.
			program, err := os.ReadFile(args[i-1])
			self, selfErr := os.ReadFile(p.setup.Self)
			if err != nil || selfErr != nil || string(program) != string(self) {
				return nil, fmt.Errorf("not this release's program: %v %v", err, selfErr)
			}
			var copied bytes.Buffer
			err = hub.CopyDatabase(p.t.Context(), args[len(args)-1], &copied)
			return copied.Bytes(), err
		}
		if slices.Contains(args, "cert-list") {
			return json.Marshal(p.certs)
		}
		if i := slices.Index(args, "invite-store"); i >= 0 {
			var v hub.Invite
			if err := json.Unmarshal(c.Stdin, &v); err != nil {
				return nil, err
			}
			store, err := hub.OpenStore(p.t.Context(), args[len(args)-1])
			if err != nil {
				return nil, err
			}
			defer store.Close()
			return nil, store.AddInvite(p.t.Context(), v, testNow)
		}
	}
	return nil, nil
}

// start is systemd starting the hub: nothing if it runs already, else whatever
// program is installed.
func (p *pi) start(unit string) {
	if unit != "pane-cluster-hub" || p.pid != 0 {
		return
	}
	p.lastPID++
	p.pid = p.lastPID
	p.ran = p.loaded
	program, err := p.setup.M.Read(hubBinary)
	if err == nil {
		err = p.setup.M.Write("/proc/"+strconv.Itoa(p.pid)+"/exe", program, 0o755)
	}
	if err != nil {
		p.t.Error(err)
	}
}

func (p *pi) reload() {
	data, _ := p.setup.M.Read(hubUnit)
	p.loaded = string(data)
}

func (p *pi) stop(unit string) {
	if unit == "pane-cluster-hub" {
		p.pid = 0
	}
}

// running is the program of the hub's process, or "".
func (p *pi) running() string {
	if p.pid == 0 {
		return ""
	}
	data, err := p.setup.M.Read("/proc/" + strconv.Itoa(p.pid) + "/exe")
	if err != nil {
		p.t.Error(err)
	}
	return string(data)
}

func (p *pi) reboot() {
	p.pid = 0
	p.reload()
	if p.units["pane-cluster-hub"] {
		p.start("pane-cluster-hub")
	}
}

func (p *pi) nomad(c system.Cmd) ([]byte, error) {
	write := func(files ...string) ([]byte, error) {
		for _, f := range files {
			path := filepath.Join(c.Dir, f)
			if _, err := os.Stat(path); err == nil {
				return nil, errors.New(f + " already exists")
			}
			content := []byte("key")
			if !strings.HasSuffix(f, "-key.pem") {
				years := 1
				if f == "nomad-agent-ca.pem" {
					years = 5
				}
				content = certificate(p.t, p.setup.Now(), years)
			}
			if err := os.WriteFile(path, content, 0o600); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	a := strings.Join(c.Args, " ")
	if p.down > 0 {
		p.down--
		return nil, errors.New("connection refused")
	}
	// What Nomad knows is in its data directory and goes with it.
	const state = nomadData + "/data/acl-state"
	if !p.setup.M.Exists(state) {
		p.boot = ""
	}
	switch {
	case a == "tls ca create":
		return write("nomad-agent-ca.pem", "nomad-agent-ca-key.pem")
	case strings.HasPrefix(a, "tls cert create -server"):
		return write("global-server-nomad.pem", "global-server-nomad-key.pem")
	case strings.HasPrefix(a, "tls cert create -cli "):
		return write("global-cli-nomad.pem", "global-cli-nomad-key.pem")
	case strings.HasPrefix(a, "tls cert create -client"):
		return write("global-client-nomad.pem", "global-client-nomad-key.pem")
	case strings.HasPrefix(a, "operator gossip"):
		return []byte(gossip + "\n"), nil
	case strings.HasPrefix(a, "acl bootstrap"):
		if p.boot != "" {
			return nil, errors.New("ACL bootstrap already done")
		}
		data, err := os.ReadFile(c.Args[2])
		p.boot = strings.TrimSpace(string(data))
		return nil, errors.Join(err, p.setup.M.Write(state, nil, 0o600))
	}
	// Both ends of a connection to Nomad need a certificate that still works.
	client, _ := os.ReadFile(envValue(c, "NOMAD_CLIENT_CERT"))
	for _, data := range [][]byte{p.nomadPEM, client} {
		if end, err := system.CertExpiry(data); err == nil && !end.After(p.setup.Now()) {
			return nil, errors.New("tls: certificate has expired")
		}
	}
	if p.boot == "" || envValue(c, "NOMAD_TOKEN") != p.boot {
		return nil, errors.New("permission denied")
	}
	if strings.HasPrefix(a, "acl token create") {
		return []byte(`{"SecretID":"` + hubSecret + `"}`), nil
	}
	return nil, nil
}

// files maps every file under the machine's root to its content, leaving out the
// hub's database, which SQLite rewrites as it likes.
func (p *pi) files() map[string]string {
	p.t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(p.setup.M.Root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(d.Name(), "hub.db") {
			return err
		}
		data, err := os.ReadFile(path)
		rel, _ := filepath.Rel(p.setup.M.Root, path)
		out["/"+rel] = string(data)
		return err
	})
	if err != nil {
		p.t.Fatal(err)
	}
	return out
}

// changes lists the commands that alter the machine.
func (p *pi) changes() []string {
	var out []string
	for _, c := range p.cmds {
		line := c.Line()
		switch filepath.Base(c.Name) {
		case "getent":
		case "tailscale":
			if !strings.Contains(line, "status") {
				out = append(out, line)
			}
		case "systemctl":
			if c.Args[0] != "cat" && c.Args[0] != "is-active" {
				out = append(out, line)
			}
		case "loginctl":
			if c.Args[0] != "show-user" {
				out = append(out, line)
			}
		default:
			out = append(out, line)
		}
	}
	return out
}

func (p *pi) up(yes bool) error { return p.setup.Run(p.t.Context(), yes) }

func (p *pi) finished() {
	p.t.Helper()
	m := p.setup.M
	for _, f := range []string{system.NomadBinary, hubBinary, hubUnit, nomadUnit, nomadDir + "/nomad.hcl",
		configDir + "/nomad.token", configDir + "/cli-key.pem", dataDir + "/policy.json"} {
		if !m.Exists(f) {
			p.t.Errorf("no %s", f)
		}
	}
	if !p.units["nomad"] || !p.units["pane-cluster-hub"] || !p.users[serviceUsr] || !p.linger {
		p.t.Errorf("services %v, users %v, linger %v", p.units, p.users, p.linger)
	}
	if p.serve["8444"] != proxy || p.serve["443"] != "http://127.0.0.1:3000" {
		p.t.Errorf("serve %v", p.serve)
	}
}

func TestFreshSetupAndRerun(t *testing.T) {
	t.Parallel()
	p := newPi(t)
	p.answers = []bool{true} // asked once
	if err := p.up(false); err != nil {
		t.Fatal(err, p.out.String())
	}
	p.finished()
	m := p.setup.M

	config, _ := m.Read(nomadDir + "/nomad.hcl")
	unit, _ := m.Read(hubUnit)
	if !strings.Contains(string(config), `rpc  = "100.64.0.1"`) || !strings.Contains(string(config), gossip) ||
		!strings.Contains(string(unit), "-hub-url https://pi.example.ts.net:8444 ") {
		t.Errorf("placeholders were not filled in:\n%s\n%s", config, unit)
	}

	// The two lines to paste, for a worker.
	out := p.out.String()
	_, after, ok := strings.Cut(out, "| sh -s -- join ")
	if !ok {
		t.Fatalf("no line:\n%s", out)
	}
	code := strings.Fields(after)[0]
	if c, err := invite.Parse(code); err != nil || !c.Worker || c.Host != "pi.example.ts.net" {
		t.Fatalf("code %q: %v", code, err)
	}
	for _, want := range []string{
		"curl -fsSL https://github.com/lspaya05/nomad-mcp/releases/latest/download/install.sh | sh -s -- join " + code,
		"& ([scriptblock]::Create((irm https://github.com/lspaya05/nomad-mcp/releases/latest/download/install.ps1))) join " + code,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}

	// The secrets of root are in root's directory only, and nowhere else.
	management, err := m.Read(mgmtToken)
	if err != nil {
		t.Fatal(err)
	}
	mgmt := strings.TrimSpace(string(management))
	for path, content := range p.files() {
		if path != mgmtToken && strings.Contains(content, mgmt) {
			t.Errorf("the management token is in %s", path)
		}
		if strings.Contains(path, "agent-ca-key") && !strings.HasPrefix(path, rootDir) {
			t.Errorf("the CA key is at %s", path)
		}
	}
	for _, c := range p.cmds {
		if strings.Contains(c.Line(), mgmt) || strings.Contains(c.Line(), hubSecret) {
			t.Errorf("a secret is in the arguments: %s", c.Line())
		}
		if c.Name == "chown" && strings.Contains(c.Line(), rootDir) {
			t.Errorf("root's directory was given away: %s", c.Line())
		}
		if c.Name == "docker" {
			t.Errorf("setup touched Docker: %s", c.Line())
		}
	}
	if strings.Contains(out, mgmt) || strings.Contains(out, hubSecret) {
		t.Error("a secret was printed")
	}
	if err := p.setup.Doctor(t.Context()); err != nil {
		t.Errorf("doctor: %v\n%s", err, p.out.String())
	}

	// Again: nothing changes and nothing is asked.
	files, before := p.files(), len(p.changes())
	if err := p.up(false); err != nil {
		t.Fatal(err)
	}
	if now := p.changes(); len(now) != before {
		t.Errorf("a rerun ran %q", now[before:])
	}
	for path, content := range p.files() {
		if files[path] != content {
			t.Errorf("a rerun changed %s", path)
		}
	}
}

func TestAnsweringNoChangesNothing(t *testing.T) {
	t.Parallel()
	p := newPi(t)
	p.answers = []bool{false}
	if err := p.up(false); err == nil {
		t.Fatal("no error")
	}
	if len(p.changes()) != 0 || len(p.files()) != 0 {
		t.Errorf("changed: %q %v", p.changes(), p.files())
	}
}

// Fail before and after every step, then run again.
func TestFailureAtEveryStepThenRerun(t *testing.T) {
	t.Parallel()
	for _, st := range newPi(t).setup.steps(new(Release)) {
		for _, when := range []string{"before", "after"} {
			point := when + " " + st.name
			t.Run(point, func(t *testing.T) {
				t.Parallel()
				p := newPi(t)
				p.setup.fail = func(at string) error {
					if at == point {
						return errors.New("crash")
					}
					return nil
				}
				if err := p.up(true); err == nil || !strings.Contains(err.Error(), "run the same line again") {
					t.Fatalf("got %v", err)
				}
				p.setup.fail = nil
				if err := p.up(true); err != nil {
					t.Fatal(err, p.out.String())
				}
				p.finished()
			})
		}
	}
}

// The same when a program fails, part way through a step.
func TestFailingProgramThenRerun(t *testing.T) {
	t.Parallel()
	for _, command := range []string{
		"useradd", "tls ca create", "-server", "-cli", "gossip", "enable --now nomad", "acl bootstrap", "namespace apply",
		"policy apply", "token create", "profile=large", "restart pane-cluster-hub", "serve --bg", "enable-linger",
		"start user@", "invite-store", " join ",
	} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			p := newPi(t)
			p.broken = command
			err := p.up(true)
			// A bootstrap that fails once is tried again within the run.
			if command != "acl bootstrap" && err == nil {
				t.Fatal("the failure went unnoticed")
			}
			if p.broken != "" {
				t.Fatalf("%q never ran", command)
			}
			if err := p.up(true); err != nil {
				t.Fatal(err, p.out.String())
			}
			p.finished()
		})
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	touch := func(path string) func(*pi) {
		return func(p *pi) {
			if err := p.setup.M.Write(path, []byte("theirs"), 0o644); err != nil {
				p.t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		spoil func(*pi)
		says  string
	}{
		"HTTPS off":              {func(p *pi) { p.https = false }, httpsHelp},
		"no Tailscale":           {func(p *pi) { p.missing["tailscale"] = true }, "not installed"},
		"Nomad binary":           {func(p *pi) { delete(p.missing, "nomad") }, "Nomad is already"},
		"Nomad config":           {touch(nomadDir + "/own.hcl"), "Nomad is already"},
		"Nomad service":          {func(p *pi) { p.units["nomad"] = true }, "Nomad is already"},
		"port 8444 taken":        {func(p *pi) { p.serve["8444"] = "http://127.0.0.1:9999" }, "already uses port 8444"},
		"port 4646 taken":        {func(p *pi) { p.ports["127.0.0.1:4646"] = true }, "already listens"},
		"hub port taken":         {func(p *pi) { p.ports["127.0.0.1:8780"] = true }, "already listens"},
		"someone's hub":          {touch(hubBinary), "did not create it"},
		"someone's data":         {touch(dataDir + "/hub.db"), "did not create it"},
		"the user exists":        {func(p *pi) { p.users[serviceUsr] = true }, "did not create it"},
		"a bridge by hand":       {touch("/home/sam/.config/pane-cluster/token"), "by hand"},
		"run as root":            {func(p *pi) { p.setup.Person = "" }, "your own user"},
		"not the signed program": {func(p *pi) { p.rel.bad = true }, "not the signed"},
		"no runner image":        {func(p *pi) { p.rel.image = "" }, "no runner image"},
		"no systemd":             {func(p *pi) { p.setup.M.Remove("/run/systemd") }, "systemd"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPi(t)
			c.spoil(p)
			files := p.files()
			err := p.up(true)
			if err == nil || !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("got %v", err)
			}
			if now := p.changes(); len(now) != 0 {
				t.Errorf("ran %q", now)
			}
			if now := p.files(); len(now) != len(files) {
				t.Errorf("files changed: %v", now)
			}
		})
	}
}

func TestUninstall(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		yes, delete bool
		answers     []bool
		gone        bool // the history and certificates
	}{
		"keeps by default":      {yes: true},
		"--delete-data":         {yes: true, delete: true, gone: true},
		"asked, keep":           {answers: []bool{true, false}},
		"asked, delete history": {answers: []bool{true, true}, gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPi(t)
			if err := p.up(true); err != nil {
				t.Fatal(err)
			}
			m := p.setup.M
			launcher := "/home/sam/.local/share/pane-cluster/bin/pane-cluster"
			for _, f := range []string{launcher, "/home/sam/.config/pane-cluster/join.json", "/etc/other.conf", "/var/lib/other/data"} {
				if err := m.Write(f, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			p.cmds, p.answers = nil, c.answers
			if err := p.setup.Uninstall(t.Context(), c.yes, c.delete); err != nil {
				t.Fatal(err, p.out.String())
			}
			for _, f := range []string{hubUnit, nomadUnit, system.NomadBinary} {
				if m.Exists(f) {
					t.Errorf("%s was left", f)
				}
			}
			// The program stays as long as there is something to delete with it.
			if m.Exists(hubBinary) == c.gone {
				t.Errorf("%s: exists is %v", hubBinary, m.Exists(hubBinary))
			}
			if !c.gone && !strings.Contains(p.out.String(), "sudo pane-cluster-hub uninstall --delete-data") {
				t.Errorf("no command to delete what was kept:\n%s", p.out.String())
			}
			for _, f := range []string{rootDir, dataDir, configDir, nomadDir, nomadData} {
				if m.Exists(f) == c.gone {
					t.Errorf("%s: exists is %v", f, m.Exists(f))
				}
			}
			if !m.Exists("/etc/other.conf") || !m.Exists("/var/lib/other/data") || p.serve["443"] == "" || !p.users["sam"] {
				t.Error("something else was removed")
			}
			if _, ok := p.serve["8444"]; ok || len(p.units) != 0 || p.linger || p.users[serviceUsr] == c.gone {
				t.Errorf("serve %v, units %v, linger %v, users %v", p.serve, p.units, p.linger, p.users)
			}
			if !slices.ContainsFunc(p.cmds, func(cmd system.Cmd) bool {
				return cmd.Name == "runuser" && slices.Contains(cmd.Args, m.Path(launcher)) && slices.Contains(cmd.Args, "uninstall")
			}) {
				t.Error("the person's bridge was not uninstalled")
			}

			// Setting up again works, also over what was kept.
			if err := p.up(true); err != nil {
				t.Fatal(err, p.out.String())
			}
			p.finished()
		})
	}
}

// A route that someone moved to our port afterwards is theirs.
func TestUninstallLeavesAChangedRoute(t *testing.T) {
	t.Parallel()
	p := newPi(t)
	if err := p.up(true); err != nil {
		t.Fatal(err)
	}
	p.serve["8444"] = "http://127.0.0.1:9999"
	if err := p.setup.Uninstall(t.Context(), true, false); err != nil {
		t.Fatal(err)
	}
	if p.serve["8444"] == "" {
		t.Error("removed someone else's route")
	}
}

func TestInvite(t *testing.T) {
	t.Parallel()
	p := newPi(t)
	if err := p.setup.Invite(t.Context(), false); err == nil {
		t.Fatal("invited before the hub was set up")
	}
	if err := p.up(true); err != nil {
		t.Fatal(err)
	}
	for _, worker := range []bool{false, true} {
		p.cmds = nil
		p.out.Reset()
		if err := p.setup.Invite(t.Context(), worker); err != nil {
			t.Fatal(err)
		}
		madeCert := slices.ContainsFunc(p.cmds, func(c system.Cmd) bool { return strings.Contains(c.Line(), "-client") })
		if madeCert != worker {
			t.Errorf("worker %v: certificate made %v", worker, madeCert)
		}
		var stored system.Cmd
		for _, c := range p.cmds {
			if slices.Contains(c.Args, "invite-store") {
				stored = c
			}
		}
		// Stored by the hub's user, sealed: neither the code nor a key is in it.
		if !slices.Equal(stored.Args[:2], []string{"-u", serviceUsr}) {
			t.Errorf("stored as %v", stored.Args)
		}
		_, after, _ := strings.Cut(p.out.String(), "| sh -s -- join ")
		code := strings.Fields(after)[0]
		var v hub.Invite
		if err := json.Unmarshal(stored.Stdin, &v); err != nil {
			t.Fatal(err)
		}
		c, err := invite.Parse(code)
		if err != nil {
			t.Fatal(err)
		}
		b, err := c.Open(v.Sealed)
		if err != nil || v.ID != c.ID() || b.Client != v.Client || b.Worker() != worker || v.Expires != testNow.Add(invite.TTL) {
			t.Fatalf("stored %+v, %v", b, err)
		}
		if strings.Contains(string(stored.Stdin), b.Token) || strings.Contains(string(stored.Stdin), code) {
			t.Error("the hub's user can read the credential")
		}
		if left, _ := filepath.Glob(p.setup.M.Path(rootDir) + "/worker-*"); len(left) != 0 {
			t.Errorf("the worker's key was left in %v", left)
		}
	}
}

func TestDoctorReportsWhatIsBroken(t *testing.T) {
	t.Parallel()
	p := newPi(t)
	if err := p.up(true); err != nil {
		t.Fatal(err)
	}
	p.setup.Now = func() time.Time { return testNow.AddDate(1, 0, -7) }
	delete(p.serve, "8444")
	delete(p.units, "nomad")
	p.out.Reset()
	if err := p.setup.Doctor(t.Context()); err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"FAIL service nomad", "FAIL tailscale serve", "FAIL certificates", "ok   service pane-cluster-hub"} {
		if !strings.Contains(p.out.String(), want) {
			t.Errorf("missing %q:\n%s", want, p.out.String())
		}
	}
}

// A Nomad that the person installed is theirs, whatever setup did before.
func TestANomadOfTheirsIsLeftAlone(t *testing.T) {
	t.Parallel()
	theirs := func(p *pi) {
		for _, path := range []string{system.NomadBinary, nomadUnit, nomadDir + "/own.hcl"} {
			if err := p.setup.M.Write(path, []byte("theirs"), 0o644); err != nil {
				p.t.Fatal(err)
			}
		}
		p.units["nomad"] = true
	}
	untouched := func(p *pi) {
		p.t.Helper()
		for _, path := range []string{system.NomadBinary, nomadUnit, nomadDir + "/own.hcl"} {
			if data, err := p.setup.M.Read(path); err != nil || string(data) != "theirs" {
				p.t.Errorf("%s: %q %v", path, data, err)
			}
		}
		if !p.units["nomad"] {
			p.t.Error("their service was disabled")
		}
	}
	t.Run("installed after uninstall, then setup", func(t *testing.T) {
		t.Parallel()
		p := newPi(t)
		if err := errors.Join(p.up(true), p.setup.Uninstall(t.Context(), true, false)); err != nil {
			t.Fatal(err)
		}
		theirs(p)
		if err := p.up(true); err == nil || !strings.Contains(err.Error(), "Nomad is already") {
			t.Fatalf("got %v", err)
		}
		untouched(p)
	})
	for name, remove := range map[string]bool{"installed after uninstall, then uninstall": false, "then delete the data": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPi(t)
			if err := errors.Join(p.up(true), p.setup.Uninstall(t.Context(), true, false)); err != nil {
				t.Fatal(err)
			}
			theirs(p)
			if err := p.setup.Uninstall(t.Context(), true, remove); err != nil {
				t.Fatal(err)
			}
			untouched(p)
		})
	}
	t.Run("installed after a failed download", func(t *testing.T) {
		t.Parallel()
		p := newPi(t)
		good := p.download
		p.download = []byte("cut off")
		if err := p.up(true); err == nil {
			t.Fatal("no error")
		}
		p.download = good
		theirs(p)
		if err := p.up(true); err == nil || !strings.Contains(err.Error(), "Nomad is already") {
			t.Fatalf("got %v", err)
		}
		untouched(p)
		if err := p.setup.Uninstall(t.Context(), true, true); err != nil {
			t.Fatal(err)
		}
		untouched(p)
	})
}

func TestWrongNomadHashInstallsNothing(t *testing.T) {
	t.Parallel()
	p := newPi(t)
	p.setup.M.NomadSums = map[string]string{"arm64": strings.Repeat("0", 64)}
	if err := p.up(true); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("got %v", err)
	}
	if p.setup.M.Exists(system.NomadBinary) {
		t.Error("an unchecked program was installed")
	}
}

func TestRenewal(t *testing.T) {
	t.Parallel()
	for name, broken := range map[string]string{"at once": "", "after a failed restart": "restart nomad"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPi(t)
			if err := p.up(true); err != nil {
				t.Fatal(err)
			}
			m := p.setup.M
			before := p.files()
			p.setup.Now = func() time.Time { return testNow.AddDate(1, 0, -31) }
			p.cmds = nil
			if err := p.up(true); err != nil || len(p.changes()) != 0 {
				t.Fatalf("31 days ahead: %v %q", err, p.changes())
			}
			p.setup.Now = func() time.Time { return testNow.AddDate(1, 0, -30) }
			p.broken = broken
			err := p.up(true)
			if broken != "" {
				if err == nil {
					t.Fatal("the failure went unnoticed")
				}
				p.cmds = nil
				err = p.up(true)
			}
			if err != nil {
				t.Fatal(err, p.out.String())
			}
			for _, unit := range []string{"nomad", "pane-cluster-hub"} {
				if !slices.Contains(p.changes(), "systemctl restart "+unit) {
					t.Errorf("%s was not restarted: %q", unit, p.changes())
				}
			}
			for _, path := range []string{nomadDir + "/tls/global-server-nomad.pem", configDir + "/cli.pem"} {
				data, err := m.Read(path)
				if err != nil || string(data) == before[path] {
					t.Errorf("%s was not renewed: %v", path, err)
				}
			}
			if data, _ := m.Read(caCert); string(data) != before[caCert] {
				t.Error("the CA changed")
			}
		})
	}
}

func TestDoctorWarnsAboutAWorkersCertificate(t *testing.T) {
	t.Parallel()
	p := newPi(t)
	if err := p.up(true); err != nil {
		t.Fatal(err)
	}
	p.certs = []hub.Cert{{Client: "w-old", Host: "box.example.ts.net", Expires: testNow.AddDate(0, 0, 10)}}
	p.out.Reset()
	if err := p.setup.Doctor(t.Context()); err == nil || !strings.Contains(p.out.String(), "box.example.ts.net") ||
		!strings.Contains(p.out.String(), "invite --worker") {
		t.Fatalf("doctor: %v\n%s", err, p.out.String())
	}
}

// newer makes the line come from another release, with its program and image.
func (p *pi) newer(version string) {
	p.t.Helper()
	p.setup.Version = version
	p.setup.Self = filepath.Join(p.t.TempDir(), "self")
	if err := os.WriteFile(p.setup.Self, []byte("hub program "+version), 0o755); err != nil {
		p.t.Fatal(err)
	}
	p.rel.image = strings.ReplaceAll(image, "a", "b")
}

func (p *pi) hubProgram() string {
	data, _ := p.setup.M.Read(hubBinary)
	return string(data)
}

// addClient records a client in the hub's database and leaves it in the
// write-ahead log, as a running hub does.
func (p *pi) addClient(name string) {
	p.t.Helper()
	store, err := hub.OpenStore(p.t.Context(), p.setup.M.Path(dataDir))
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { store.Close() })
	if _, err := store.AddClient(p.t.Context(), name); err != nil {
		p.t.Fatal(err)
	}
}

// copied reports whether the database copy made before version holds the client.
func (p *pi) copied(version, client string) bool {
	p.t.Helper()
	path := p.setup.M.Path(rootDir + "/before-" + version + "/hub.db")
	if _, err := os.Stat(path); err != nil {
		return false
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		p.t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM clients WHERE name = ?", client).Scan(&n); err != nil {
		p.t.Fatal(err)
	}
	return n == 1
}

// hubAt is a finished hub of v1.0.0 with a client on it, and a line from v1.1.0.
func hubAt(t *testing.T) *pi {
	t.Helper()
	p := newPi(t)
	if err := p.up(true); err != nil {
		t.Fatal(err)
	}
	p.addClient("c-kept")
	p.newer("v1.1.0")
	p.cmds = nil
	p.out.Reset()
	return p
}

const (
	oldHub = "hub program"
	newHub = "hub program v1.1.0"
)

func TestUpgradeByTheSetupLine(t *testing.T) {
	t.Parallel()
	p := hubAt(t)
	m := p.setup.M
	before, fetched := p.files(), p.releases
	stale := rootDir + "/before-v1.1.0/hub.db-wal"
	if err := m.Write(stale, []byte("of another try"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.answers = []bool{true} // asked once
	if err := p.up(false); err != nil {
		t.Fatal(err, p.out.String())
	}
	p.finished()
	if p.hubProgram() != newHub || p.running() != newHub || !strings.Contains(p.out.String(), "upgraded to v1.1.0") {
		t.Errorf("program %q, running %q:\n%s", p.hubProgram(), p.running(), p.out.String())
	}
	// Looked at before the copy is opened: SQLite would discard a log of junk.
	if m.Exists(stale) {
		t.Error("a log of another try was left beside the copy")
	}
	if !p.copied("v1.1.0", "c-kept") {
		t.Error("no copy of the database")
	}
	if p.releases != fetched+1 {
		t.Errorf("the release was fetched %d times", p.releases-fetched)
	}
	if !strings.Contains(p.out.String(), nomadDir+"/nomad.hcl is kept as it is") {
		t.Errorf("nothing about nomad.hcl:\n%s", p.out.String())
	}
	if strings.Contains(p.out.String(), "differs") {
		t.Errorf("the same config was called different:\n%s", p.out.String())
	}
	changes := strings.Join(p.changes(), "\n")
	if !strings.Contains(changes, "restart pane-cluster-hub") || !strings.Contains(changes, "image="+p.rel.image) {
		t.Errorf("changes:\n%s", changes)
	}
	// The hub is never stopped, nothing that does not need it is made again, and
	// no code is spent.
	for _, unwanted := range []string{"systemctl stop", "tls ", "gossip", "token create", "invite-store", "useradd", "restart nomad"} {
		if strings.Contains(changes, unwanted) {
			t.Errorf("an upgrade ran %q:\n%s", unwanted, changes)
		}
	}
	for path, content := range p.files() {
		kept := strings.HasSuffix(path, ".pem") || strings.HasSuffix(path, ".token") || path == nomadDir+"/nomad.hcl"
		if kept && !strings.HasPrefix(path, "/proc/") && before[path] != content {
			t.Errorf("%s changed", path)
		}
	}
	// The same line again does nothing, and an older one is refused.
	p.cmds = nil
	if err := p.up(true); err != nil || len(p.changes()) != 0 {
		t.Fatalf("rerun: %v %q", err, p.changes())
	}
	p.newer("v1.0.0")
	if err := p.up(true); err == nil || !strings.Contains(err.Error(), "older") || len(p.changes()) != 0 {
		t.Fatalf("older: %v %q", err, p.changes())
	}
	if err := p.setup.Uninstall(t.Context(), true, true); err != nil {
		t.Fatal(err)
	}
	if m.Exists(hubBinary) || m.Exists(rootDir) {
		t.Error("something was left")
	}
}

// Killed before and after every step of an upgrade, with and without a reboot, a
// hub keeps running, and the same, an older or a newer line does the right thing.
func TestUpgradeKilledAnywhere(t *testing.T) {
	t.Parallel()
	points := []string{"before copy", "after copy"}
	for _, step := range upgraded {
		// Nomad is downloaded only for another version.
		if step != "nomad" {
			points = append(points, "before "+step, "after "+step)
		}
	}
	for _, point := range points {
		for _, reboot := range []bool{false, true} {
			for _, line := range []string{"v1.1.0", "v1.0.0", "v1.2.0"} {
				t.Run(fmt.Sprintf("%s, reboot %v, then %s", point, reboot, line), func(t *testing.T) {
					t.Parallel()
					p := hubAt(t)
					killed := false
					p.setup.fail = func(at string) error {
						if at == point {
							killed = true
							return errors.New("killed")
						}
						return nil
					}
					if err := p.up(true); err == nil || !killed {
						t.Fatalf("got %v", err)
					}
					p.setup.fail = nil
					if reboot {
						p.reboot()
						// systemd starts whatever is installed.
						if p.running() != p.hubProgram() {
							t.Fatalf("after a reboot: %q", p.running())
						}
					} else if at := p.running(); at != oldHub && !(at == newHub && point == "after service") {
						t.Fatalf("running %q", at)
					}
					if p.running() == "" {
						t.Fatal("no hub is running")
					}

					want := "hub program " + line
					if line != "v1.1.0" {
						p.newer(line)
					}
					if line == "v1.0.0" {
						p.cmds = nil
						if err := p.up(true); err == nil || !strings.Contains(err.Error(), "older") || len(p.changes()) != 0 {
							t.Fatalf("older: %v %q", err, p.changes())
						}
						p.newer("v1.1.0")
						want = newHub
					}
					if err := p.up(true); err != nil {
						t.Fatal(err, p.out.String())
					}
					p.finished()
					if p.running() != want {
						t.Errorf("running %q, want %q", p.running(), want)
					}
					if version := strings.TrimPrefix(want, "hub program "); !p.copied(version, "c-kept") {
						t.Errorf("no copy of the database from before %s", version)
					}
					if rec, err := p.setup.load(); err != nil || rec.Upgrading {
						t.Errorf("still upgrading: %v %v", rec.Upgrading, err)
					}
				})
			}
		}
	}
}

// The copy from before an upgrade is taken again while the old hub still writes,
// and never once the new one may have changed the database.
func TestUpgradeCopiesTheOldHubsDatabase(t *testing.T) {
	t.Parallel()
	for point, wantLater := range map[string]bool{"before program": true, "after program": false} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			p := hubAt(t)
			p.setup.fail = func(at string) error {
				if at == point {
					return errors.New("killed")
				}
				return nil
			}
			if err := p.up(true); err == nil {
				t.Fatal("no error")
			}
			p.setup.fail = nil
			p.addClient("c-later")
			if err := p.up(true); err != nil {
				t.Fatal(err, p.out.String())
			}
			if got := p.copied("v1.1.0", "c-later"); got != wantLater {
				t.Errorf("the later client is in the copy: %v", got)
			}
		})
	}
}

// A program that fails leaves a hub running, and the output says which.
func TestFailingUpgradeSaysWhichHubRuns(t *testing.T) {
	t.Parallel()
	const old, updated = "The old hub is still running.", "The new hub (v1.1.0) is running."
	for _, c := range []struct{ broken, says, runs string }{
		{"db-copy", old, oldHub},
		{"namespace apply", old, oldHub},
		{"profile=large", old, oldHub},
		{"restart pane-cluster-hub", old, oldHub},
		{"after service", updated, newHub},
		{"profile=large, then stopped", "The hub is not running.", ""},
	} {
		t.Run(c.broken, func(t *testing.T) {
			t.Parallel()
			p := hubAt(t)
			switch broken, stopped := strings.CutSuffix(c.broken, ", then stopped"); {
			case stopped:
				p.broken, p.pid = broken, 0
			case broken == "after service":
				p.setup.fail = func(at string) error {
					if at == broken {
						return errors.New("it failed")
					}
					return nil
				}
			default:
				p.broken = broken
			}
			err := p.up(true)
			if err == nil || !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), "run the same line again") ||
				strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("got %v", err)
			}
			if p.running() != c.runs {
				t.Errorf("running %q", p.running())
			}
			p.setup.fail = nil
			if err := p.up(true); err != nil {
				t.Fatal(err, p.out.String())
			}
			p.finished()
			if p.running() != newHub {
				t.Errorf("running %q", p.running())
			}
		})
	}
}

// A renewal that was interrupted is finished by a newer release too.
func TestUpgradeAfterAnInterruptedRenewal(t *testing.T) {
	t.Parallel()
	for _, broken := range []string{"-server", "-cli", "restart nomad"} {
		t.Run(broken, func(t *testing.T) {
			t.Parallel()
			p := newPi(t)
			if err := p.up(true); err != nil {
				t.Fatal(err)
			}
			before := p.files()
			p.setup.Now = func() time.Time { return testNow.AddDate(1, 0, -10) }
			p.broken = broken
			if err := p.up(true); err == nil {
				t.Fatal("the failure went unnoticed")
			}
			p.newer("v1.1.0")
			p.cmds = nil
			if err := p.up(true); err != nil {
				t.Fatal(err, p.out.String())
			}
			p.finished()
			if p.running() != newHub || !slices.Contains(p.changes(), "systemctl restart nomad") {
				t.Errorf("running %q, changes %q", p.running(), p.changes())
			}
			for _, path := range []string{nomadDir + "/tls/global-server-nomad.pem", configDir + "/cli.pem"} {
				if p.files()[path] == before[path] {
					t.Errorf("%s was not renewed", path)
				}
			}
			if rec, err := p.setup.load(); err != nil || rec.Renewing {
				t.Errorf("still renewing: %v %v", rec.Renewing, err)
			}
		})
	}
}

func TestUpgradeSaysAChangedNomadConfigIsNotApplied(t *testing.T) {
	t.Parallel()
	p := hubAt(t)
	rec, err := p.setup.load()
	if err != nil {
		t.Fatal(err)
	}
	// What an older release wrote there.
	path := nomadDir + "/nomad.hcl"
	written, err := p.setup.M.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	older := strings.Replace(string(written), `job_gc_threshold = "4h"`, `job_gc_threshold = "8h"`, 1)
	if err := p.setup.claim(&rec, path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.up(true); err != nil {
		t.Fatal(err, p.out.String())
	}
	if data, _ := p.setup.M.Read(path); string(data) != older {
		t.Error("the config was replaced")
	}
	if !strings.Contains(p.out.String(), path+" is kept as it is") || !strings.Contains(p.out.String(), "differs") {
		t.Errorf("not said:\n%s", p.out.String())
	}
}

// A changed Nomad unit is taken by restarting Nomad.
func TestUpgradeRestartsAChangedNomad(t *testing.T) {
	t.Parallel()
	p := newPi(t)
	if err := p.up(true); err != nil {
		t.Fatal(err)
	}
	// What an older release wrote there.
	rec, err := p.setup.load()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.setup.claim(&rec, nomadUnit, []byte("an older unit"), 0o644); err != nil {
		t.Fatal(err)
	}
	p.newer("v1.1.0")
	p.cmds, p.broken = nil, "restart nomad"
	if err := p.up(true); err == nil {
		t.Fatal("the failure went unnoticed")
	}
	// A still newer line restarts it too, and waits for Nomad to answer again.
	p.newer("v1.2.0")
	p.slow = 3
	p.cmds = nil
	if err := p.up(true); err != nil {
		t.Fatal(err, p.out.String())
	}
	if !slices.Contains(p.changes(), "systemctl restart nomad") {
		t.Errorf("not restarted: %q", p.changes())
	}
}

// The manual upgrade puts the program there itself; setup still knows it.
func TestUpgradedByHand(t *testing.T) {
	t.Parallel()
	byHand := func(t *testing.T) *pi {
		p := newPi(t)
		if err := p.up(true); err != nil {
			t.Fatal(err)
		}
		p.newer("v1.1.0")
		if err := p.setup.M.Write(hubBinary, []byte("hub program v1.1.0"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, remove := range map[string]bool{"keeping data": false, "deleting it": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := byHand(t)
			if err := p.setup.Uninstall(t.Context(), true, remove); err != nil {
				t.Fatal(err)
			}
			if p.setup.M.Exists(hubBinary) == remove {
				t.Errorf("program left: %v", !remove)
			}
			if err := p.up(true); err != nil {
				t.Fatal(err, p.out.String())
			}
			p.finished()
		})
	}
	t.Run("then the line", func(t *testing.T) {
		t.Parallel()
		p := byHand(t)
		p.cmds = nil
		if err := p.up(true); err != nil {
			t.Fatal(err, p.out.String())
		}
		if !strings.Contains(strings.Join(p.changes(), "\n"), "image="+p.rel.image) {
			t.Errorf("the jobs were not updated: %q", p.changes())
		}
	})
}

func TestEditedUnitKeepsTheData(t *testing.T) {
	t.Parallel()
	for _, unit := range []string{hubUnit, nomadUnit} {
		t.Run(filepath.Base(unit), func(t *testing.T) {
			t.Parallel()
			p := newPi(t)
			if err := p.up(true); err != nil {
				t.Fatal(err)
			}
			if err := p.setup.M.Write(unit, []byte("edited"), 0o644); err != nil {
				t.Fatal(err)
			}
			p.cmds = nil
			if err := p.setup.Uninstall(t.Context(), true, true); err == nil || !strings.Contains(err.Error(), unit) {
				t.Fatalf("got %v", err)
			}
			if len(p.changes()) != 0 || !p.setup.M.Exists(dataDir) || !p.setup.M.Exists(hubBinary) || !p.setup.M.Exists(rootDir) {
				t.Errorf("changed: %q", p.changes())
			}
		})
	}
}

const day = 24 * time.Hour

// killAt abandons the next runs at point, as a crash there would.
func (p *pi) killAt(point string) {
	p.setup.fail = func(at string) error {
		if at == point {
			return errors.New("killed")
		}
		return nil
	}
}

// One paste of a newer line renews and upgrades, near expiry and long after it.
func TestUpgradeRenewsInOnePaste(t *testing.T) {
	t.Parallel()
	for name, after := range map[string]time.Duration{"about to expire": 355 * day, "just expired": 366 * day, "years ago": 1100 * day} {
		for _, before := range []string{"", "a renewal cut off", "killed after certificates", "killed after server"} {
			t.Run(name+", "+before, func(t *testing.T) {
				t.Parallel()
				p := newPi(t)
				if err := p.up(true); err != nil {
					t.Fatal(err)
				}
				files := p.files()
				p.setup.Now = func() time.Time { return testNow.Add(after) }
				if before == "a renewal cut off" {
					p.broken = "-cli"
					if err := p.up(true); err == nil {
						t.Fatal("no error")
					}
				}
				p.newer("v1.1.0")
				if at, ok := strings.CutPrefix(before, "killed "); ok {
					p.killAt(at)
					if err := p.up(true); err == nil {
						t.Fatal("no error")
					}
					p.setup.fail = nil
				}
				p.out.Reset()
				if err := p.up(true); err != nil {
					t.Fatal(err, p.out.String())
				}
				p.finished()
				if p.running() != newHub {
					t.Errorf("running %q", p.running())
				}
				for _, path := range []string{nomadDir + "/tls/global-server-nomad.pem", configDir + "/cli.pem"} {
					if p.files()[path] == files[path] {
						t.Errorf("%s was not renewed", path)
					}
				}
				if !strings.Contains(p.out.String(), "invite --worker") {
					t.Errorf("nothing about the workers:\n%s", p.out.String())
				}
				if err := p.setup.Doctor(t.Context()); err != nil {
					t.Errorf("doctor: %v\n%s", err, p.out.String())
				}
				p.cmds = nil
				if err := p.up(true); err != nil || len(p.changes()) != 0 {
					t.Errorf("rerun: %v %q", err, p.changes())
				}
			})
		}
	}
}

func TestExpiredAuthorityChangesNothing(t *testing.T) {
	t.Parallel()
	p := hubAt(t)
	p.setup.Now = func() time.Time { return testNow.AddDate(6, 0, 0) }
	err := p.up(true)
	if err == nil || !strings.Contains(err.Error(), "--delete-data") || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("got %v", err)
	}
	if len(p.changes()) != 0 {
		t.Errorf("ran %q", p.changes())
	}
}

func TestHubThatDoesNotStayUp(t *testing.T) {
	t.Parallel()
	for _, dies := range []string{"exits", "loops"} {
		t.Run(dies+" after an upgrade", func(t *testing.T) {
			t.Parallel()
			p := hubAt(t)
			p.dies = dies
			err := p.up(true)
			if err == nil {
				t.Fatalf("reported as upgraded:\n%s", p.out.String())
			}
			for _, want := range []string{"does not stay running", "journalctl", goingBack, rootDir + "/before-v1.1.0/hub.db", "run the same line again"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("missing %q in %v", want, err)
				}
			}
			if strings.Contains(err.Error(), "is running.") || strings.Contains(p.out.String(), "upgraded to") {
				t.Errorf("said to run: %v\n%s", err, p.out.String())
			}
			// The old program is not put back.
			if p.hubProgram() != newHub {
				t.Errorf("program %q", p.hubProgram())
			}
			p.dies = ""
			if err := p.up(true); err != nil {
				t.Fatal(err, p.out.String())
			}
			p.finished()
			if p.running() != newHub {
				t.Errorf("running %q", p.running())
			}
		})
		t.Run(dies+" on a first setup", func(t *testing.T) {
			t.Parallel()
			p := newPi(t)
			p.dies = dies
			if err := p.up(true); err == nil || !strings.Contains(err.Error(), "does not stay running") || strings.Contains(err.Error(), goingBack) {
				t.Fatalf("got %v", err)
			}
		})
		t.Run(dies+" after a renewal", func(t *testing.T) {
			t.Parallel()
			p := newPi(t)
			if err := p.up(true); err != nil {
				t.Fatal(err)
			}
			p.setup.Now = func() time.Time { return testNow.Add(355 * day) }
			p.dies = dies
			if err := p.up(true); err == nil || !strings.Contains(err.Error(), "does not stay running") {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// A new unit takes effect only once systemd has read it again.
func TestUpgradeRunsTheNewUnit(t *testing.T) {
	t.Parallel()
	p := hubAt(t)
	rec, err := p.setup.load()
	if err != nil {
		t.Fatal(err)
	}
	current, err := p.setup.M.Read(hubUnit)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.setup.claim(&rec, hubUnit, []byte("an older unit"), 0o644); err != nil {
		t.Fatal(err)
	}
	p.reload()
	if err := p.up(true); err != nil {
		t.Fatal(err, p.out.String())
	}
	if p.ran != string(current) {
		t.Errorf("the hub runs with %q", p.ran)
	}
}

// A yes to one release counts when the same line is pasted again, not for
// another release, and not after an uninstall.
func TestUpgradeAsksOnce(t *testing.T) {
	t.Parallel()
	cut := func(t *testing.T) *pi {
		p := hubAt(t)
		p.killAt("after jobs")
		p.answers = []bool{true}
		if err := p.up(false); err == nil {
			t.Fatal("no error")
		}
		p.setup.fail = nil
		return p
	}
	t.Run("the same line", func(t *testing.T) {
		t.Parallel()
		p := cut(t)
		if err := p.up(false); err != nil {
			t.Fatal(err, p.out.String())
		}
	})
	t.Run("a newer line", func(t *testing.T) {
		t.Parallel()
		p := cut(t)
		p.newer("v1.2.0")
		p.answers = []bool{false}
		if err := p.up(false); err == nil || len(p.answers) != 0 {
			t.Fatalf("not asked: %v", err)
		}
	})
	t.Run("after uninstall", func(t *testing.T) {
		t.Parallel()
		p := cut(t)
		if err := p.setup.Uninstall(t.Context(), true, false); err != nil {
			t.Fatal(err)
		}
		if rec, err := p.setup.load(); err != nil || rec.Upgrading {
			t.Fatalf("still upgrading: %v", err)
		}
		p.answers = []bool{false}
		if err := p.up(false); err == nil || len(p.answers) != 0 {
			t.Fatalf("not asked: %v", err)
		}
	})
}

func TestKilledCopiesAreRemoved(t *testing.T) {
	t.Parallel()
	p := hubAt(t)
	left := []string{"/tmp/pane-cluster-copy-1/pane-cluster-hub", dataDir + "/copy-1/hub.db"}
	for _, path := range left {
		if err := p.setup.M.Write(path, []byte("left behind"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.up(true); err != nil {
		t.Fatal(err, p.out.String())
	}
	for _, path := range left {
		if p.setup.M.Exists(filepath.Dir(path)) {
			t.Errorf("%s is still there", filepath.Dir(path))
		}
	}
}

func TestFailedCheckOfACutOffUpgradeSaysWhichHubRuns(t *testing.T) {
	t.Parallel()
	p := hubAt(t)
	p.killAt("after jobs")
	if err := p.up(true); err == nil {
		t.Fatal("no error")
	}
	p.setup.fail, p.rel.bad = nil, true
	err := p.up(true)
	if err == nil || !strings.Contains(err.Error(), "The old hub is still running.") || strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("got %v", err)
	}
}

// The commands under "Going back" in the manual, run against the fake machine.
func TestGoingBack(t *testing.T) {
	t.Parallel()
	manual, err := os.ReadFile("../../docs/manual-setup.md")
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(strings.ReplaceAll(string(manual), "\r\n", "\n"), "\n### Going back\n")
	_, after, fenced := strings.Cut(after, "```sh\n")
	block, _, closed := strings.Cut(after, "```")
	if !ok || !fenced || !closed || !strings.Contains(block, "releases/download/$OLD/install.sh | sh -s -- hub") {
		t.Fatalf("no commands under Going back:\n%s", block)
	}
	for name, copied := range map[string]bool{"with the copy": true, "without one": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPi(t)
			if err := p.up(true); err != nil {
				t.Fatal(err)
			}
			client := func(name string) {
				store, err := hub.OpenStore(t.Context(), p.setup.M.Path(dataDir))
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				if _, err := store.AddClient(t.Context(), name); err != nil {
					t.Fatal(err)
				}
			}
			client("c-before")
			p.newer("v1.1.0")
			if err := p.up(true); err != nil {
				t.Fatal(err)
			}
			client("c-since")
			// A log beside the database would be applied to the restored one.
			wal := dataDir + "/hub.db-wal"
			if err := p.setup.M.Write(wal, []byte("newer"), 0o600); err != nil {
				t.Fatal(err)
			}
			if !copied {
				if err := p.setup.M.Remove(rootDir + "/before-v1.1.0"); err != nil {
					t.Fatal(err)
				}
			}
			stopped := filepath.Join(t.TempDir(), "stopped")
			// sudo, systemctl and curl stand in; a user cannot give files away.
			script := `sudo() { "$@"; }
systemctl() { echo "$*" >> "` + stopped + `"; }
curl() { :; }
install() { [ "$3 $4 $5 $6" = "-o pane-cluster -g pane-cluster" ] || return 1; command install "$1" "$2" "$7" "$8"; }
` + strings.NewReplacer("NEW=v0.2.0", "NEW=v1.1.0", "OLD=v0.1.0", "OLD=v1.0.0",
				"/var/lib/", p.setup.M.Path("/var/lib")+"/").Replace(block)
			out, err := exec.Command("sh", "-c", script).CombinedOutput()
			if !copied {
				if _, statErr := os.Stat(stopped); err == nil || statErr == nil || !p.setup.M.Exists(wal) {
					t.Fatalf("went on without a copy: %v %s", err, out)
				}
				return
			}
			if err != nil {
				t.Fatal(err, string(out))
			}
			if commands, err := os.ReadFile(stopped); err != nil || string(commands) != "stop pane-cluster-hub\n" {
				t.Fatalf("systemctl %q %v", commands, err)
			}
			p.stop("pane-cluster-hub")
			if p.setup.M.Exists(wal) {
				t.Error("the newer log was left")
			}
			// The last line: the older release's setup.
			p.newer("v1.0.0")
			p.rel.image = image
			p.answers = []bool{true}
			if err := p.up(false); err != nil {
				t.Fatal(err, p.out.String())
			}
			p.finished()
			if p.running() != "hub program v1.0.0" {
				t.Errorf("running %q", p.running())
			}
			db, err := sql.Open("sqlite", p.setup.M.Path(dataDir+"/hub.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var names string
			if err := db.QueryRow("SELECT group_concat(name) FROM clients WHERE name IN ('c-before', 'c-since')").Scan(&names); err != nil || names != "c-before" {
				t.Errorf("clients %q %v", names, err)
			}
			// A fixed newer release can be pasted afterwards.
			p.newer("v1.2.0")
			if err := p.up(true); err != nil {
				t.Fatal(err, p.out.String())
			}
		})
	}
}

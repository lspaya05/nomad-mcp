//go:build linux

package join

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/hub"
	"github.com/lspaya05/nomad-mcp/internal/system"
)

func TestReserve(t *testing.T) {
	t.Parallel()
	for total, want := range map[int]int{7800: 4096, 16000: 4096, 24000: 5632, 32000: 7680, 65536: 8192} {
		if got := reserve(total); got != want {
			t.Errorf("reserve(%d) = %d, want %d", total, got, want)
		}
	}
}

func TestMachineThatCannotBeAWorker(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(*env){
		"too little memory": func(e *env) { e.client.M.Write("/proc/meminfo", []byte("MemTotal: 8000000 kB\n"), 0o644) },
		"no memory cgroup":  func(e *env) { e.client.M.Write("/sys/fs/cgroup/cgroup.controllers", []byte("cpu\n"), 0o644) },
		"a Nomad already":   func(e *env) { e.client.M.Write("/etc/nomad.d/own.hcl", nil, 0o644) },
		"no systemd":        func(e *env) { e.client.M.Remove("/run/systemd") },
		"Windows":           func(e *env) { e.client.Install.GOOS = "windows" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			spoil(e)
			if _, err := e.client.planWorker(t.Context()); err == nil {
				t.Fatal("planned a worker")
			}
			if name == "Windows" {
				return // there is no Windows release here to join with
			}
			code, _ := e.invite(true)
			if err := e.join(code); err == nil || !strings.Contains(err.Error(), "code is not spent") || len(e.asked) != 1 {
				t.Fatalf("refused: %v %q", err, e.asked)
			}
			e.answer = true
			if err := e.join(code); err != nil {
				t.Fatalf("as a client: %v", err)
			}
			if len(e.ran("sudo")) != 0 {
				t.Error("worker setup ran")
			}
			// Nobody holds the code's certificate, so the hub must not warn about it.
			if certs, err := e.store.Certificates(t.Context(), time.Now()); err != nil || len(certs) != 0 {
				t.Errorf("certificates left on the hub: %+v %v", certs, err)
			}
		})
	}
}

func TestWorker(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.missing["docker"] = true
	e.answer = true
	code, b := e.invite(true)
	if err := e.join(code); err != nil {
		t.Fatal(err, e.out.String())
	}
	sudo := e.ran("sudo")
	if len(sudo) != 1 || !slices.Equal(sudo[0].Args, []string{e.client.Self, "worker-setup"}) {
		t.Fatalf("sudo %v", sudo)
	}
	if len(e.asked) != 1 || !strings.Contains(e.asked[0], "Docker is missing") {
		t.Fatalf("asked %q", e.asked)
	}
	if strings.Contains(sudo[0].Line(), "KEY PEM") {
		t.Error("the key is in the arguments")
	}
	var in workerInput
	if err := json.Unmarshal(sudo[0].Stdin, &in); err != nil || in.Plan != (workerPlan{ReservedMB: 7680, InstallDocker: true}) {
		t.Fatalf("handed to root: %+v %v", in.Plan, err)
	}

	m := e.client.M
	// Every command that fails stops the setup, and running it again finishes.
	for _, broken := range []string{"apt-get", "systemctl"} {
		e.fail[broken] = true
		if err := e.client.WorkerSetup(t.Context(), sudo[0].Stdin); err == nil {
			t.Fatalf("%s failed unnoticed", broken)
		}
		e.fail[broken] = false
	}
	if err := e.client.WorkerSetup(t.Context(), sudo[0].Stdin); err != nil {
		t.Fatal(err)
	}
	config, err := m.Read(nomadConfig)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`servers = ["100.64.0.1:4647"]`, `rpc  = "100.64.0.9"`, "memory = 7680"} {
		if !strings.Contains(string(config), want) {
			t.Errorf("the config lacks %q:\n%s", want, config)
		}
	}
	if key, _ := m.Read(nomadTLS + "/global-client-nomad-key.pem"); string(key) != b.Key {
		t.Error("the certificate key is wrong")
	}
	for _, p := range []string{system.NomadBinary, nomadUnit, workerProgram} {
		if !m.Exists(p) {
			t.Errorf("no %s", p)
		}
	}

	if err := m.Write("/etc/docker/daemon.json", []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.client.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if last := e.ran("sudo"); !slices.Equal(last[len(last)-1].Args, []string{m.Path(workerProgram), "worker-remove"}) {
		t.Fatalf("uninstall ran %v", last[len(last)-1].Args)
	}
	if err := e.client.WorkerRemove(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{system.NomadBinary, nomadUnit, workerProgram, "/etc/nomad.d", "/opt/nomad", workerDir} {
		if m.Exists(p) {
			t.Errorf("%s was left", p)
		}
	}
	if !m.Exists("/etc/docker/daemon.json") {
		t.Error("Docker's config was removed")
	}
}

func TestWorkerRemoveLeavesANomadItDidNotMake(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if err := e.client.M.Write(nomadConfig, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.client.WorkerRemove(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !e.client.M.Exists(nomadConfig) || len(e.cmds) != 0 {
		t.Error("touched someone else's Nomad")
	}
}

// Whatever stops the root step, uninstall still removes the rest.
func TestUninstallAfterAFailedWorkerSetup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.fail["sudo"] = true
	code, _ := e.invite(true)
	if err := e.join(code); err == nil {
		t.Fatal("no error")
	}
	if err := e.client.Uninstall(t.Context()); err != nil {
		t.Fatal(err, e.out.String())
	}
	if e.token() != "" || len(e.ran("sudo")) != 1 {
		t.Errorf("token %q, sudo %v", e.token(), e.ran("sudo"))
	}
}

// The program that removes the worker is there before anything can fail.
func TestWorkerProgramComesFirst(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(*env){
		"Docker":   func(e *env) { e.fail["apt-get"] = true },
		"download": func(e *env) { e.client.M.NomadSums = map[string]string{"amd64": "0"} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			spoil(e)
			_, b := e.invite(true)
			input, err := json.Marshal(workerInput{Bundle: b, Plan: workerPlan{ReservedMB: 4096, InstallDocker: true}})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.client.WorkerSetup(t.Context(), input); err == nil {
				t.Fatal("no error")
			}
			if !e.client.M.Exists(workerProgram) {
				t.Fatal("there is nothing to remove the worker with")
			}
			if err := e.client.WorkerRemove(t.Context()); err != nil {
				t.Fatal(err)
			}
			if e.client.M.Exists(workerProgram) || e.client.M.Exists(workerDir) {
				t.Error("something was left")
			}
		})
	}
}

// A Nomad that replaced ours is theirs.
func TestWorkerLeavesAReplacedNomad(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, b := e.invite(true)
	input, err := json.Marshal(workerInput{Bundle: b, Plan: workerPlan{ReservedMB: 4096}})
	if err != nil {
		t.Fatal(err)
	}
	m := e.client.M
	if err := e.client.WorkerSetup(t.Context(), input); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{system.NomadBinary, nomadUnit} {
		if err := m.Write(p, []byte("theirs"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.client.WorkerSetup(t.Context(), input); err == nil {
		t.Error("wrote over their Nomad")
	}
	e.cmds = nil
	if err := e.client.WorkerRemove(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{system.NomadBinary, nomadUnit, nomadConfig} {
		if !m.Exists(p) {
			t.Errorf("%s was removed", p)
		}
	}
	if len(e.ran("systemctl")) != 0 {
		t.Errorf("their service was touched: %v", e.cmds)
	}
}

func TestWorkerCertificateWarning(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, b := e.invite(true)
	input, err := json.Marshal(workerInput{Bundle: b, Plan: workerPlan{ReservedMB: 4096}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.client.WorkerSetup(t.Context(), input); err != nil {
		t.Fatal(err)
	}
	for days, warns := range map[int]bool{31: false, 29: true} {
		e.client.Now = func() time.Time { return time.Now().AddDate(1, 0, -days) }
		err := e.client.checkCert()
		if (err != nil) != warns || warns && !strings.Contains(err.Error(), "invite --worker") {
			t.Errorf("%d days ahead: %v", days, err)
		}
	}
}

// A changed file stops the worker setup with a way forward, which works.
func TestChangedNomadConfig(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, b := e.invite(true)
	input, err := json.Marshal(workerInput{Bundle: b, Plan: workerPlan{ReservedMB: 4096}})
	if err != nil {
		t.Fatal(err)
	}
	m := e.client.M
	if err := e.client.WorkerSetup(t.Context(), input); err != nil {
		t.Fatal(err)
	}
	if err := m.Write(nomadConfig, []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = e.client.WorkerSetup(t.Context(), input)
	if err == nil || !strings.Contains(err.Error(), "was changed") || !strings.Contains(err.Error(), "run the same line again") {
		t.Fatalf("got %v", err)
	}
	if err := os.Rename(m.Path(nomadConfig), m.Path("/etc/nomad.hcl.mine")); err != nil {
		t.Fatal(err)
	}
	if err := e.client.WorkerSetup(t.Context(), input); err != nil {
		t.Fatal(err)
	}
}

// The hub drops a host's older certificate only once the new one is installed.
func TestOnlyAnInstalledWorkerIsReported(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	installed := func() bool {
		t.Helper()
		certs, err := e.store.Certificates(t.Context(), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(certs, func(c hub.Cert) bool { return c.Host == "box.example.ts.net" })
	}
	e.fail["sudo"] = true
	code, _ := e.invite(true)
	if err := e.join(code); err == nil {
		t.Fatal("no error")
	}
	if installed() {
		t.Fatal("a failed setup was reported as installed")
	}
	e.fail["sudo"] = false
	if err := e.join(code); err != nil {
		t.Fatalf("the same line: %v", err)
	}
	if !installed() {
		t.Fatalf("the hub was not told: %s", e.out.String())
	}
}

// A worker whose certificate has expired is renewed by pasting a new worker line.
func TestExpiredWorkerJoinsAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.answer = true
	join := func() {
		t.Helper()
		code, _ := e.invite(true)
		if err := e.join(code); err != nil {
			t.Fatal(err, e.out.String())
		}
		sudo := e.ran("sudo")
		if err := e.client.WorkerSetup(t.Context(), sudo[len(sudo)-1].Stdin); err != nil {
			t.Fatal(err)
		}
	}
	join()
	// Two years on, the certificate that is installed has long expired.
	e.client.Now = func() time.Time { return time.Now().AddDate(2, 0, 0) }
	if err := e.client.checkCert(); err == nil || !strings.Contains(err.Error(), "invite --worker") {
		t.Fatalf("got %v", err)
	}
	old, err := e.client.M.Read(nomadTLS + "/global-client-nomad.pem")
	if err != nil {
		t.Fatal(err)
	}
	e.client.Now = nil
	e.cmds = nil
	join()
	if now, err := e.client.M.Read(nomadTLS + "/global-client-nomad.pem"); err != nil || string(now) == string(old) {
		t.Errorf("the certificate was not replaced: %v", err)
	}
	if !slices.ContainsFunc(e.ran("systemctl"), func(c system.Cmd) bool { return c.Line() == "systemctl restart nomad" }) {
		t.Error("Nomad kept the old certificate")
	}
}

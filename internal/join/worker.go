package join

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lspaya05/nomad-mcp/deploy"
	"github.com/lspaya05/nomad-mcp/internal/invite"
	"github.com/lspaya05/nomad-mcp/internal/system"
)

const (
	// workerDir holds only the record of what was made, which the person's own
	// run reads; it has no secrets.
	workerDir     = "/var/lib/pane-cluster-worker"
	workerFile    = workerDir + "/worker.json"
	workerProgram = "/usr/local/lib/pane-cluster/pane-cluster"
	nomadConfig   = system.NomadDir + "/nomad.hcl"
	nomadTLS      = system.NomadDir + "/tls"
	nomadUnit     = system.NomadUnit

	// The small profile of jobs/go.nomad.hcl needs this much.
	smallJobMB = 4096
	largeJobMB = 16384
	minReserve = 4096
	maxReserve = 8192
)

// workerPlan is what the person's run settles before anything needs root.
type workerPlan struct {
	ReservedMB    int  `json:"reserved_mb"`
	InstallDocker bool `json:"install_docker,omitempty"`
}

// workerRecord is read by the person's run too. Its hashes reveal nothing.
type workerRecord struct {
	Made    bool         `json:"made"` // the Nomad directories are ours
	Owned   system.Owned `json:"owned,omitempty"`
	Expires time.Time    `json:"expires,omitzero"` // of the certificate
}

func (c *Client) workerRecord() (workerRecord, error) {
	var rec workerRecord
	err := c.M.ReadJSON(workerFile, &rec)
	if rec.Owned == nil {
		rec.Owned = system.Owned{}
	}
	return rec, err
}

// reserve is the memory kept from Nomad for Pane: a quarter of the machine,
// between 4 and 8 GB.
func reserve(totalMB int) int {
	return min(max(totalMB/4, minReserve), maxReserve) / 512 * 512
}

func (c *Client) totalMB() (int, error) {
	data, err := c.M.Read("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(data)) {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemTotal:" {
			kb, err := strconv.Atoi(f[1])
			return kb / 1024, err
		}
	}
	return 0, errors.New("/proc/meminfo names no MemTotal")
}

// dockerPackage is the command that installs Docker from the distribution.
func (c *Client) dockerPackage() (name string, args [][]string, ok bool) {
	if _, err := c.M.LookPath("apt-get"); err == nil {
		return "apt-get", [][]string{{"update"}, {"install", "-y", "docker.io"}}, true
	}
	if _, err := c.M.LookPath("dnf"); err == nil {
		return "dnf", [][]string{{"install", "-y", "moby-engine"}}, true
	}
	return "", nil, false
}

// planWorker checks, without root and without changing anything, that this
// computer can run tests.
// nomadThere says why the Nomad found on this computer stops the setup.
func (c *Client) nomadThere(rec workerRecord, found string) error {
	if len(rec.Owned[found]) > 0 {
		return fmt.Errorf("%s was changed since pane-cluster wrote it, so it is not written over; move it away, outside %s, and run the same line again", found, system.NomadDir)
	}
	return fmt.Errorf("Nomad is already here (%s) and pane-cluster did not install it, so it is left alone", found)
}

func (c *Client) planWorker(ctx context.Context) (workerPlan, error) {
	var plan workerPlan
	m := c.M
	if c.Install.GOOS != "linux" {
		return plan, errors.New("only Linux computers run tests")
	}
	if !m.Exists("/run/systemd/system") {
		return plan, errors.New("it does not run systemd")
	}
	controllers, err := m.Read("/sys/fs/cgroup/cgroup.controllers")
	if err != nil || !slices.Contains(strings.Fields(string(controllers)), "memory") {
		return plan, errors.New("its memory cgroup controller is off, so jobs could not be limited")
	}
	total, err := c.totalMB()
	if err != nil {
		return plan, err
	}
	plan.ReservedMB = reserve(total)
	if free := total - plan.ReservedMB; free < smallJobMB {
		return plan, fmt.Errorf("it has %d MB of memory; with %d MB kept for Pane, the smallest test job (%d MB) does not fit", total, plan.ReservedMB, smallJobMB)
	}
	rec, err := c.workerRecord()
	if err != nil {
		return plan, err
	}
	if found := m.ForeignNomad(ctx, rec.Owned, rec.Made); found != "" {
		return plan, c.nomadThere(rec, found)
	}
	fmt.Fprintf(m.Out, "memory: %d MB, of which %d MB stay free for Pane\n", total, plan.ReservedMB)
	if total-plan.ReservedMB < largeJobMB {
		fmt.Fprintln(m.Out, "note: the large profile does not fit on this computer; small does")
	}
	if _, err := m.LookPath("docker"); err != nil {
		name, _, ok := c.dockerPackage()
		if !ok {
			return plan, errors.New("Docker is missing; install it and run this again")
		}
		yes, err := m.Confirm("Docker is missing. Install it from your distribution's packages with " + name + "?")
		if err != nil {
			return plan, err
		}
		if !yes {
			return plan, errors.New("Docker is missing")
		}
		plan.InstallDocker = true
	}
	return plan, nil
}

// workerInput is what the person's run hands to the root run, on stdin.
type workerInput struct {
	Bundle invite.Bundle `json:"bundle"`
	Plan   workerPlan    `json:"plan"`
}

// asRoot runs a program through sudo, which asks for the password at the
// terminal.
func (c *Client) asRoot(ctx context.Context, program string, args ...string) error {
	_, err := c.M.Cmd(ctx, system.Cmd{Name: "sudo", Args: append([]string{program}, args...), Interactive: true})
	return err
}

func (c *Client) setUpWorker(ctx context.Context, b invite.Bundle, plan workerPlan) error {
	data, err := json.Marshal(workerInput{b, plan})
	if err != nil {
		return err
	}
	fmt.Fprintln(c.M.Out, "Setting up the worker needs root: Nomad, its certificate and its service.")
	_, err = c.M.Cmd(ctx, system.Cmd{Name: "sudo", Args: []string{c.Self, "worker-setup"}, Stdin: data, Interactive: true})
	return err
}

// WorkerSetup runs as root. It reads what setUpWorker wrote.
func (c *Client) WorkerSetup(ctx context.Context, input []byte) error {
	var in workerInput
	if err := json.Unmarshal(input, &in); err != nil || !in.Bundle.Worker() {
		return errors.New("worker-setup is run by `join`, not by hand")
	}
	m := c.M
	net, err := m.Tailscale(ctx)
	if err != nil {
		return err
	}
	rec, err := c.workerRecord()
	if err != nil {
		return err
	}
	if found := m.ForeignNomad(ctx, rec.Owned, rec.Made); found != "" {
		return c.nomadThere(rec, found)
	}
	save := func() error { return m.WriteJSON(workerFile, rec, 0o644) }
	rec.Made = true
	if err := save(); err != nil {
		return err
	}
	// First of all, so that whatever fails afterwards, uninstall has its program.
	// A copy that only root can write, for the removal that runs as root.
	self, err := os.ReadFile(c.Self)
	if err != nil {
		return err
	}
	if err := m.Claim(rec.Owned, save, workerProgram, self, 0o755); err != nil {
		return err
	}
	if in.Plan.InstallDocker {
		name, runs, ok := c.dockerPackage()
		if !ok {
			return errors.New("there is no package manager to install Docker with")
		}
		for _, args := range runs {
			if _, err := m.Cmd(ctx, system.Cmd{Name: name, Args: args, Interactive: true}); err != nil {
				return err
			}
		}
	}
	if err := m.InstallNomad(ctx, rec.Owned, save); err != nil {
		return err
	}
	expires, err := system.CertExpiry([]byte(in.Bundle.Cert))
	if err != nil {
		return err
	}
	for name, content := range map[string]string{
		"nomad-agent-ca.pem":          in.Bundle.CA,
		"global-client-nomad.pem":     in.Bundle.Cert,
		"global-client-nomad-key.pem": in.Bundle.Key,
	} {
		if err := m.Claim(rec.Owned, save, nomadTLS+"/"+name, []byte(content), 0o600); err != nil {
			return err
		}
	}
	config := strings.NewReplacer(
		"WORKER_TAILNET_IP", net.IP,
		"PI_TAILNET_IP:4647", in.Bundle.Server,
		"memory = 8192", "memory = "+strconv.Itoa(in.Plan.ReservedMB),
	).Replace(deploy.NomadClient)
	if err := m.Claim(rec.Owned, save, nomadConfig, []byte(config), 0o600); err != nil {
		return err
	}
	if err := m.Mkdir(system.NomadData+"/data", 0o700); err != nil {
		return err
	}
	if err := m.Claim(rec.Owned, save, nomadUnit, []byte(deploy.NomadService), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"enable", "--now", "docker"}, {"daemon-reload"}, {"enable", "nomad"}, {"restart", "nomad"}} {
		if _, err := m.Do(ctx, "systemctl", args...); err != nil {
			return err
		}
	}
	// Recorded once Nomad runs with it, which is what doctor reports.
	rec.Expires = expires
	return save()
}

// WorkerRemove runs as root and removes what WorkerSetup created. Docker stays:
// other things may use it by now.
func (c *Client) WorkerRemove(ctx context.Context) error {
	m := c.M
	rec, err := c.workerRecord()
	if err != nil {
		return err
	}
	if !rec.Made {
		return nil
	}
	// Looked at while our own files are still there to be told apart.
	foreign := m.ForeignNomad(ctx, rec.Owned, true)
	ourUnit := m.Owns(rec.Owned, nomadUnit)
	if ourUnit {
		if _, err := m.Do(ctx, "systemctl", "disable", "--now", "nomad"); err != nil {
			return err
		}
	}
	for _, p := range []string{nomadUnit, system.NomadBinary, workerProgram} {
		if err := m.Release(rec.Owned, p); err != nil {
			return err
		}
	}
	if ourUnit {
		if _, err := m.Do(ctx, "systemctl", "daemon-reload"); err != nil {
			return err
		}
	}
	if foreign == "" {
		if err := m.Remove(system.NomadDir, system.NomadData); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(m.Out, "kept, because there is a Nomad that pane-cluster did not make (%s): %s and %s\n", foreign, system.NomadDir, system.NomadData)
	}
	if err := m.Remove(workerDir); err != nil {
		return err
	}
	fmt.Fprintln(m.Out, "the worker was removed; Docker and the runner image were left")
	return nil
}

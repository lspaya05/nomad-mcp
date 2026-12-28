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
	nomadConfig   = "/etc/nomad.d/nomad.hcl"
	nomadTLS      = "/etc/nomad.d/tls"
	nomadUnit     = "/etc/systemd/system/nomad.service"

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

type workerRecord struct {
	Made bool `json:"made"`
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
	var rec workerRecord
	if err := m.ReadJSON(workerFile, &rec); err != nil {
		return plan, err
	}
	if !rec.Made {
		if found := m.ForeignNomad(ctx); found != "" {
			return plan, fmt.Errorf("Nomad is already here (%s) and pane-cluster did not install it, so it is left alone", found)
		}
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
	var rec workerRecord
	if err := m.ReadJSON(workerFile, &rec); err != nil {
		return err
	}
	if !rec.Made {
		if found := m.ForeignNomad(ctx); found != "" {
			return fmt.Errorf("Nomad is already here (%s), so it is left alone", found)
		}
		if err := m.WriteJSON(workerFile, workerRecord{Made: true}, 0o644); err != nil {
			return err
		}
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
	if err := m.InstallNomad(ctx); err != nil {
		return err
	}
	self, err := os.ReadFile(c.Self)
	if err != nil {
		return err
	}
	// A copy that only root can write, for the removal that runs as root.
	if err := m.Write(workerProgram, self, 0o755); err != nil {
		return err
	}
	for name, content := range map[string]string{
		"nomad-agent-ca.pem":          in.Bundle.CA,
		"global-client-nomad.pem":     in.Bundle.Cert,
		"global-client-nomad-key.pem": in.Bundle.Key,
	} {
		if err := m.Write(nomadTLS+"/"+name, []byte(content), 0o600); err != nil {
			return err
		}
	}
	config := strings.NewReplacer(
		"WORKER_TAILNET_IP", net.IP,
		"PI_TAILNET_IP:4647", in.Bundle.Server,
		"memory = 8192", "memory = "+strconv.Itoa(in.Plan.ReservedMB),
	).Replace(deploy.NomadClient)
	if err := m.Write(nomadConfig, []byte(config), 0o600); err != nil {
		return err
	}
	if err := os.MkdirAll(m.Path("/opt/nomad/data"), 0o700); err != nil {
		return err
	}
	if err := m.Write(nomadUnit, []byte(deploy.NomadService), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"enable", "--now", "docker"}, {"daemon-reload"}, {"enable", "nomad"}, {"restart", "nomad"}} {
		if _, err := m.Do(ctx, "systemctl", args...); err != nil {
			return err
		}
	}
	return nil
}

// WorkerRemove runs as root and removes what WorkerSetup created. Docker stays:
// other things may use it by now.
func (c *Client) WorkerRemove(ctx context.Context) error {
	m := c.M
	var rec workerRecord
	if err := m.ReadJSON(workerFile, &rec); err != nil {
		return err
	}
	if !rec.Made {
		return nil
	}
	if m.Exists(nomadUnit) {
		if _, err := m.Do(ctx, "systemctl", "disable", "--now", "nomad"); err != nil {
			return err
		}
		if err := m.Remove(nomadUnit); err != nil {
			return err
		}
		if _, err := m.Do(ctx, "systemctl", "daemon-reload"); err != nil {
			return err
		}
	}
	if err := m.Remove("/etc/nomad.d", "/opt/nomad", system.NomadBinary, workerProgram, workerDir); err != nil {
		return err
	}
	fmt.Fprintln(m.Out, "the worker was removed; Docker and the runner image were left")
	return nil
}

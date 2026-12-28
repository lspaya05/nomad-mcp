package hubsetup

// An upgrade never stops the hub. It records the release it is moving to, copies
// the database while the old hub runs, replaces what the release carries, and
// restarts the hub last. Killed anywhere, systemd still runs the old hub, or
// after a reboot whatever program is installed, and the same line finishes.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lspaya05/nomad-mcp/deploy"
	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/system"
)

// upgraded are the steps that put what a release carries on the machine. Each
// writes only its own files and keeps what it made before: certificates, tokens,
// the Nomad server's config, clients and history.
var upgraded = []string{"program", "nomad", "certificates", "server", "policy", "jobs", "service"}

// adopt counts the hub program as ours when it is this very program, as after an
// upgrade by hand.
func (s *Setup) adopt(rec *record) error {
	if !rec.Made[madeHub] {
		return nil
	}
	data, err := os.ReadFile(s.Self)
	if err != nil {
		return err
	}
	return s.M.Adopt(rec.Owned, hubBinary, data)
}

// move is what a line from another release has to do to the hub on this machine.
type move struct {
	hub    bool // there is a hub or its database, not only a setup begun
	agreed bool // the person said yes to this release before
	copy   bool // the database is still to be copied
}

// startMove notices that the line comes from another release than the one that
// setup last began to put here, or that a move was interrupted. It changes rec
// only in memory: nothing is recorded before the checks and the question.
func (s *Setup) startMove(rec *record) (*move, error) {
	if rec.Version == "" {
		return nil, nil
	}
	if contract.ValidateVersion(s.Version) == nil && contract.CompareVersions(s.Version, rec.Version) < 0 {
		return nil, fmt.Errorf("nothing was changed: this line is from %s, older than %s, which was being set up or has run here; an older hub cannot read a newer database. Paste the line from %[2]s or newer", s.Version, rec.Version)
	}
	self, err := os.ReadFile(s.Self)
	if err != nil {
		return nil, err
	}
	installed, err := s.M.Read(hubBinary)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	same := err == nil && string(installed) == string(self)
	if !rec.Upgrading && rec.Version == s.Version && (same || !rec.Done["program"]) {
		return nil, nil
	}
	mv := &move{
		hub:    s.M.Exists(hubUnit) || s.M.Exists(dataDir+"/hub.db"),
		agreed: rec.Upgrading && rec.Version == s.Version,
		// Once this program is installed it may have run and changed the database,
		// so the copy made before is the one to keep.
		copy: !(rec.Copied == s.Version && same),
	}
	// A running Nomad takes a new program or unit only when restarted.
	if unit, err := s.M.Read(nomadUnit); s.M.Owns(rec.Owned, nomadUnit) && (rec.Nomad != system.NomadVersion || err != nil || string(unit) != deploy.NomadService) {
		rec.NomadRestart = true
	}
	rec.Upgrading, rec.Version = mv.hub, s.Version
	for _, step := range upgraded {
		// Nomad is downloaded only for another version.
		if step == "nomad" && rec.Nomad == system.NomadVersion {
			continue
		}
		delete(rec.Done, step)
	}
	return mv, nil
}

func backupDir(version string) string { return rootDir + "/before-" + version }

// copyDatabase puts a copy of the database, as it is now, in root's directory.
// The hub may be running. The hub's user makes the copy, because root opening the
// database could lock the hub out, and with this program, because the installed
// one is older.
func (s *Setup) copyDatabase(ctx context.Context) error {
	if !s.M.Exists(dataDir + "/hub.db") {
		return nil
	}
	data, err := os.ReadFile(s.Self)
	if err != nil {
		return err
	}
	// A run that was killed left its folder behind.
	old, err := filepath.Glob(s.M.Path("/tmp") + "/pane-cluster-copy-*")
	if err != nil {
		return err
	}
	for _, dir := range old {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp(s.M.Path("/tmp"), "pane-cluster-copy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// The hub's user cannot read the folder that this program was downloaded to.
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	program := dir + "/pane-cluster-hub"
	if err := os.WriteFile(program, data, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(program, 0o755); err != nil {
		return err
	}
	out, err := s.M.Cmd(ctx, system.Cmd{Name: "runuser", Dir: "/",
		Args: []string{"-u", serviceUsr, "--", program, "db-copy", "-data", s.M.Path(dataDir)}})
	if err != nil {
		return err
	}
	// Nothing of an earlier try may stay beside the new copy.
	backup := backupDir(s.Version)
	if err := s.M.Remove(backup); err != nil {
		return err
	}
	return s.M.Write(backup+"/hub.db", out, 0o600)
}

// hubPID is the process systemd runs as the hub, "0" for none.
func (s *Setup) hubPID(ctx context.Context) (string, error) {
	out, err := s.M.Do(ctx, "systemctl", "show", "--property=MainPID", "--value", "pane-cluster-hub")
	pid := strings.TrimSpace(string(out))
	if err == nil && pid == "" {
		err = errors.New("systemctl names no MainPID for the hub")
	}
	return pid, err
}

// runsSelf reports whether the process runs this program.
func (s *Setup) runsSelf(pid string) (bool, error) {
	running, err := s.M.Read("/proc/" + pid + "/exe")
	if err != nil {
		return false, err
	}
	self, err := os.ReadFile(s.Self)
	return string(running) == string(self), err
}

// runningHub says which hub systemd runs now.
func (s *Setup) runningHub(ctx context.Context) string {
	const unknown = "Check the hub with: sudo pane-cluster-hub doctor"
	pid, err := s.hubPID(ctx)
	if err != nil {
		return unknown
	}
	if pid == "0" {
		return "The hub is not running."
	}
	ours, err := s.runsSelf(pid)
	if err != nil {
		return unknown
	}
	if ours {
		return "The new hub (" + s.Version + ") is running."
	}
	return "The old hub is still running."
}

// serverConfig is the Nomad server's config as this release writes it.
func serverConfig(ip, gossipKey string) string {
	return strings.NewReplacer("PI_TAILNET_IP", ip, "GOSSIP_KEY", gossipKey).Replace(deploy.NomadServer)
}

var gossipLine = regexp.MustCompile(`(?m)^\s*encrypt\s*=\s*"([^"]*)"`)

// keptConfig says that a move leaves the Nomad server's config, and whether this
// release would have written another one.
func (s *Setup) keptConfig(ip string) {
	path := nomadDir + "/nomad.hcl"
	data, err := s.M.Read(path)
	if err != nil {
		return
	}
	fmt.Fprintln(s.M.Out, path, "is kept as it is.")
	if m := gossipLine.FindSubmatch(data); m == nil || string(data) != serverConfig(ip, string(m[1])) {
		fmt.Fprintln(s.M.Out, "note: this release's Nomad server config differs from the one kept, so any new server setting in it is not applied.")
	}
}

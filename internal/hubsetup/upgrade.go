package hubsetup

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/lspaya05/nomad-mcp/deploy"
	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/system"
)

// upgraded are the steps that put what a release carries on the machine. Each
// writes only its own files and keeps what it made before: certificates, tokens,
// the Nomad server's config, clients and history.
var upgraded = []string{"program", "nomad", "server", "policy", "jobs", "service"}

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

// startUpgrade notices that the line comes from another release than the one on
// this machine. It copies the database and marks the steps to run again.
func (s *Setup) startUpgrade(ctx context.Context, rec *record, yes bool) error {
	if !rec.Done["program"] {
		return nil
	}
	older := rec.Version != "" && contract.ValidateVersion(s.Version) == nil && contract.CompareVersions(s.Version, rec.Version) < 0
	installed, err := s.M.Read(hubBinary)
	if err != nil {
		return err
	}
	self, err := os.ReadFile(s.Self)
	if err != nil {
		return err
	}
	if string(installed) == string(self) && (rec.Version == "" || rec.Version == s.Version) {
		return nil
	}
	if older {
		return fmt.Errorf("nothing was changed: this line is from %s and the hub has run %s; an older hub cannot read a newer database", s.Version, rec.Version)
	}
	// The same checks as for a first setup: nothing changed by hand is replaced.
	if _, err := s.check(ctx, rec); err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	backup := rootDir + "/before-" + s.Version
	if !yes {
		ok, err := s.M.Confirm("Upgrade the hub to " + s.Version + "? It stops while the database is copied to " + backup + ".")
		if err != nil || !ok {
			return errors.Join(errors.New("nothing was changed"), err)
		}
	}
	if s.M.Owns(rec.Owned, hubUnit) {
		if _, err := s.M.Do(ctx, "systemctl", "stop", "pane-cluster-hub"); err != nil {
			return err
		}
	}
	for _, name := range []string{"hub.db", "hub.db-wal", "hub.db-shm"} {
		if !s.M.Exists(dataDir + "/" + name) {
			continue
		}
		data, err := s.M.Read(dataDir + "/" + name)
		if err != nil {
			return err
		}
		if err := s.M.Write(backup+"/"+name, data, 0o600); err != nil {
			return err
		}
	}
	// A running Nomad takes a new program or unit only when restarted.
	if unit, err := s.M.Read(nomadUnit); rec.Done["server"] && (rec.Nomad != system.NomadVersion || err != nil || string(unit) != deploy.NomadService) {
		rec.NomadRestart = true
	}
	rec.Upgrading = rec.Done["bridge"]
	rec.Version = s.Version
	for _, step := range upgraded {
		// Nomad is downloaded and restarted only for another version or unit.
		if step == "nomad" && rec.Nomad == system.NomadVersion {
			continue
		}
		delete(rec.Done, step)
	}
	return s.save(*rec)
}

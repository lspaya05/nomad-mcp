package hubsetup

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lspaya05/nomad-mcp/internal/system"
)

// Uninstall removes what setup created. Run history and certificates stay
// unless the person says to delete them, or deleteData is set, and so does the
// hub program, which deletes them later. yes skips the question whether to
// uninstall, and answers the other with deleteData.
func (s *Setup) Uninstall(ctx context.Context, yes, deleteData bool) error {
	rec, err := s.load()
	if err != nil {
		return err
	}
	if len(rec.Made) == 0 {
		return errors.New("setup created nothing on this machine")
	}
	fmt.Fprintln(s.M.Out, "This removes the hub, its services, its `tailscale serve` route on port "+servePort+" and this machine's bridge.")
	if !yes {
		ok, err := s.M.Confirm("Uninstall?")
		if err != nil || !ok {
			return errors.Join(errors.New("nothing was changed"), err)
		}
		if !deleteData {
			if deleteData, err = s.M.Confirm("Also delete the run history and the certificates? This cannot be undone."); err != nil {
				return err
			}
		}
	}
	m := s.M
	if err := s.adopt(&rec); err != nil {
		return err
	}
	// A service that stays because its unit was changed still uses the data.
	if deleteData {
		for _, unit := range []string{hubUnit, nomadUnit} {
			if m.Changed(rec.Owned, unit) || unit == hubUnit && m.Exists(unit) && !m.Owns(rec.Owned, unit) {
				return fmt.Errorf("nothing was changed: %s was changed since setup wrote it, so its service would be left using the data; disable the service, remove that file and run this again", unit)
			}
		}
	}

	if rec.Made[madeBridge] {
		launcher := rec.Home + "/.local/share/pane-cluster/bin/pane-cluster"
		// Only the bridge that setup's join put there; join leaves this file.
		if m.Exists(rec.Home+"/.config/pane-cluster/join.json") && m.Exists(launcher) {
			if err := s.asPerson(ctx, &rec, m.Path(launcher), "uninstall"); err != nil {
				return err
			}
		}
		// A tab that still runs the bridge keeps it, for a later uninstall.
		if !m.Exists(launcher) {
			delete(rec.Made, madeBridge)
		}
	}
	if rec.Made[madeLinger] {
		if _, err := m.Do(ctx, "loginctl", "disable-linger", rec.Person); err != nil {
			return err
		}
		delete(rec.Made, madeLinger)
	}
	if rec.Made[madeServe] {
		// Only our route, and only while the port still leads to the hub.
		use, err := s.serving(ctx)
		if err != nil {
			return err
		}
		if use == proxy {
			if _, err := m.Do(ctx, "tailscale", "serve", "--https="+servePort, "off"); err != nil {
				return err
			}
		}
		delete(rec.Made, madeServe)
	}
	// The folders that the record says we made, noted before it forgets.
	hubDirs := rec.Made[madeHub] || rec.Made[madeData] || rec.Made[madeCerts]
	nomadDirs := rec.Made[madeNomad] || rec.Made[madeCerts] || rec.Made[madeData]
	// Looked at while our own files are still there to be told apart.
	foreign := m.ForeignNomad(ctx, rec.Owned, nomadDirs)
	for _, service := range []struct{ name, unit string }{{"pane-cluster-hub", hubUnit}, {"nomad", nomadUnit}} {
		if err := s.removeService(ctx, &rec, service.name, service.unit); err != nil {
			return err
		}
	}
	if err := m.Release(rec.Owned, system.NomadBinary); err != nil {
		return err
	}
	delete(rec.Made, madeNomad)
	delete(rec.Made, madeHub)
	rec.Done, rec.Renewing, rec.Upgrading = map[string]bool{}, false, false
	// The folders stay ours while something is kept in them.
	if err := s.save(rec); err != nil {
		return err
	}
	if !deleteData {
		fmt.Fprintf(m.Out, "kept: the run history in %s and %s, the certificates in %s and %s\n"+
			"To delete them: sudo pane-cluster-hub uninstall --delete-data\n", dataDir, nomadData, caDir, nomadDir)
		return nil
	}

	var paths []string
	if hubDirs {
		paths = append(paths, configDir)
	}
	if rec.Made[madeData] {
		paths = append(paths, dataDir)
	}
	switch {
	case !nomadDirs:
	case foreign == "":
		paths = append(paths, nomadDir, nomadData)
	default:
		fmt.Fprintf(m.Out, "kept, because there is a Nomad that setup did not make (%s): %s and %s\n", foreign, nomadDir, nomadData)
	}
	if err := m.Remove(paths...); err != nil {
		return err
	}
	if _, ours := s.serviceUser(ctx); ours {
		if _, err := m.Do(ctx, "userdel", serviceUsr); err != nil {
			return err
		}
	}
	if err := m.Release(rec.Owned, hubBinary); err != nil {
		return err
	}
	if err := m.Remove(rootDir); err != nil {
		return err
	}
	fmt.Fprintln(m.Out, "uninstalled. Workers keep their Nomad client until `pane-cluster uninstall` is run on each.")
	return nil
}

// removeService stops and removes a service only while its unit is ours.
func (s *Setup) removeService(ctx context.Context, rec *record, name, unit string) error {
	ours := s.M.Owns(rec.Owned, unit)
	if ours {
		if _, err := s.M.Do(ctx, "systemctl", "disable", "--now", name); err != nil {
			return err
		}
	}
	if err := s.M.Release(rec.Owned, unit); err != nil {
		return err
	}
	if !ours {
		return nil
	}
	_, err := s.M.Do(ctx, "systemctl", "daemon-reload")
	return err
}

// Doctor reports what works, one line each, and fails if anything does not.
func (s *Setup) Doctor(ctx context.Context) error {
	rec, err := s.load()
	if err != nil {
		return err
	}
	failed := false
	report := func(what string, err error) {
		if err != nil {
			failed = true
			fmt.Fprintf(s.M.Out, "FAIL %s: %v\n", what, err)
			return
		}
		fmt.Fprintln(s.M.Out, "ok  ", what)
	}
	var missing []string
	for _, st := range s.steps(new(Release)) {
		if !rec.Done[st.name] {
			missing = append(missing, st.name)
		}
	}
	if len(missing) > 0 {
		report("setup", errors.New("not finished: "+strings.Join(missing, ", ")))
	} else {
		report("setup", nil)
	}
	for _, unit := range []string{"nomad", "pane-cluster-hub"} {
		_, err := s.M.Do(ctx, "systemctl", "is-active", unit)
		report("service "+unit, err)
	}
	net, err := s.M.Tailscale(ctx)
	if err == nil && !net.HTTPS {
		err = errors.New("HTTPS certificates are off: " + httpsHelp)
	}
	report("tailscale", err)
	use, err := s.serving(ctx)
	if err == nil && use != proxy {
		err = fmt.Errorf("port %s does not lead to the hub", servePort)
	}
	report("tailscale serve", err)
	for _, job := range []string{"go-small", "go-large"} {
		_, err := s.management(ctx, "job", "status", "-namespace=pane-cluster", job)
		report("job "+job, err)
	}
	report("certificates", s.checkCerts(ctx))
	if failed {
		return errors.New("something does not work")
	}
	return nil
}

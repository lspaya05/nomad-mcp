package hubsetup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/lspaya05/nomad-mcp/internal/system"
)

// Uninstall removes what setup created. Run history and certificates stay
// unless the person says to delete them, or deleteData is set. yes skips the
// question whether to uninstall, and answers the other with deleteData.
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

	if rec.Made[madeBridge] {
		launcher := rec.Home + "/.local/share/pane-cluster/bin/pane-cluster"
		if m.Exists(launcher) {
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
	if rec.Made[madeHub] {
		if err := s.removeService(ctx, "pane-cluster-hub", hubUnit); err != nil {
			return err
		}
		if err := m.Remove(hubBinary); err != nil {
			return err
		}
	}
	if rec.Made[madeNomad] {
		if err := s.removeService(ctx, "nomad", nomadUnit); err != nil {
			return err
		}
		if err := m.Remove(system.NomadBinary); err != nil {
			return err
		}
	}
	rec.Done = map[string]bool{}
	if err := s.save(rec); err != nil {
		return err
	}
	if !deleteData {
		fmt.Fprintf(m.Out, "kept: the run history in %s and %s, the certificates in %s and %s\n", dataDir, nomadData, caDir, nomadDir)
		return nil
	}
	var paths []string
	if rec.Made[madeData] {
		paths = append(paths, dataDir)
	}
	if rec.Made[madeCerts] || rec.Made[madeNomad] {
		paths = append(paths, configDir, nomadDir, nomadData)
	}
	if err := m.Remove(paths...); err != nil {
		return err
	}
	if rec.Made[madeUser] {
		if _, err := m.Do(ctx, "getent", "passwd", serviceUsr); err == nil {
			if _, err := m.Do(ctx, "userdel", serviceUsr); err != nil {
				return err
			}
		}
	}
	if err := m.Remove(rootDir); err != nil {
		return err
	}
	fmt.Fprintln(m.Out, "uninstalled. Workers keep their Nomad client until `pane-cluster uninstall` is run on each.")
	return nil
}

func (s *Setup) removeService(ctx context.Context, name, unit string) error {
	if !s.M.Exists(unit) {
		return nil
	}
	if _, err := s.M.Do(ctx, "systemctl", "disable", "--now", name); err != nil {
		return err
	}
	if err := os.Remove(s.M.Path(unit)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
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
	end, err := s.expiry()
	if err == nil && end.Sub(s.Now()).Hours() < 30*24 {
		err = fmt.Errorf("they stop working on %s; see docs/manual-setup.md, Certificates", end.Format("2006-01-02"))
	}
	report("certificates", err)
	if failed {
		return errors.New("something does not work")
	}
	return nil
}

package hubsetup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/hub"
	"github.com/lspaya05/nomad-mcp/internal/system"
)

// leaves are the certificates that upkeep renews. They last a year; the CA lasts
// five.
var leaves = []string{"global-server-nomad", "global-cli-nomad"}

const caCert = caDir + "/nomad-agent-ca.pem"

func (s *Setup) certExpiry(path string) (time.Time, error) {
	data, err := s.M.Read(path)
	if err != nil {
		return time.Time{}, err
	}
	end, err := system.CertExpiry(data)
	if err != nil {
		return end, fmt.Errorf("%s: %w", path, err)
	}
	return end, nil
}

func (s *Setup) due(end time.Time) bool { return end.Sub(s.Now()) <= system.WarnBefore }

const renewedNote = "The hub has new certificates. A worker gets its own with a new line: sudo pane-cluster-hub invite --worker"

// dueLeaves are the renewable certificates that have expired or are about to.
func (s *Setup) dueLeaves() []string {
	var old []string
	for _, name := range leaves {
		// A missing one is an interrupted renewal, which Renewing covers.
		end, err := s.certExpiry(caDir + "/" + name + ".pem")
		if err == nil && s.due(end) {
			old = append(old, name)
		}
	}
	return old
}

// upkeep is what running the setup line on a finished hub does: nothing, unless
// the certificates are about to stop working.
func (s *Setup) upkeep(ctx context.Context, rec *record, yes bool) error {
	if len(s.dueLeaves()) == 0 && !rec.Renewing {
		fmt.Fprintln(s.M.Out, "The hub is already set up; nothing was changed.\nFor a line to paste on another computer: sudo pane-cluster-hub invite")
		return nil
	}
	if end, err := s.certExpiry(caCert); err != nil {
		return err
	} else if s.due(end) {
		return fmt.Errorf("the certificate authority itself stops working on %s; uninstall with --delete-data and set up again", end.Format(time.DateOnly))
	}
	if !yes {
		ok, err := s.M.Confirm("The hub's certificates are about to expire. Make new ones and restart Nomad and the hub?")
		if err != nil || !ok {
			return errors.Join(errors.New("nothing was changed"), err)
		}
	}
	rec.Renewing = true
	if err := s.save(*rec); err != nil {
		return err
	}
	if err := s.certificates(ctx, rec); err != nil {
		return err
	}
	if err := s.serverCerts(rec); err != nil {
		return err
	}
	if err := s.hubCerts(ctx, rec); err != nil {
		return err
	}
	_, err := s.M.Do(ctx, "systemctl", "restart", "nomad")
	if err == nil {
		err = s.restartHub(ctx)
	}
	if err != nil {
		return fmt.Errorf("%w\nRun the same line again; it continues from here", err)
	}
	rec.Renewing, rec.NomadRestart = false, false
	if err := s.save(*rec); err != nil {
		return err
	}
	fmt.Fprintln(s.M.Out, renewedNote)
	return nil
}

// workerCerts asks the hub's user for the certificates the workers hold.
func (s *Setup) workerCerts(ctx context.Context) ([]hub.Cert, error) {
	out, err := s.M.Cmd(ctx, system.Cmd{Name: "runuser", Dir: "/",
		Args: []string{"-u", serviceUsr, "--", s.M.Path(hubBinary), "cert-list", "-data", s.M.Path(dataDir)}})
	if err != nil {
		return nil, err
	}
	var certs []hub.Cert
	return certs, json.Unmarshal(out, &certs)
}

// checkCerts is doctor's view of every certificate of the cluster.
func (s *Setup) checkCerts(ctx context.Context) error {
	var problems []error
	paths := []string{caCert}
	for _, name := range leaves {
		paths = append(paths, caDir+"/"+name+".pem")
	}
	for _, path := range paths {
		end, err := s.certExpiry(path)
		if err == nil && s.due(end) {
			fix := "run the setup line again, or `sudo pane-cluster-hub setup`"
			if path == caCert {
				fix = "uninstall with --delete-data and set up again"
			}
			err = fmt.Errorf("%s stops working on %s; %s", path, end.Format(time.DateOnly), fix)
		}
		problems = append(problems, err)
	}
	workers, err := s.workerCerts(ctx)
	problems = append(problems, err)
	for _, w := range workers {
		if s.due(w.Expires) {
			problems = append(problems, fmt.Errorf("worker %s (%s) stops working on %s; run `sudo pane-cluster-hub invite --worker` and paste the line there, or `client revoke` it if it is gone",
				w.Host, w.Client, w.Expires.Format(time.DateOnly)))
		}
	}
	return errors.Join(problems...)
}

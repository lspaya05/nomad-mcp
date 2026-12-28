// Package hubsetup does on the Pi what docs/manual-setup.md describes by hand,
// makes invites, and removes what it created.
//
// The ownership rule, which package join follows too: a file or unit is ours
// only while it holds what our record says we wrote, a folder or route only
// while the record says we made it, and the service user only while it carries
// our comment; anything else is never overwritten or deleted.
package hubsetup

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lspaya05/nomad-mcp/deploy"
	"github.com/lspaya05/nomad-mcp/internal/system"
	"github.com/lspaya05/nomad-mcp/jobs"
)

// Where setup puts things.
const (
	// rootDir is readable by root only: the CA key and the management token are
	// here, so neither the hub service nor the person's user can read them.
	rootDir    = "/var/lib/pane-cluster-root"
	recordFile = rootDir + "/setup.json"
	caDir      = rootDir + "/ca"
	mgmtToken  = rootDir + "/management.token"

	hubBinary  = "/usr/local/bin/pane-cluster-hub"
	userNote   = "pane-cluster hub made by setup"
	configDir  = "/etc/pane-cluster-hub"
	dataDir    = "/var/lib/pane-cluster-hub"
	hubUnit    = "/etc/systemd/system/pane-cluster-hub.service"
	nomadUnit  = system.NomadUnit
	nomadDir   = system.NomadDir
	nomadData  = system.NomadData
	serviceUsr = "pane-cluster"

	hubPort   = "8780"
	servePort = "8444"
	proxy     = "http://127.0.0.1:" + hubPort

	httpsHelp = "https://login.tailscale.com/admin/dns"
)

// Release is the verified release this program is part of.
type Release interface {
	RunnerImage() string
	// Check reports whether the file is the release's build of program.
	Check(program, path string) error
	// Package writes what `pane-cluster install` needs into dir and returns the
	// bridge program in it.
	Package(ctx context.Context, dir string) (string, error)
}

// Setup is the machine that becomes the hub.
type Setup struct {
	M *system.Machine
	// Person is the user who ran the command, from SUDO_USER.
	Person string
	// Self is this program, which setup installs as the hub.
	Self string
	// Version is this program's release.
	Version string
	// Release fetches the release this program claims to be.
	Release func(context.Context) (Release, error)
	// PortFree reports whether nothing listens on a TCP address.
	PortFree func(addr string) bool
	Now      func() time.Time

	// fail lets tests abandon a step where a crash would.
	fail func(point string) error
}

// record is what setup created and finished. It is written before a thing is
// created, so that a rerun knows its own work and uninstall removes nothing else.
type record struct {
	Person string          `json:"person,omitempty"`
	Home   string          `json:"home,omitempty"`
	UID    int             `json:"uid,omitempty"`
	Host   string          `json:"host,omitempty"`
	IP     string          `json:"ip,omitempty"`
	Made   map[string]bool `json:"made,omitempty"`
	Done   map[string]bool `json:"done,omitempty"`
	Owned  system.Owned    `json:"owned,omitempty"`
	// Renewing means new certificates are not yet in place everywhere.
	Renewing bool `json:"renewing,omitempty"`
	// Version is the newest release that setup began to put here, and Nomad the
	// version of Nomad. Upgrading means a hub is moving to Version, and Copied is
	// the release before which the database was last copied.
	Version   string `json:"version,omitempty"`
	Nomad     string `json:"nomad,omitempty"`
	Upgrading bool   `json:"upgrading,omitempty"`
	Copied    string `json:"copied,omitempty"`
	// NomadRestart means a running Nomad has not yet taken a new program or unit.
	NomadRestart bool `json:"nomad_restart,omitempty"`
}

// The things in record.Made.
const (
	madeUser   = "user"
	madeNomad  = "nomad"
	madeHub    = "hub"
	madeCerts  = "certificates"
	madeData   = "history"
	madeServe  = "serve"
	madeLinger = "linger"
	madeBridge = "bridge"
)

func (s *Setup) load() (record, error) {
	var r record
	err := s.M.ReadJSON(recordFile, &r)
	if r.Made == nil {
		r.Made = map[string]bool{}
	}
	if r.Done == nil {
		r.Done = map[string]bool{}
	}
	if r.Owned == nil {
		r.Owned = system.Owned{}
	}
	return r, err
}

func (s *Setup) save(r record) error {
	if err := os.MkdirAll(s.M.Path(rootDir), 0o700); err != nil {
		return err
	}
	return s.M.WriteJSON(recordFile, r, 0o600)
}

type step struct {
	name, about string
	made        []string
	run         func(context.Context, *record) error
}

// steps are in the order they run.
func (s *Setup) steps(rel *Release) []step {
	return []step{
		{"user", "the system user " + serviceUsr, []string{madeUser}, s.user},
		{"nomad", "Nomad " + system.NomadVersion + " at " + system.NomadBinary, []string{madeNomad},
			func(ctx context.Context, r *record) error {
				if err := s.M.InstallNomad(ctx, r.Owned, s.saver(r)); err != nil {
					return err
				}
				r.Nomad = system.NomadVersion
				return nil
			}},
		{"program", "the hub program at " + hubBinary, []string{madeHub},
			func(_ context.Context, r *record) error {
				data, err := os.ReadFile(s.Self)
				if err != nil {
					return err
				}
				return s.claim(r, hubBinary, data, 0o755)
			}},
		{"certificates", "a certificate authority in " + caDir + " and the server's certificates", []string{madeCerts}, s.certificates},
		{"server", "the Nomad server: " + nomadDir + ", " + nomadData + " and the service nomad", []string{madeNomad}, s.server},
		{"acl", "Nomad access control and a management token readable only by root", nil, s.acl},
		{"policy", "the Nomad namespace, policy and the hub's token", []string{madeHub}, s.policy},
		{"jobs", "the test jobs", nil, func(ctx context.Context, _ *record) error { return s.jobs(ctx, (*rel).RunnerImage()) }},
		{"service", "the hub: " + configDir + ", " + dataDir + " and the service pane-cluster-hub", []string{madeHub, madeData}, s.service},
		{"serve", "`tailscale serve` on port " + servePort + ", reachable from your tailnet only", []string{madeServe},
			func(ctx context.Context, _ *record) error {
				_, err := s.M.Do(ctx, "tailscale", "serve", "--bg", "--https="+servePort, proxy)
				return err
			}},
		{"linger", "lingering for your user, so that updates run while you are logged out", nil, s.linger},
		{"bridge", "the bridge on this machine, registered with Claude Code and Codex for your user", []string{madeBridge},
			func(ctx context.Context, r *record) error { return s.bridge(ctx, r, *rel) }},
	}
}

// Run sets the hub up, or continues where an earlier run failed. yes skips the
// question.
func (s *Setup) Run(ctx context.Context, yes bool) error {
	rec, err := s.load()
	if err != nil {
		return err
	}
	if err := s.adopt(&rec); err != nil {
		return err
	}
	begun := rec.Upgrading
	mv, err := s.startMove(&rec)
	if err != nil {
		return err
	}
	var rel Release
	steps := s.steps(&rel)
	var todo []step
	for _, st := range steps {
		if !rec.Done[st.name] {
			todo = append(todo, st)
		}
	}
	if len(todo) == 0 {
		return s.upkeep(ctx, &rec, yes)
	}
	if rel, err = s.check(ctx, &rec); err != nil {
		// An upgrade cut off earlier has replaced things already.
		if begun {
			return fmt.Errorf("the upgrade is not finished: %w\n%s Fix this and run the same line again; it continues from here",
				err, s.runningHub(context.WithoutCancel(ctx)))
		}
		return fmt.Errorf("nothing was changed: %w", err)
	}
	upgrade := mv != nil && mv.hub
	finished := rec.Done["bridge"]
	if upgrade {
		fmt.Fprintln(s.M.Out, "This will replace:")
	} else {
		fmt.Fprintln(s.M.Out, "This will create:")
	}
	for _, st := range todo {
		fmt.Fprintln(s.M.Out, "  -", st.about)
	}
	if mv != nil {
		s.keptConfig(rec.IP)
		if len(s.dueLeaves()) > 0 || rec.Renewing {
			fmt.Fprintln(s.M.Out, "The hub's certificates have expired or are about to, so new ones are made and Nomad restarts.")
		}
	}
	fmt.Fprintln(s.M.Out, "Other `tailscale serve` ports, Pane and Docker are not touched.")
	question := "Continue?"
	if upgrade {
		if mv.copy {
			fmt.Fprintln(s.M.Out, "The database is first copied to "+backupDir(s.Version)+". The hub keeps running until it is restarted at the end.")
		}
		question = "Upgrade the hub to " + s.Version + "?"
		yes = yes || mv.agreed
	}
	if !yes {
		ok, err := s.M.Confirm(question)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("nothing was changed")
		}
	}
	// stopped adds, on an upgrade, which hub is left running.
	stopped := func(what string, err error) error {
		state := ""
		// A hub that keeps exiting can have a process when it is looked at.
		if upgrade && !errors.Is(err, errHubExits) {
			state = s.runningHub(context.WithoutCancel(ctx)) + " "
		}
		return fmt.Errorf("%s: %w\n%sFix this and run the same line again; it continues from here", what, err, state)
	}
	if upgrade {
		// The release is recorded before anything changes.
		if err := s.save(rec); err != nil {
			return err
		}
		if mv.copy {
			if err := s.copyStep(ctx, &rec); err != nil {
				return stopped("copy the database", err)
			}
		}
	}
	for _, st := range todo {
		if err := s.runStep(ctx, &rec, st); err != nil {
			return stopped(st.about, err)
		}
		fmt.Fprintln(s.M.Out, "done:", st.about)
	}
	renewed := rec.Renewing
	rec.Upgrading, rec.Renewing = false, false
	if err := s.save(rec); err != nil {
		return err
	}
	if renewed {
		fmt.Fprintln(s.M.Out, renewedNote)
	}
	if finished {
		fmt.Fprintln(s.M.Out, "The hub was upgraded to "+s.Version+".")
		return nil
	}
	line, err := s.invite(ctx, &rec, true)
	if err != nil {
		return fmt.Errorf("the hub is ready, but making the first code failed (run `sudo pane-cluster-hub invite --worker`): %w", err)
	}
	fmt.Fprintln(s.M.Out)
	s.printLines(line)
	return nil
}

// point lets tests abandon the run where a crash would.
func (s *Setup) point(at string) error {
	if s.fail == nil {
		return nil
	}
	return s.fail(at)
}

func (s *Setup) copyStep(ctx context.Context, rec *record) error {
	if err := s.point("before copy"); err != nil {
		return err
	}
	if err := s.copyDatabase(ctx); err != nil {
		return err
	}
	if err := s.point("after copy"); err != nil {
		return err
	}
	rec.Copied = s.Version
	return s.save(*rec)
}

func (s *Setup) runStep(ctx context.Context, rec *record, st step) error {
	if st.name == "program" {
		rec.Version = s.Version
	}
	for _, m := range st.made {
		rec.Made[m] = true
	}
	if err := s.save(*rec); err != nil {
		return err
	}
	if err := s.point("before " + st.name); err != nil {
		return err
	}
	if err := st.run(ctx, rec); err != nil {
		return err
	}
	if err := s.point("after " + st.name); err != nil {
		return err
	}
	rec.Done[st.name] = true
	return s.save(*rec)
}

// check looks at everything setup needs and at everything it must not replace.
// It changes nothing.
func (s *Setup) check(ctx context.Context, rec *record) (Release, error) {
	m := s.M
	// Nothing can be renewed with it, and Nomad would refuse every command.
	if end, err := s.certExpiry(caCert); err == nil && !end.After(s.Now()) {
		return nil, fmt.Errorf("the certificate authority stopped working on %s; uninstall with --delete-data and set up again", end.Format(time.DateOnly))
	}
	if m.Arch != "amd64" && m.Arch != "arm64" {
		return nil, fmt.Errorf("there is no hub for %s", m.Arch)
	}
	if !m.Exists("/run/systemd/system") {
		return nil, errors.New("this machine does not run systemd")
	}
	if s.Person == "" || s.Person == "root" {
		return nil, errors.New("run the line as your own user, not as root: it asks for sudo itself, and keeps root's secrets from that user")
	}
	for _, p := range []string{"tailscale", "systemctl", "useradd", "runuser", "getent", "loginctl"} {
		if _, err := m.LookPath(p); err != nil {
			if p == "tailscale" {
				return nil, errors.New("Tailscale is not installed; install it, sign in and run this again")
			}
			return nil, fmt.Errorf("%s is missing", p)
		}
	}
	out, err := m.Do(ctx, "getent", "passwd", s.Person)
	if err != nil {
		return nil, err
	}
	f := strings.Split(strings.TrimSpace(string(out)), ":")
	if len(f) < 7 {
		return nil, fmt.Errorf("cannot read the account of %s", s.Person)
	}
	uid, err := strconv.Atoi(f[2])
	if err != nil || uid == 0 {
		return nil, errors.New("run the line as your own user, not as root")
	}
	rec.Person, rec.Home, rec.UID = s.Person, f[5], uid

	net, err := m.Tailscale(ctx)
	if err != nil {
		return nil, err
	}
	if !net.HTTPS {
		return nil, fmt.Errorf("HTTPS certificates are off in your tailnet; turn them on at %s and run this again", httpsHelp)
	}
	if rec.Host != "" && (rec.Host != net.Name || rec.IP != net.IP) {
		return nil, fmt.Errorf("this machine's tailnet name or address changed since setup began (was %s, %s)", rec.Host, rec.IP)
	}
	rec.Host, rec.IP = net.Name, net.IP

	if err := s.checkServe(ctx, rec); err != nil {
		return nil, err
	}
	kept := rec.Made[madeCerts] || rec.Made[madeData]
	if found := m.ForeignNomad(ctx, rec.Owned, kept || rec.Made[madeNomad]); found != "" {
		return nil, fmt.Errorf("Nomad is already on this machine (%s) and setup did not install it, so it is left alone; remove it or set the hub up by hand (docs/manual-setup.md)", found)
	}
	if !m.Owns(rec.Owned, nomadUnit) {
		for _, addr := range []string{"127.0.0.1:4646", net.IP + ":4647", net.IP + ":4648"} {
			if !s.PortFree(addr) {
				return nil, fmt.Errorf("something already listens on %s", addr)
			}
		}
	}
	for _, p := range []string{hubBinary, hubUnit} {
		if m.Exists(p) && !m.Owns(rec.Owned, p) {
			return nil, fmt.Errorf("%s exists and setup did not create it, or it was changed, so it is left alone", p)
		}
	}
	if !rec.Made[madeHub] && !kept && m.Exists(configDir) {
		return nil, fmt.Errorf("%s exists and setup did not create it, so it is left alone", configDir)
	}
	if !rec.Made[madeCerts] && m.Exists(caDir) {
		return nil, fmt.Errorf("%s exists and setup did not create it, so it is left alone", caDir)
	}
	if !m.Owns(rec.Owned, hubUnit) {
		if !s.PortFree("127.0.0.1:" + hubPort) {
			return nil, fmt.Errorf("something already listens on 127.0.0.1:%s", hubPort)
		}
	}
	if !rec.Made[madeData] && m.Exists(dataDir) {
		return nil, fmt.Errorf("%s exists and setup did not create it, so it is left alone", dataDir)
	}
	if exists, ours := s.serviceUser(ctx); exists && !ours {
		return nil, fmt.Errorf("a user named %s exists and setup did not create it", serviceUsr)
	}
	if token := rec.Home + "/.config/pane-cluster/token"; !rec.Made[madeBridge] && m.Exists(token) {
		return nil, fmt.Errorf("%s exists: this user already has a bridge set up by hand; run `pane-cluster uninstall` or delete the file first", token)
	}

	rel, err := s.Release(ctx)
	if err != nil {
		return nil, err
	}
	if err := rel.Check("pane-cluster-hub", s.Self); err != nil {
		return nil, err
	}
	if rel.RunnerImage() == "" {
		return nil, errors.New("this release names no runner image, so tests could not run")
	}
	return rel, nil
}

// serving returns what `tailscale serve` does on our port: "" if it is free.
func (s *Setup) serving(ctx context.Context) (string, error) {
	out, err := s.M.Do(ctx, "tailscale", "serve", "status", "--json")
	if err != nil {
		return "", err
	}
	var status struct {
		TCP map[string]any
		Web map[string]struct {
			Handlers map[string]struct{ Proxy string }
		}
	}
	if len(strings.TrimSpace(string(out))) > 0 {
		if err := json.Unmarshal(out, &status); err != nil {
			return "", fmt.Errorf("tailscale serve status: %w", err)
		}
	}
	use := ""
	if _, ok := status.TCP[servePort]; ok {
		use = "a TCP forward"
	}
	for name, web := range status.Web {
		if !strings.HasSuffix(name, ":"+servePort) {
			continue
		}
		use = "another route"
		if h, ok := web.Handlers["/"]; ok && len(web.Handlers) == 1 && h.Proxy == proxy {
			return proxy, nil
		}
	}
	return use, nil
}

func (s *Setup) checkServe(ctx context.Context, rec *record) error {
	use, err := s.serving(ctx)
	if err != nil {
		return err
	}
	if use != "" && !(use == proxy && rec.Made[madeServe]) {
		return fmt.Errorf("`tailscale serve` already uses port %s for %s, which is left alone", servePort, use)
	}
	return nil
}

// serviceUser reports whether the service's user exists, and whether setup made
// it.
func (s *Setup) serviceUser(ctx context.Context) (exists, ours bool) {
	out, err := s.M.Do(ctx, "getent", "passwd", serviceUsr)
	if err != nil {
		return false, false
	}
	f := strings.Split(strings.TrimSpace(string(out)), ":")
	return true, len(f) > 4 && f[4] == userNote
}

func (s *Setup) user(ctx context.Context, _ *record) error {
	switch exists, ours := s.serviceUser(ctx); {
	case ours:
		return nil
	case exists:
		return fmt.Errorf("a user named %s exists and setup did not create it", serviceUsr)
	}
	_, err := s.M.Do(ctx, "useradd", "--system", "--no-create-home", "--shell", "/usr/sbin/nologin", "--comment", userNote, serviceUsr)
	return err
}

func (s *Setup) saver(r *record) func() error { return func() error { return s.save(*r) } }

// claim writes a file of ours.
func (s *Setup) claim(r *record, path string, data []byte, mode os.FileMode) error {
	return s.M.Claim(r.Owned, s.saver(r), path, data, mode)
}

// nomad runs the installed CLI against the local server, with the management
// token in its environment when token is set.
func (s *Setup) nomad(ctx context.Context, token string, args ...string) ([]byte, error) {
	env := []string{
		"NOMAD_ADDR=https://127.0.0.1:4646",
		"NOMAD_CACERT=" + s.M.Path(caDir+"/nomad-agent-ca.pem"),
		"NOMAD_CLIENT_CERT=" + s.M.Path(caDir+"/global-cli-nomad.pem"),
		"NOMAD_CLIENT_KEY=" + s.M.Path(caDir+"/global-cli-nomad-key.pem"),
		"NOMAD_TOKEN=" + token,
	}
	return s.M.Cmd(ctx, system.Cmd{Name: s.M.Path(system.NomadBinary), Args: args, Env: env, Dir: s.M.Path(caDir)})
}

func (s *Setup) certificates(ctx context.Context, rec *record) error {
	m := s.M
	if err := os.MkdirAll(m.Path(caDir), 0o700); err != nil {
		return err
	}
	old := s.dueLeaves()
	if len(old) > 0 {
		// With a CA that is about to stop too, the old ones are as good.
		end, err := s.certExpiry(caCert)
		if err != nil {
			return err
		}
		if s.due(end) {
			old = nil
		}
	}
	if len(old) > 0 || rec.Renewing {
		// Recorded before they go, so that a rerun still restarts Nomad with the
		// new ones before anything talks to it.
		rec.Renewing, rec.NomadRestart = true, true
		if err := s.save(*rec); err != nil {
			return err
		}
		for _, name := range old {
			if err := m.Remove(caDir+"/"+name+".pem", caDir+"/"+name+"-key.pem"); err != nil {
				return err
			}
		}
	}
	// Each command writes a certificate and its key, and refuses to replace them.
	for _, c := range []struct {
		cert, key string
		args      []string
	}{
		{"nomad-agent-ca.pem", "nomad-agent-ca-key.pem", []string{"tls", "ca", "create"}},
		{"global-server-nomad.pem", "global-server-nomad-key.pem",
			[]string{"tls", "cert", "create", "-server", "-region", "global", "-additional-ipaddress", rec.IP}},
		{"global-cli-nomad.pem", "global-cli-nomad-key.pem", []string{"tls", "cert", "create", "-cli", "-region", "global"}},
	} {
		cert, key := caDir+"/"+c.cert, caDir+"/"+c.key
		if m.Exists(cert) && m.Exists(key) {
			continue
		}
		if err := m.Remove(cert, key); err != nil {
			return err
		}
		if _, err := s.nomad(ctx, "", c.args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Setup) copyFile(r *record, from, to string, mode os.FileMode) error {
	data, err := s.M.Read(from)
	if err != nil {
		return err
	}
	return s.claim(r, to, data, mode)
}

// serverCerts and hubCerts copy what the Nomad server and the hub read.
func (s *Setup) serverCerts(r *record) error {
	for name, mode := range map[string]os.FileMode{"nomad-agent-ca.pem": 0o644, "global-server-nomad.pem": 0o644, "global-server-nomad-key.pem": 0o600} {
		if err := s.copyFile(r, caDir+"/"+name, nomadDir+"/tls/"+name, mode); err != nil {
			return err
		}
	}
	return nil
}

func (s *Setup) hubCerts(ctx context.Context, r *record) error {
	for name, to := range map[string]string{"nomad-agent-ca.pem": "ca.pem", "global-cli-nomad.pem": "cli.pem"} {
		if err := s.copyFile(r, caDir+"/"+name, configDir+"/"+to, 0o644); err != nil {
			return err
		}
	}
	key := configDir + "/cli-key.pem"
	if err := s.copyFile(r, caDir+"/global-cli-nomad-key.pem", key, 0o600); err != nil {
		return err
	}
	return s.chown(ctx, key)
}

func (s *Setup) server(ctx context.Context, rec *record) error {
	m := s.M
	if err := s.serverCerts(rec); err != nil {
		return err
	}
	if config := nomadDir + "/nomad.hcl"; !m.Exists(config) {
		out, err := s.nomad(ctx, "", "operator", "gossip", "keyring", "generate")
		if err != nil {
			return err
		}
		text := serverConfig(rec.IP, strings.TrimSpace(string(out)))
		if err := s.claim(rec, config, []byte(text), 0o600); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(m.Path(nomadData+"/data"), 0o700); err != nil {
		return err
	}
	if err := s.claim(rec, nomadUnit, []byte(deploy.NomadService), 0o644); err != nil {
		return err
	}
	if err := s.enable(ctx, "nomad"); err != nil || !rec.NomadRestart {
		return err
	}
	if _, err := m.Do(ctx, "systemctl", "restart", "nomad"); err != nil {
		return err
	}
	// The next step talks to Nomad at once.
	if rec.Done["acl"] {
		for try := 1; ; try++ {
			_, err := s.management(ctx, "acl", "token", "self")
			if err == nil {
				break
			}
			if try == startTries {
				return fmt.Errorf("Nomad does not answer after its restart (see `journalctl -u nomad`): %w", err)
			}
			if err := m.Wait(ctx, time.Second); err != nil {
				return err
			}
		}
	}
	rec.NomadRestart = false
	return nil
}

func (s *Setup) enable(ctx context.Context, unit string) error {
	if _, err := s.M.Do(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	_, err := s.M.Do(ctx, "systemctl", "enable", "--now", unit)
	return err
}

const startTries = 60

// uuid is a random version 4 UUID, the form of a Nomad token.
func uuid() string {
	var b [16]byte
	rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// acl bootstraps with a token made here and saved first, so that an answer lost
// on the way loses nothing.
func (s *Setup) acl(ctx context.Context, _ *record) error {
	m := s.M
	if !m.Exists(mgmtToken) {
		if err := m.Write(mgmtToken, []byte(uuid()+"\n"), 0o600); err != nil {
			return err
		}
	}
	token, err := m.Read(mgmtToken)
	if err != nil {
		return err
	}
	secret := strings.TrimSpace(string(token))
	for try := 1; ; try++ {
		// The token is in a file, never in an argument.
		_, err = s.nomad(ctx, "", "acl", "bootstrap", m.Path(mgmtToken))
		if err == nil {
			return nil
		}
		if _, self := s.nomad(ctx, secret, "acl", "token", "self"); self == nil {
			return nil // bootstrapped by an earlier run
		}
		if try == startTries {
			return fmt.Errorf("Nomad did not accept the bootstrap (see `journalctl -u nomad`): %w", err)
		}
		if err := m.Wait(ctx, time.Second); err != nil {
			return err
		}
	}
}

func (s *Setup) management(ctx context.Context, args ...string) ([]byte, error) {
	token, err := s.M.Read(mgmtToken)
	if err != nil {
		return nil, err
	}
	return s.nomad(ctx, strings.TrimSpace(string(token)), args...)
}

func (s *Setup) chown(ctx context.Context, paths ...string) error {
	args := []string{serviceUsr + ":" + serviceUsr}
	for _, p := range paths {
		args = append(args, s.M.Path(p))
	}
	_, err := s.M.Do(ctx, "chown", args...)
	return err
}

func (s *Setup) policy(ctx context.Context, rec *record) error {
	m := s.M
	policy := rootDir + "/pane-cluster.policy.hcl"
	if err := m.Write(policy, []byte(jobs.HubPolicy), 0o600); err != nil {
		return err
	}
	if _, err := s.management(ctx, "namespace", "apply", "pane-cluster"); err != nil {
		return err
	}
	if _, err := s.management(ctx, "acl", "policy", "apply", "pane-cluster-hub", m.Path(policy)); err != nil {
		return err
	}
	path := configDir + "/nomad.token"
	if !m.Exists(path) {
		out, err := s.management(ctx, "acl", "token", "create", "-json", "-name=pane-cluster-hub", "-policy=pane-cluster-hub", "-type=client")
		if err != nil {
			return err
		}
		var token struct{ SecretID string }
		if json.Unmarshal(out, &token) != nil || token.SecretID == "" {
			return errors.New("nomad printed no token") // never the output: it may hold one
		}
		if err := s.claim(rec, path, []byte(token.SecretID+"\n"), 0o600); err != nil {
			return err
		}
	}
	return s.chown(ctx, path)
}

func (s *Setup) jobs(ctx context.Context, image string) error {
	path := rootDir + "/go.nomad.hcl"
	if err := s.M.Write(path, []byte(jobs.GoTemplate), 0o600); err != nil {
		return err
	}
	for _, profile := range []string{"small", "large"} {
		if _, err := s.management(ctx, "job", "run", "-var", "profile="+profile, "-var", "image="+image, s.M.Path(path)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Setup) service(ctx context.Context, rec *record) error {
	m := s.M
	if err := s.hubCerts(ctx, rec); err != nil {
		return err
	}
	if err := os.MkdirAll(m.Path(dataDir), 0o700); err != nil {
		return err
	}
	if policy := dataDir + "/policy.json"; !m.Exists(policy) {
		if err := m.Write(policy, []byte(deploy.HubPolicy), 0o600); err != nil {
			return err
		}
	}
	unit := strings.ReplaceAll(deploy.HubService, "PI_NAME.TAILNET.ts.net", rec.Host)
	if err := s.claim(rec, hubUnit, []byte(unit), 0o644); err != nil {
		return err
	}
	if err := s.chown(ctx, dataDir, dataDir+"/policy.json"); err != nil {
		return err
	}
	// restart, not `enable --now`: that leaves a running hub on its old program.
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "pane-cluster-hub"}} {
		if _, err := m.Do(ctx, "systemctl", args...); err != nil {
			return err
		}
	}
	return s.restartHub(ctx)
}

// hubSettle is longer than the unit's RestartSec, so that a hub that exits has
// no process, or another one, when it is looked at again.
const hubSettle = 8 * time.Second

var errHubExits = errors.New("the hub does not stay running after its restart")

// restartHub restarts the hub and waits to see that it stays up: systemctl
// returns before the program has shown that it can run.
func (s *Setup) restartHub(ctx context.Context) error {
	if _, err := s.M.Do(ctx, "systemctl", "restart", "pane-cluster-hub"); err != nil {
		return err
	}
	first, err := s.hubPID(ctx)
	if err != nil {
		return err
	}
	if err := s.M.Wait(ctx, hubSettle); err != nil {
		return err
	}
	pid, err := s.hubPID(ctx)
	if err != nil {
		return err
	}
	if pid != "0" && pid == first {
		ours, err := s.runsSelf(pid)
		if err != nil || ours {
			return err
		}
	}
	back := ""
	if copied := backupDir(s.Version) + "/hub.db"; s.M.Exists(copied) {
		back = "\nThe database may already be changed, so the old program is not put back. To go back, follow " + goingBack + " (the copy is " + copied + ")."
	}
	return fmt.Errorf("%w. Read `journalctl -u pane-cluster-hub`; a setting in %s/policy.json or in a drop-in (`systemctl cat pane-cluster-hub`) that this release refuses is a likely cause.%s", errHubExits, dataDir, back)
}

const goingBack = "https://github.com/lspaya05/nomad-mcp/blob/main/docs/manual-setup.md#going-back"

func (s *Setup) linger(ctx context.Context, rec *record) error {
	out, err := s.M.Do(ctx, "loginctl", "show-user", rec.Person, "--property=Linger")
	if err != nil || strings.TrimSpace(string(out)) != "Linger=yes" {
		rec.Made[madeLinger] = true
		if err := s.save(*rec); err != nil {
			return err
		}
		if _, err = s.M.Do(ctx, "loginctl", "enable-linger", rec.Person); err != nil {
			return err
		}
	}
	// The bridge's update timer needs the user's systemd to be running.
	_, err = s.M.Do(ctx, "systemctl", "start", "user@"+strconv.Itoa(rec.UID)+".service")
	return err
}

// asPerson runs a program as the user whose agents use the bridge.
func (s *Setup) asPerson(ctx context.Context, rec *record, args ...string) error {
	env := []string{"-u", rec.Person, "--", "env", "HOME=" + rec.Home, "USER=" + rec.Person, "LOGNAME=" + rec.Person,
		"XDG_RUNTIME_DIR=/run/user/" + strconv.Itoa(rec.UID)}
	_, err := s.M.Cmd(ctx, system.Cmd{Name: "runuser", Args: append(env, args...), Dir: "/", Interactive: true})
	return err
}

// bridge joins this machine as a client, as the person, the same way as any
// other computer joins.
func (s *Setup) bridge(ctx context.Context, rec *record, rel Release) error {
	dir, err := os.MkdirTemp(s.M.Path("/tmp"), "pane-cluster-bridge-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	program, err := rel.Package(ctx, dir)
	if err != nil {
		return err
	}
	code, err := s.invite(ctx, rec, false)
	if err != nil {
		return err
	}
	return s.asPerson(ctx, rec, program, "join", code)
}

// Package join turns a computer into a client or a worker of the cluster with
// the code that the hub printed, and removes it again. It follows the ownership
// rule of package hubsetup: what it did not write or add, it never overwrites or
// deletes.
package join

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/install"
	"github.com/lspaya05/nomad-mcp/internal/invite"
	"github.com/lspaya05/nomad-mcp/internal/secretfile"
	"github.com/lspaya05/nomad-mcp/internal/system"
)

// Client is the computer that runs the join, as the person.
type Client struct {
	M       *system.Machine
	Install *install.Env
	Version string // of this program
	Self    string // this program
	// PathKey is the key under HKEY_CURRENT_USER that holds the user's Path;
	// tests use one of their own.
	PathKey string
	Now     func() time.Time // nil: time.Now
}

// state is what join added beside what install records.
type state struct {
	// Link is the symlink that puts pane-cluster on the PATH, on Linux.
	Link string `json:"link,omitempty"`
	// Path is the directory added to the user's PATH, on Windows.
	Path   string `json:"path,omitempty"`
	Worker bool   `json:"worker,omitempty"`
}

// pending is a redeemed invite that is not carried out yet, kept so that running
// the same line again continues instead of needing a new code.
type pending struct {
	Code   string        `json:"code"`
	Bundle invite.Bundle `json:"bundle"`
}

func (c *Client) dir() string { return filepath.Dir(c.Install.TokenFile()) }

func (c *Client) stateFile() string   { return filepath.Join(c.dir(), "join.json") }
func (c *Client) pendingFile() string { return filepath.Join(c.dir(), "pending.json") }

func (c *Client) readState() (s state, err error) {
	data, err := os.ReadFile(c.stateFile())
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &s)
	}
	return s, err
}

func (c *Client) writeState(s state) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.dir(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(c.stateFile(), append(data, '\n'), 0o600)
}

func (c *Client) readPending(code string) (invite.Bundle, bool) {
	var p pending
	if secretfile.Check(c.pendingFile()) != nil {
		return invite.Bundle{}, false
	}
	data, err := os.ReadFile(c.pendingFile())
	if err != nil || json.Unmarshal(data, &p) != nil || p.Code != code {
		return invite.Bundle{}, false
	}
	return p.Bundle, true
}

func (c *Client) writePending(code string, b invite.Bundle) error {
	data, err := json.Marshal(pending{code, b})
	if err != nil {
		return err
	}
	if err := os.Remove(c.pendingFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return secretfile.Write(c.pendingFile(), data)
}

// Join carries out a code. Everything that can refuse is checked before the code
// is spent.
func (c *Client) Join(ctx context.Context, text string) error {
	code, err := invite.Parse(text)
	if err != nil {
		return err
	}
	goos := c.Install.GOOS
	if goos != "linux" && goos != "windows" {
		return fmt.Errorf("there is no build for %s", goos)
	}
	tailnet, err := c.M.Tailscale(ctx)
	if err != nil {
		return err
	}
	owns, err := c.Install.OwnsToken()
	if err != nil {
		return err
	}
	if _, err := os.Stat(c.Install.TokenFile()); err == nil && !owns {
		return fmt.Errorf("%s exists and pane-cluster did not store it; delete it and run this again", c.Install.TokenFile())
	}
	rel, err := c.Install.Fetch(ctx, c.Version)
	if err != nil {
		return err
	}
	if err := rel.Check("pane-cluster", c.Self); err != nil {
		return err
	}
	bundle, resumed := c.readPending(text)

	worker := code.Worker
	var plan workerPlan
	if worker {
		if plan, err = c.planWorker(ctx); err != nil {
			fmt.Fprintln(c.M.Out, "This computer cannot be a worker:", err)
			ok, askErr := c.M.Confirm("Join it as a client only, which uses the cluster but runs no tests?")
			if askErr != nil || !ok {
				return errors.Join(errors.New("nothing was changed, and the code is not spent"), askErr)
			}
			worker = false
		}
	}

	if !resumed {
		if bundle, err = c.redeem(ctx, code); err != nil {
			return err
		}
		if err := c.writePending(text, bundle); err != nil {
			return fmt.Errorf("store what the code gave: %w; the code is spent, so run `sudo pane-cluster-hub invite` again", err)
		}
	}
	if err := c.apply(ctx, bundle, rel, worker && bundle.Worker(), plan); err != nil {
		return fmt.Errorf("%w\nFix this and run the same line again. If that says the code is not valid, run `sudo pane-cluster-hub invite` on the Pi for a new one", err)
	}
	if bundle.Worker() {
		// Joined as a client only, nobody holds the certificate that came with the
		// code, so the hub drops it instead of warning about it.
		host := ""
		if worker {
			host = tailnet.Name
		}
		if err := c.confirmWorker(ctx, bundle, host); err != nil {
			fmt.Fprintln(c.M.Out, "note: the hub was not told whether the worker is installed, so it may warn about a certificate that is not in use:", err)
		}
	}
	return os.Remove(c.pendingFile())
}

// confirmWorker tells the hub that this machine runs with its new certificate,
// or, with no host, that it runs no worker with it.
func (c *Client) confirmWorker(ctx context.Context, b invite.Bundle, host string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	body, err := json.Marshal(contract.WorkerInstalledRequest{Host: host})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.Hub+contract.WorkerInstalledPath(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set(contract.HeaderContentType, contract.ContentTypeJSON)
	req.Header.Set(contract.HeaderAuthorization, contract.BearerPrefix+b.Token)
	req.Header.Set(contract.HeaderProtocol, strconv.Itoa(contract.Protocol))
	client := &http.Client{
		Transport:     c.M.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("the hub answered HTTP %d", resp.StatusCode)
	}
	return nil
}

// redeem spends the code for the bundle sealed under it.
func (c *Client) redeem(ctx context.Context, code invite.Code) (invite.Bundle, error) {
	var none invite.Bundle
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	body, err := json.Marshal(contract.JoinRequest{ID: code.ID()})
	if err != nil {
		return none, err
	}
	// The hub may be only just starting, so an unanswered connection is tried
	// again. An answer lost after the hub spent the code shows as invalid then.
	client := &http.Client{
		Transport:     c.M.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for try := 1; ; try++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			"https://"+code.Host+":8444"+contract.JoinPath(), bytes.NewReader(body))
		if err != nil {
			return none, err
		}
		req.Header.Set(contract.HeaderContentType, contract.ContentTypeJSON)
		resp, err := client.Do(req)
		if err == nil && resp.StatusCode < 500 {
			defer resp.Body.Close()
			data, err := io.ReadAll(io.LimitReader(resp.Body, contract.MaxJSONBytes))
			if err != nil {
				return none, fmt.Errorf("the hub's answer was cut off: %w; run `sudo pane-cluster-hub invite` for a new code", err)
			}
			if resp.StatusCode != http.StatusOK {
				var e contract.ErrorResponse
				if json.Unmarshal(data, &e) == nil && e.Error.Code != "" {
					return none, &e.Error
				}
				return none, fmt.Errorf("the hub answered HTTP %d", resp.StatusCode)
			}
			var answer contract.JoinResponse
			if err := json.Unmarshal(data, &answer); err != nil {
				return none, fmt.Errorf("the hub's answer is unusable: %w", err)
			}
			return code.Open(answer.Sealed)
		}
		if err == nil {
			resp.Body.Close()
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		if try == 10 {
			return none, fmt.Errorf("the hub at %s did not answer: %w", code.Host, err)
		}
		if err := c.M.Wait(ctx, 2*time.Second); err != nil {
			return none, err
		}
	}
}

func (c *Client) apply(ctx context.Context, b invite.Bundle, rel *install.Release, worker bool, plan workerPlan) error {
	dir, err := os.MkdirTemp("", "pane-cluster-package-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := rel.Package(ctx, dir); err != nil {
		return err
	}
	// Written before the install: it shows that join, not a person, made it, also
	// when the install stops half way.
	st, err := c.readState()
	if err != nil {
		return err
	}
	if err := c.writeState(st); err != nil {
		return err
	}
	if err := c.install(ctx, b, dir); err != nil {
		return err
	}
	if err := c.onPath(ctx, &st); err != nil {
		return err
	}
	if worker {
		st.Worker = true
	}
	if err := c.writeState(st); err != nil {
		return err
	}
	if worker {
		if err := c.setUpWorker(ctx, b, plan); err != nil {
			return err
		}
	}
	what := "a client"
	if worker {
		what = "a worker"
	}
	fmt.Fprintf(c.M.Out, "joined as %s, named %s on the hub. Restart Claude Code and Codex.\nCheck with: pane-cluster doctor\n", what, b.Client)
	if c.Install.GOOS == "linux" && !worker {
		fmt.Fprintln(c.M.Out, "Updates run while you are logged in; on a machine without a desktop, run `loginctl enable-linger`.")
	}
	return nil
}

// install places the bridge. A token that pane-cluster stored before is replaced
// by the new one, and put back if the install fails.
func (c *Client) install(ctx context.Context, b invite.Bundle, dir string) (err error) {
	path := c.Install.TokenFile()
	if old, readErr := secretfile.ReadToken(path); readErr == nil && old != b.Token {
		if err := os.Remove(path); err != nil {
			return err
		}
		defer func() {
			if err == nil {
				return
			}
			if removed := os.Remove(path); removed != nil && !errors.Is(removed, fs.ErrNotExist) {
				err = errors.Join(err, removed)
				return
			}
			err = errors.Join(err, secretfile.Write(path, []byte(old+"\n")))
		}()
	}
	return c.Install.Install(ctx, install.Options{Hub: b.Hub, Package: dir, Schedule: true,
		Token: func() (string, error) { return b.Token, nil }})
}

// onPath lets the person type pane-cluster.
func (c *Client) onPath(ctx context.Context, st *state) error {
	launcher := c.Install.Launcher()
	if c.Install.GOOS == "windows" {
		return c.addToPath(ctx, st, filepath.Dir(launcher))
	}
	link := filepath.Join(c.Install.Home, ".local", "bin", "pane-cluster")
	if target, err := os.Readlink(link); err == nil && target == launcher {
		return nil
	}
	if _, err := os.Lstat(link); err == nil {
		fmt.Fprintf(c.M.Out, "%s exists, so pane-cluster is not on your PATH; its full path is %s\n", link, launcher)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return err
	}
	st.Link = link
	if err := c.writeState(*st); err != nil {
		return err
	}
	return os.Symlink(launcher, link)
}

// Uninstall removes the worker, the PATH entry and the bridge.
func (c *Client) Uninstall(ctx context.Context) error {
	st, err := c.readState()
	if err != nil {
		return err
	}
	if st.Worker {
		// A setup that stopped before it copied the program made nothing else.
		if c.M.Exists(workerProgram) {
			if err := c.asRoot(ctx, c.M.Path(workerProgram), "worker-remove"); err != nil {
				return err
			}
		}
		st.Worker = false
		if err := c.writeState(st); err != nil {
			return err
		}
	}
	// install removes the programs. A machine whose join stopped before that has
	// only what join added.
	if _, err := os.Stat(c.Install.Root()); err == nil || st == (state{}) {
		if err := c.Install.Uninstall(ctx); err != nil {
			return err
		}
	}
	// While a tab runs a version, the launcher stays, and so must the way to it.
	if _, err := os.Stat(c.Install.Launcher()); err == nil {
		return nil
	}
	return c.removeAdded(ctx, st)
}

// removeAdded takes away the PATH entry and join's own files.
func (c *Client) removeAdded(ctx context.Context, st state) error {
	if st.Link != "" {
		if target, err := os.Readlink(st.Link); err == nil && target == c.Install.Launcher() {
			if err := os.Remove(st.Link); err != nil {
				return err
			}
		}
	}
	if st.Path != "" {
		if _, err := c.path(ctx, removeScript, st.Path); err != nil {
			return err
		}
	}
	for _, f := range []string{c.stateFile(), c.pendingFile()} {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	_ = os.Remove(c.dir()) // only if empty
	return nil
}

// Doctor reports what works, one line each, and fails if anything does not.
func (c *Client) Doctor(ctx context.Context) error {
	failed := false
	report := func(what string, err error) {
		if err != nil {
			failed = true
			fmt.Fprintf(c.M.Out, "FAIL %s: %v\n", what, err)
			return
		}
		fmt.Fprintln(c.M.Out, "ok  ", what)
	}
	_, err := c.M.Tailscale(ctx)
	report("tailscale", err)
	version, hubURL, clients, err := c.Install.Status()
	report("installed "+version, err)
	if err == nil {
		pin, hubErr := c.checkHub(ctx, hubURL, version)
		report("hub", hubErr)
		if d := pin.CertDays; d != nil {
			report("cluster certificates", fmt.Errorf("one expires in %d days; on the Pi, `sudo pane-cluster-hub doctor` says which and what to run", max(*d, 0)))
		}
		if len(clients) == 0 {
			report("clients", errors.New("registered with neither Claude Code nor Codex"))
		}
		for _, cl := range clients {
			report("registered with "+cl, nil)
		}
	}
	st, err := c.readState()
	if err != nil {
		return err
	}
	if st.Worker {
		_, err := c.M.Do(ctx, "systemctl", "is-active", "nomad")
		report("worker: service nomad", err)
		_, err = c.M.Do(ctx, "systemctl", "is-active", "docker")
		report("worker: service docker", err)
		report("worker: certificate", c.checkCert())
	}
	if failed {
		return errors.New("something does not work")
	}
	return nil
}

func (c *Client) checkHub(ctx context.Context, url, version string) (contract.PinResponse, error) {
	var none contract.PinResponse
	token, err := secretfile.ReadToken(c.Install.TokenFile())
	if err != nil {
		return none, err
	}
	hub, err := c.Install.NewHub(url, token)
	if err != nil {
		return none, err
	}
	return hub.Pin(ctx, version)
}

// checkCert warns about the worker's certificate, whose date the root run
// recorded: only root can read the certificate itself.
func (c *Client) checkCert() error {
	var rec workerRecord
	if err := c.M.ReadJSON(workerFile, &rec); err != nil {
		return err
	}
	switch {
	case rec.Expires.IsZero():
		return errors.New("the worker is not set up; run the join line again, or make a new one with `sudo pane-cluster-hub invite --worker`")
	case rec.Expires.Sub(c.now()) <= system.WarnBefore:
		return fmt.Errorf("it stops working on %s; on the Pi run `sudo pane-cluster-hub invite --worker` and paste the line here", rec.Expires.Format(time.DateOnly))
	}
	return nil
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Package join turns a computer into a client or a worker of the cluster with
// the code that the hub printed, and removes it again.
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
	if _, err := c.M.Tailscale(ctx); err != nil {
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
	return os.Remove(c.pendingFile())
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
	// A token that pane-cluster stored before is replaced by the new one.
	if data, err := secretfile.ReadToken(c.Install.TokenFile()); err == nil && data != b.Token {
		if err := os.Remove(c.Install.TokenFile()); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp("", "pane-cluster-package-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := rel.Package(ctx, dir); err != nil {
		return err
	}
	err = c.Install.Install(ctx, install.Options{Hub: b.Hub, Package: dir, Schedule: true,
		Token: func() (string, error) { return b.Token, nil }})
	if err != nil {
		return err
	}
	st, err := c.readState()
	if err != nil {
		return err
	}
	if err := c.onPath(ctx, &st); err != nil {
		return err
	}
	if worker {
		st.Worker = true
		if err := c.writeState(st); err != nil {
			return err
		}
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

// onPath lets the person type pane-cluster.
func (c *Client) onPath(ctx context.Context, st *state) error {
	launcher := c.Install.Launcher()
	if c.Install.GOOS == "windows" {
		dir := filepath.Dir(launcher)
		// The directory is passed in a variable, so no character of it is read as code.
		_, err := c.M.Cmd(ctx, system.Cmd{Name: "powershell", Env: []string{"PANE_CLUSTER_BIN=" + dir}, Args: []string{"-NoProfile", "-Command", addToPath}})
		if err != nil {
			return err
		}
		st.Path = dir
		return c.writeState(*st)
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

const (
	addToPath = `$d=$env:PANE_CLUSTER_BIN; $p=[Environment]::GetEnvironmentVariable('Path','User'); ` +
		`if(($p -split ';') -notcontains $d){[Environment]::SetEnvironmentVariable('Path',(@($p,$d)|Where-Object{$_}) -join ';','User')}`
	removeFromPath = `$d=$env:PANE_CLUSTER_BIN; $p=[Environment]::GetEnvironmentVariable('Path','User'); ` +
		`[Environment]::SetEnvironmentVariable('Path',(($p -split ';')|Where-Object{$_ -and $_ -ne $d}) -join ';','User')`
)

// Uninstall removes the worker, the PATH entry and the bridge.
func (c *Client) Uninstall(ctx context.Context) error {
	st, err := c.readState()
	if err != nil {
		return err
	}
	if st.Worker {
		if err := c.asRoot(ctx, c.M.Path(workerProgram), "worker-remove"); err != nil {
			return err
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
		if _, err := c.M.Cmd(ctx, system.Cmd{Name: "powershell", Env: []string{"PANE_CLUSTER_BIN=" + st.Path}, Args: []string{"-NoProfile", "-Command", removeFromPath}}); err != nil {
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
		report("hub", c.checkHub(ctx, hubURL, version))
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
	}
	if failed {
		return errors.New("something does not work")
	}
	return nil
}

func (c *Client) checkHub(ctx context.Context, url, version string) error {
	token, err := secretfile.ReadToken(c.Install.TokenFile())
	if err != nil {
		return err
	}
	hub, err := c.Install.NewHub(url, token)
	if err != nil {
		return err
	}
	_, err = hub.Pin(ctx, version)
	return err
}

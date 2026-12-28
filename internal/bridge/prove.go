package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/clock"
	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// ProveConfig is one phase 1 proof: can this lead Session own a Pane on another
// machine, talk to its agent and hear back?
type ProveConfig struct {
	Machine  string // as `runpane workspace list` names it
	Repo     string // saved repository on that machine
	Agent    string // claude or codex
	Revision string // full commit SHA the worktree must be at
	Branch   string // fetched as origin/<branch> if the machine lacks the SHA

	SessionID string // PANE_ORCHESTRATION_SESSION_ID
	StateDir  string // launch records, which stop a second Pane
	OutDir    string // sanitized command output
	Nonce     string // makes this run's reply and report unmistakable

	Runpane CommandRunner
	Clock   clock.Clock
	Log     io.Writer
}

const (
	readyTimeout = 3 * time.Minute
	reportPoll   = 5 * time.Second
	reportPolls  = 60
)

var (
	fullSHA  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	selector = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
)

// launchRecord is written before the Pane is created and completed with the
// answer, so that a rerun neither creates a second Pane nor skips a check.
type launchRecord struct {
	Machine, Repo, Agent, Revision, Branch, SessionID, Name string

	Item *createItem // nil if the create answer was lost
}

type createItem struct {
	OK      bool   `json:"ok"`
	PaneID  string `json:"paneId"`
	PanelID string `json:"panelId"`
	// AgentTab is "pending" while setup runs and there is no tab yet.
	AgentTab  string `json:"agentTab"`
	Readiness *struct {
		OK bool `json:"ok"`
	} `json:"readiness"`
	Association *struct {
		SessionID string `json:"sessionId"`
		OK        bool   `json:"ok"`
		Machine   string `json:"machine"`
		Code      string `json:"code"`
		Error     string `json:"error"`
	} `json:"association"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type paneReport struct {
	PanelID string `json:"panelId"`
	State   string `json:"state"`
	Summary string `json:"summary"`
}

type overviewPane struct {
	PaneID  string `json:"paneId"`
	Missing bool   `json:"missing"`
	Machine *struct {
		Label string `json:"label"`
		State string `json:"state"`
	} `json:"machine"`
	Report *paneReport `json:"report"`
	Panels []struct {
		PanelID string      `json:"panelId"`
		Report  *paneReport `json:"report"`
	} `json:"panels"`
}

type prover struct {
	ProveConfig
	paneID, panelID string
	captured        []capture
}

// Prove creates one Pane on the machine without a task, checks who owns it and
// what it checked out, and only then sends text. It stops at the first mismatch.
func Prove(ctx context.Context, cfg ProveConfig) (err error) {
	switch {
	case cfg.SessionID == "":
		return fmt.Errorf("run this from a lead Session: %s is unset", contract.EnvOrchestrationSessionID)
	case cfg.Agent != "claude" && cfg.Agent != "codex":
		return errors.New("--agent must be claude or codex")
	case !fullSHA.MatchString(cfg.Revision):
		return errors.New("--revision must be a full 40-character commit SHA")
	case !selector.MatchString(cfg.Machine):
		return errors.New("--machine must be a machine name without spaces")
	case !selector.MatchString(cfg.Repo):
		return errors.New("--repo must be a saved repository name without spaces")
	case !selector.MatchString(cfg.Branch):
		return errors.New("--branch is not a plain branch name")
	}
	p := &prover{ProveConfig: cfg}
	defer func() {
		if werr := p.writeCapture(); werr != nil {
			err = errors.Join(err, fmt.Errorf("write fixtures: %w", werr))
		}
		if err != nil && p.paneID != "" {
			err = fmt.Errorf("pane %s on %s: %w", p.paneID, p.Machine, err)
		}
	}()
	return p.prove(ctx)
}

func (p *prover) prove(ctx context.Context) error {
	if err := p.preflight(ctx); err != nil {
		return err
	}
	// The name is the same on every rerun, so an earlier Pane can be found. Machine
	// and repo stay out of it: each has several spellings, and another spelling
	// must not launch a second Pane.
	key := sha256.Sum256([]byte(strings.Join([]string{p.SessionID, p.Agent, p.Branch, p.Revision}, "\x00")))
	name := "proof-" + p.Agent + "-" + hex.EncodeToString(key[:6])

	item, err := p.paneFor(ctx, name)
	if err != nil {
		return err
	}
	worktree, err := p.verify(ctx, item)
	if err != nil {
		return fmt.Errorf("stopped before sending anything to the agent: %w", err)
	}
	p.logf("ownership verified, HEAD is %s", p.Revision)
	if err := p.talk(ctx); err != nil {
		return err
	}
	p.logf("proof passed; pane %s in %s is left open on %s", p.paneID, worktree, p.Machine)
	return nil
}

func (p *prover) preflight(ctx context.Context) error {
	var out struct {
		OK      bool `json:"ok"`
		Command struct {
			Name string `json:"name"`
		} `json:"command"`
	}
	err := p.call(ctx, "preflight", &out, "agent-context", "--command", "machines save", "--json")
	if err != nil || !out.OK || out.Command.Name != "machines save" {
		return errors.Join(errors.New("update Pane on this machine: it has no `runpane machines save`, so it cannot hear reports from other machines (needs a release after v2.4.293)"), err)
	}
	return nil
}

// remote prefixes a command so that the other machine's Pane answers it.
func (p *prover) remote(args ...string) []string {
	return append([]string{"workspace", p.Machine}, args...)
}

// exec runs a shell command on the machine and returns its trimmed stdout.
func (p *prover) exec(ctx context.Context, step, line string) (string, int, error) {
	var out struct {
		ExitCode *int   `json:"exitCode"`
		Stdout   string `json:"stdout"`
		Shell    string `json:"shell"`
	}
	if err := p.call(ctx, step, &out, "workspace", p.Machine, "exec", "--json", "--", line); err != nil {
		return "", 0, err
	}
	// cmd.exe takes single quotes literally and ^ as an escape.
	if strings.EqualFold(strings.TrimSuffix(out.Shell, ".exe"), "cmd") {
		return "", 0, fmt.Errorf("Pane on %s uses cmd.exe, which is not supported; set its shell to PowerShell or Git Bash", p.Machine)
	}
	if out.ExitCode == nil {
		return "", 0, fmt.Errorf("%s: the command on %s did not finish", step, p.Machine)
	}
	return strings.TrimSpace(out.Stdout), *out.ExitCode, nil
}

// quotePath quotes a path for both PowerShell and a POSIX shell, where single
// quotes are literal. Double quotes would not survive a local .cmd shim.
func quotePath(path string) (string, error) {
	if path == "" || strings.ContainsAny(path, "'\"%!\r\n") {
		return "", errors.New("the path on the other machine has characters that cannot be quoted safely")
	}
	return "'" + path + "'", nil
}

// base is the ref for the new worktree: the SHA when the machine has it,
// otherwise the branch, which Pane fetches.
func (p *prover) base(ctx context.Context) (string, error) {
	var repos struct {
		Repos []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
			Path string `json:"path"`
		} `json:"repos"`
	}
	if err := p.call(ctx, "repos", &repos, p.remote("repos", "list", "--json")...); err != nil {
		return "", err
	}
	for _, r := range repos.Repos {
		if r.Name != p.Repo && r.Path != p.Repo && strconv.Itoa(r.ID) != p.Repo {
			continue
		}
		path, err := quotePath(r.Path)
		if err != nil {
			return "", err
		}
		_, code, err := p.exec(ctx, "has-revision", "git -C "+path+" cat-file -e '"+p.Revision+"^{commit}'")
		if err != nil || code == 0 {
			return p.Revision, err
		}
		if p.Branch == "" {
			return "", fmt.Errorf("%s lacks the revision, and no branch on origin points at it: push it first", p.Machine)
		}
		return "origin/" + p.Branch, nil
	}
	return "", fmt.Errorf("%s has no saved repository %q", p.Machine, p.Repo)
}

var (
	errSetupRunning = errors.New("setup is still running, so the agent has no tab yet; run again once it does")
	errNoTab        = errors.New("the agent that Pane started has no tab: it was closed, or Pane restarted before it started")
	errSeveralTabs  = errors.New("several tabs could be the agent that Pane started; none is touched")
	errNoAgent      = errors.New("Pane never started the agent")
)

func (i createItem) pending() bool {
	return i.OK && i.PaneID != "" && i.PanelID == "" && i.AgentTab == "pending"
}

// paneFor returns the proof's Pane, creating it only if no launch was recorded.
func (p *prover) paneFor(ctx context.Context, name string) (createItem, error) {
	record := launchRecord{p.Machine, p.Repo, p.Agent, p.Revision, p.Branch, p.SessionID, name, nil}
	file := filepath.Join(p.StateDir, name+".json")
	switch data, err := os.ReadFile(file); {
	case err == nil:
		return p.find(ctx, name, file, data)
	case !errors.Is(err, fs.ErrNotExist):
		return createItem{}, err
	}
	base, err := p.base(ctx)
	if err != nil {
		return createItem{}, err
	}
	// Recorded before the call: a lost answer must never lead to a second Pane.
	// O_EXCL: of two runs at once, only one launches.
	if err := saveRecord(file, record, os.O_EXCL); err != nil {
		return createItem{}, fmt.Errorf("record the launch: %w", err)
	}
	item, err := p.create(ctx, name, base, 0)
	if err != nil {
		return createItem{}, errors.Join(fmt.Errorf("the launch of %q is uncertain; run again to look for it", name), err)
	}
	p.paneID, p.panelID = item.PaneID, item.PanelID
	record.Item = &item
	if err := saveRecord(file, record, os.O_TRUNC); err != nil {
		return item, fmt.Errorf("record the launch: %w", err)
	}
	if item.pending() {
		return item, errSetupRunning
	}
	if !item.OK || item.PaneID == "" || item.PanelID == "" {
		reason := "no pane or tab id"
		if item.Error != nil {
			reason = item.Error.Message
		}
		return item, fmt.Errorf("creating %q did not succeed: %s", name, reason)
	}
	return item, nil
}

// create makes a Pane without a task. timeout is how long Pane may take to
// answer; zero leaves it at Pane's default.
func (p *prover) create(ctx context.Context, name, base string, timeout time.Duration) (createItem, error) {
	var out struct {
		Items []createItem `json:"items"`
	}
	args := p.remote("panes", "create", "--repo", p.Repo, "--name", name,
		"--base-branch", base, "--agent", p.Agent, "--wait-ready", "--source", "agent", "--yes", "--json")
	if timeout > 0 {
		// Not "--timeout", which bounds only "--wait".
		args = append(args, "--timeout-ms", strconv.FormatInt(timeout.Milliseconds(), 10))
	}
	err := p.call(ctx, "create", &out, args...)
	if err == nil && len(out.Items) != 1 {
		err = errors.New("the create result does not name one pane")
	}
	if err != nil {
		return createItem{}, err
	}
	return out.Items[0], nil
}

func saveRecord(file string, record launchRecord, flag int) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|flag, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}

// find looks up the Pane of a recorded launch by name. The recorded answer is
// checked again, and readiness is read afresh.
func (p *prover) find(ctx context.Context, name, file string, data []byte) (createItem, error) {
	var record launchRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return createItem{}, fmt.Errorf("launch record %s: %w", file, err)
	}
	if record.Machine != p.Machine || record.Repo != p.Repo {
		launched := ""
		if record.Item != nil && record.Item.PaneID != "" {
			launched = " (pane " + record.Item.PaneID + ")"
		}
		return createItem{}, fmt.Errorf("archive that pane and delete the record file %s to launch again, or rerun as before: this proof was already launched with --machine %s --repo %s%s",
			file, record.Machine, record.Repo, launched)
	}
	panes, err := p.panes(ctx, "find")
	if err != nil {
		return createItem{}, err
	}
	var ids []string
	for _, pane := range panes {
		if pane.Name == name {
			ids = append(ids, pane.PaneID)
		}
	}
	if len(ids) != 1 {
		return createItem{}, fmt.Errorf("a launch of %q was recorded and %s has %d panes of that name; no new one is created. Check that machine, and delete %s only if nothing is starting there", name, p.Machine, len(ids), file)
	}
	p.paneID = ids[0]
	item := record.Item
	if item == nil || item.PaneID != p.paneID {
		return createItem{}, fmt.Errorf("the create answer for %q was lost, so its association cannot be checked; archive the pane, delete %s and run again", name, file)
	}
	if !item.OK {
		return createItem{}, fmt.Errorf("creating %q did not succeed; archive the pane, delete %s and run again", name, file)
	}
	if item.pending() {
		panel, err := p.agentPanel(ctx)
		if err != nil {
			return createItem{}, err
		}
		item.PanelID = panel
	}
	if item.PanelID == "" {
		return createItem{}, fmt.Errorf("the create answer for %q has no tab; archive the pane, delete %s and run again", name, file)
	}
	p.panelID = item.PanelID
	p.logf("found the pane of an earlier launch: %s", p.paneID)
	var ready struct {
		OK      bool `json:"ok"`
		Matched bool `json:"matched"`
	}
	if err := p.wait(ctx, "ready", &ready, "--for", "ready"); err != nil {
		return createItem{}, err
	}
	item.Readiness = &struct {
		OK bool `json:"ok"`
	}{ready.OK && ready.Matched}
	return *item, nil
}

// agentPanel finds the tab that Pane opened after setup, for a create answer
// that did not name it. Someone else may have opened a tab running the same
// agent, so only a tab marked as opened by an agent counts, as Pane marks the
// one it starts for a create with "--source agent", and only if just one does.
func (p *prover) agentPanel(ctx context.Context) (string, error) {
	var out struct {
		Panels []struct {
			PanelID   string `json:"panelId"`
			AgentType string `json:"agentType"`
			OpenedBy  *struct {
				Source  string `json:"source"`
				PanelID string `json:"panelId"`
			} `json:"openedBy"`
		} `json:"panels"`
		AgentTab       string `json:"agentTab"`
		AgentTabReason string `json:"agentTabReason"`
	}
	if err := p.call(ctx, "panels", &out, p.remote("panels", "list", "--pane", p.paneID, "--json")...); err != nil {
		return "", err
	}
	switch out.AgentTab {
	case "failed":
		return "", fmt.Errorf("%w: %s", errNoAgent, out.AgentTabReason)
	case "pending":
		return "", errSetupRunning
	}
	here := map[string]bool{}
	for _, panel := range out.Panels {
		here[panel.PanelID] = true
	}
	var found []string
	for _, panel := range out.Panels {
		// An agent in this Pane opened its own tabs, not the one Pane started.
		by := panel.OpenedBy
		if panel.AgentType == p.Agent && panel.PanelID != "" && by != nil && by.Source == "agent" && !here[by.PanelID] {
			found = append(found, panel.PanelID)
		}
	}
	switch len(found) {
	case 0:
		return "", errNoTab
	case 1:
		return found[0], nil
	}
	return "", errSeveralTabs
}

type listedPane struct {
	PaneID       string `json:"paneId"`
	Name         string `json:"name"`
	WorktreePath string `json:"worktreePath"`
}

func (p *prover) panes(ctx context.Context, step string) ([]listedPane, error) {
	var out struct {
		Panes []listedPane `json:"panes"`
	}
	err := p.call(ctx, step, &out, p.remote("panes", "list", "--repo", p.Repo, "--json")...)
	return out.Panes, err
}

func (p *prover) wait(ctx context.Context, step string, out any, condition ...string) error {
	args := append(p.remote("panels", "wait", "--panel", p.panelID), condition...)
	args = append(args, "--timeout-ms", strconv.FormatInt(readyTimeout.Milliseconds(), 10), "--json")
	return p.call(ctx, step, out, args...)
}

func (p *prover) overview(ctx context.Context) ([]overviewPane, error) {
	var out struct {
		Panes []overviewPane `json:"panes"`
	}
	if err := p.call(ctx, "overview", &out, "sessions", "overview", "--session", p.SessionID, "--json"); err != nil {
		return nil, err
	}
	var mine []overviewPane
	for _, pane := range out.Panes {
		if pane.PaneID == p.paneID {
			mine = append(mine, pane)
		}
	}
	return mine, nil
}

var spaces = regexp.MustCompile(`[\s_]+`)

// typedName is how Pane compares machine names, so that the label "Linux Laptop"
// is the machine typed as linux-laptop.
func typedName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if short, ok := strings.CutSuffix(name, ".local"); ok {
		name = short
	} else {
		name = strings.TrimSuffix(name, ".")
	}
	return spaces.ReplaceAllString(name, "-")
}

// mismatch is a check that failed on what Pane answered, so that asking again
// would not help. Any other error of verify may pass later.
type mismatch struct{ error }

func mismatchf(format string, args ...any) error { return mismatch{fmt.Errorf(format, args...)} }

// verify returns the worktree path once readiness, ownership and HEAD all hold.
func (p *prover) verify(ctx context.Context, item createItem) (string, error) {
	if item.Readiness == nil || !item.Readiness.OK {
		return "", errors.New("the agent is not ready")
	}
	if err := p.associated(item); err != nil {
		return "", err
	}
	return p.owned(ctx)
}

// associated checks the association that the create answer reports.
func (p *prover) associated(item createItem) error {
	switch a := item.Association; {
	case a == nil:
		return mismatchf("the create result has no association")
	case !a.OK || a.Code != "":
		return mismatchf("association failed: %s %s", a.Code, a.Error)
	case a.SessionID != p.SessionID:
		return mismatchf("associated with Session %q, not this one", a.SessionID)
	case typedName(a.Machine) != typedName(p.Machine):
		return mismatchf("associated from machine %q, not %q", a.Machine, p.Machine)
	}
	return nil
}

// member checks that this Session's overview shows the Pane, once, online on the
// machine.
func (p *prover) member(ctx context.Context) error {

	mine, err := p.overview(ctx)
	if err != nil {
		return err
	}
	if len(mine) != 1 {
		return fmt.Errorf("the pane appears %d times in this Session's overview, not once", len(mine))
	}
	m := mine[0].Machine
	if mine[0].Missing || m == nil || typedName(m.Label) != typedName(p.Machine) || m.State != "online" {
		return fmt.Errorf("the overview does not show the pane online on %q", p.Machine)
	}
	return nil
}

// owned returns the worktree path once membership and HEAD hold.
func (p *prover) owned(ctx context.Context) (string, error) {
	if err := p.member(ctx); err != nil {
		return "", err
	}

	panes, err := p.panes(ctx, "worktree")
	if err != nil {
		return "", err
	}
	worktree := ""
	for _, pane := range panes {
		if pane.PaneID == p.paneID {
			worktree = pane.WorktreePath
		}
	}
	path, err := quotePath(worktree)
	if err != nil {
		return "", err
	}
	head, code, err := p.exec(ctx, "head", "git -C "+path+" rev-parse HEAD")
	if err != nil {
		return "", err
	}
	if code != 0 || head != p.Revision {
		return "", mismatchf("worktree HEAD is %q, not %s", head, p.Revision)
	}
	return worktree, nil
}

// talk tests terminal input, a reply and an exit report, in that order. Runpane
// gives no message id across machines, so the reply is read from the screen. The
// words to look for never appear in the text sent, so its echo cannot match.
func (p *prover) talk(ctx context.Context) error {
	reply, exit := "REPLY-"+p.Nonce, "proof-exit-"+p.Nonce
	text := "Pane ownership proof. First answer with one line that joins the word REPLY, a hyphen and " + p.Nonce +
		". Then run this command: runpane report --state done --summary " + exit

	var sent struct {
		OK bool `json:"ok"`
	}
	if err := p.call(ctx, "submit", &sent, p.remote("panels", "submit", "--panel", p.panelID, "--text", text, "--yes", "--json")...); err != nil {
		return fmt.Errorf("terminal input: %w", err)
	}
	if !sent.OK {
		return errors.New("terminal input: Pane could not verify the text was submitted")
	}
	p.logf("terminal input delivered")

	var seen struct {
		OK      bool `json:"ok"`
		Matched bool `json:"matched"`
	}
	if err := p.wait(ctx, "reply", &seen, "--for", "text", "--contains", reply); err != nil {
		return fmt.Errorf("reply: %w", err)
	}
	if !seen.OK || !seen.Matched {
		return errors.New("reply: the agent did not answer in time")
	}
	p.logf("reply read from the agent's screen; `runpane reply` is not tested, as Pane gives no message ID across machines")

	for range reportPolls {
		mine, err := p.overview(ctx)
		if err != nil {
			return fmt.Errorf("exit report: %w", err)
		}
		if len(mine) == 1 && mine[0].Report != nil && mine[0].Report.State == "done" && strings.Contains(mine[0].Report.Summary, exit) {
			p.logf("exit report received")
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.Clock.After(reportPoll):
		}
	}
	return errors.New("exit report: it did not reach this Session in time")
}

func (p *prover) logf(format string, args ...any) {
	fmt.Fprintf(p.Log, format+"\n", args...)
}

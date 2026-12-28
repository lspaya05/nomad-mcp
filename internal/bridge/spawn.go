package bridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/clock"
	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// SpawnHub is what the Spawner needs from the hub, as one lead Session.
type SpawnHub interface {
	SpawnOffer(ctx context.Context) (contract.SpawnOffer, error)
	SubmitSpawn(ctx context.Context, r contract.SpawnRequest) (contract.RunResponse, error)
	Status(ctx context.Context, r contract.StatusRequest) (contract.StatusResponse, error)
	Claim(ctx context.Context, runID string, r contract.ClaimRequest) (contract.Claim, error)
	Update(ctx context.Context, runID string, r contract.UpdateRequest) (contract.Claim, error)
}

const (
	// watchEvery is how often a held run is looked at.
	watchEvery = 5 * time.Second
	// createTimeout is how long Pane may take to answer a create. A worktree that
	// takes longer is made all the same, but its Pane never joins the Session.
	createTimeout = 10 * time.Minute
	// createSettle is how long a create whose answer was lost may still produce
	// its Pane, which until Pane gives up waiting is listed nowhere. Only then
	// does the absence of one mean there is none.
	createSettle = createTimeout + 5*time.Minute
	// readyCheck bounds one wait for the agent, so that a cancel is not held up.
	readyCheck = 5 * time.Second
)

// Spawner launches and watches the Panes of one lead Session's spawn runs. Every
// decision is read from the hub, so a new Spawner carries on where another
// stopped. It never creates a Pane or sends a task a second time.
type Spawner struct {
	Hub       SpawnHub
	Runpane   CommandRunner
	Clock     clock.Clock
	Log       *slog.Logger
	SessionID string
	Root      string // the lead's worktree, for resolving revisions

	holder string
	// offered is set by Start when the hub has spawn turned on.
	offered bool

	ctx      context.Context // nil until Start
	wg       sync.WaitGroup
	mu       sync.Mutex
	watching map[string]bool
	noted    map[string]string // the note last sent for each run
}

// NewSpawner returns a Spawner with its own holder ID.
func NewSpawner(hub SpawnHub, runpane CommandRunner, c clock.Clock, log *slog.Logger, sessionID, root string) *Spawner {
	var id [16]byte
	rand.Read(id[:])
	return &Spawner{
		Hub: hub, Runpane: runpane, Clock: c, Log: log, SessionID: sessionID, Root: root,
		holder: hex.EncodeToString(id[:]), watching: map[string]bool{}, noted: map[string]string{},
	}
}

// Start asks the hub whether spawn is on and watches the Session's unfinished
// spawn runs until ctx ends. It watches them also while spawn is off, so that
// they can still finish. A hub that does not answer offers nothing, and is asked
// again for the runs until it does.
func (s *Spawner) Start(ctx context.Context) {
	s.ctx = ctx
	offer, err := s.recover(ctx)
	if err == nil {
		s.offered = offer.Enabled
		return
	}
	s.Log.Warn("spawn is not offered: the hub did not say whether it is on", "error", err)
	s.wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.Clock.After(contract.ClaimLease):
			}
			if _, err := s.recover(ctx); err == nil {
				return
			}
		}
	})
}

// recover watches the runs the hub still has open.
func (s *Spawner) recover(ctx context.Context) (contract.SpawnOffer, error) {
	ctx, cancel := context.WithTimeout(ctx, readyCheck)
	defer cancel()
	offer, err := s.Hub.SpawnOffer(ctx)
	for _, id := range offer.Runs {
		s.Watch(id)
	}
	return offer, err
}

// Wait returns once every watcher has stopped, after Start's context ends.
func (s *Spawner) Wait() { s.wg.Wait() }

// Spawn resolves the revision, submits the run and watches it.
func (s *Spawner) Spawn(ctx context.Context, r contract.SpawnRequest) (contract.RunResponse, error) {
	sha, err := s.resolve(ctx, r.Revision)
	if err != nil {
		return contract.RunResponse{}, err
	}
	r.Revision = sha
	resp, err := s.Hub.SubmitSpawn(ctx, r)
	if err != nil {
		return contract.RunResponse{}, err
	}
	s.Watch(resp.RunID)
	return resp, nil
}

func (s *Spawner) resolve(ctx context.Context, revision string) (string, error) {
	if fullSHA.MatchString(revision) {
		return revision, nil
	}
	out, err := NewSnapshotBuilder(s.Root).git(ctx, "rev-parse", "--verify", "--quiet", revision+"^{commit}")
	if sha := strings.TrimSpace(string(out)); err == nil && fullSHA.MatchString(sha) {
		return sha, nil
	}
	return "", contract.NewError(contract.CodeInvalidArgument, "the revision is not a commit of this worktree's repository")
}

// branch returns a branch on origin whose tip is the commit, for a machine that
// lacks it, or "".
func (s *Spawner) branch(ctx context.Context, sha string) string {
	out, err := NewSnapshotBuilder(s.Root).git(ctx, "for-each-ref", "--points-at", sha,
		"--format=%(refname)", "refs/remotes/origin")
	if err != nil {
		return ""
	}
	for ref := range strings.FieldsSeq(string(out)) {
		name, ok := strings.CutPrefix(ref, "refs/remotes/origin/")
		if ok && name != "HEAD" && selector.MatchString(name) {
			return name
		}
	}
	return ""
}

// Watch follows a run in the background until it ends. It does nothing before
// Start.
func (s *Spawner) Watch(runID string) {
	if s.ctx == nil || s.ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watching[runID] {
		return
	}
	s.watching[runID] = true
	s.wg.Go(func() {
		defer func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.watching, runID)
		}()
		s.watch(s.ctx, runID)
	})
}

func (s *Spawner) watch(ctx context.Context, runID string) {
	for ctx.Err() == nil {
		stop := s.heartbeat(ctx, runID)
		done, held, err := s.Step(ctx, runID)
		stop()
		if done {
			return
		}
		if err != nil {
			s.Log.Warn("spawn run not advanced; will retry", "run", runID, "error", err)
		}
		if !held {
			// Long-poll while nothing can be claimed yet.
			status, err := s.Hub.Status(ctx, contract.StatusRequest{RunID: runID})
			switch {
			case contract.CodeOf(err) == contract.CodeNotFound || (err == nil && status.State.Terminal()):
				return
			case err == nil && status.State != contract.StateRunning && status.State != contract.StateCanceling:
				_, err = s.Hub.Status(ctx, contract.StatusRequest{RunID: runID, WaitMS: contract.MaxWaitMS})
				if err == nil {
					continue
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-s.Clock.After(watchEvery):
		}
	}
}

// heartbeat renews a held claim while a step is in a long Pane call. It only
// renews: the step's own claim comes first.
func (s *Spawner) heartbeat(ctx context.Context, runID string) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.Clock.After(contract.HeartbeatEvery):
			}
			if _, err := s.Hub.Claim(ctx, runID, contract.ClaimRequest{Holder: s.holder}); err != nil && ctx.Err() == nil {
				s.Log.Warn("heartbeat failed", "run", runID, "error", err)
			}
		}
	}()
	return func() { cancel(); <-done }
}

// Step claims the run if it can and does the next thing for it. done means the
// run needs no more watching, held that this Spawner holds its claim.
func (s *Spawner) Step(ctx context.Context, runID string) (done, held bool, err error) {
	claim, err := s.Hub.Claim(ctx, runID, contract.ClaimRequest{Holder: s.holder})
	switch contract.CodeOf(err) {
	case "":
	case contract.CodeClaimRefused:
		return false, false, nil
	case contract.CodeNotFound:
		return true, false, nil
	default:
		return false, false, err
	}
	if claim.State.Terminal() {
		return true, false, nil
	}
	w := &worker{Spawner: s, claim: claim, pane: &prover{
		ProveConfig: ProveConfig{
			Machine: claim.Machine, Repo: claim.Repo, Agent: claim.Agent, Revision: claim.Revision,
			SessionID: s.SessionID, Runpane: s.Runpane, Clock: s.Clock, Log: io.Discard,
		},
		paneID: claim.PaneID, panelID: claim.PanelID,
	}}
	return false, true, w.act(ctx)
}

// worker is one look at a held run.
type worker struct {
	*Spawner
	claim contract.Claim
	pane  *prover // shares its Pane commands and checks with "prove"
}

func (w *worker) act(ctx context.Context) error {
	canceling := w.claim.State == contract.StateCanceling
	switch w.claim.Step {
	case contract.StepClaimed:
		if canceling {
			return nil // nothing was started, so the hub ends it
		}
		return w.launch(ctx)
	case contract.StepCreating:
		return w.find(ctx)
	}
	if canceling {
		return w.close(ctx, "canceled")
	}
	switch w.claim.Step {
	case contract.StepCreated:
		return w.deliver(ctx)
	case contract.StepSending:
		return w.monitor(ctx, "whether the task was delivered is unknown; it is not sent again. Check the pane")
	case contract.StepSent:
		return w.monitor(ctx, "")
	}
	return fmt.Errorf("unknown step %q", w.claim.Step)
}

func (w *worker) update(ctx context.Context, u contract.UpdateRequest) error {
	u.Holder = w.holder
	u.Note = contract.OneLine(u.Note, contract.MaxReasonBytes)
	claim, err := w.Hub.Update(ctx, w.claim.RunID, u)
	if err == nil {
		// The task stays with the worker that was given it.
		claim.Task = w.claim.Task
		w.claim = claim
		// A step without a note leaves the hub's note as it was.
		if u.Note != "" || (u.Step == contract.StepUnclaimed && u.End == "") {
			w.mu.Lock()
			w.noted[w.claim.RunID] = u.Note
			w.mu.Unlock()
		}
	}
	return err
}

// note says on the hub why a run is waiting. It is sent only when it changes.
func (w *worker) note(ctx context.Context, note string) error {
	note = contract.OneLine(note, contract.MaxReasonBytes)
	w.mu.Lock()
	old, ok := w.noted[w.claim.RunID]
	w.mu.Unlock()
	if ok && old == note {
		return nil
	}
	return w.update(ctx, contract.UpdateRequest{Note: note})
}

func (w *worker) end(ctx context.Context, end contract.End, note string) error {
	return w.update(ctx, contract.UpdateRequest{End: end, Note: note})
}

// launch creates the Pane, having stored the intent on the hub first.
func (w *worker) launch(ctx context.Context) error {
	p := w.pane
	p.Branch = w.branch(ctx, p.Revision)
	err := p.preflight(ctx)
	base := ""
	if err == nil {
		base, err = p.base(ctx)
	}
	if err != nil {
		w.Log.Warn("spawn cannot start", "run", w.claim.RunID, "error", err)
		return w.end(ctx, contract.EndExited, "nothing was started: "+err.Error())
	}
	recorded := w.Clock.Now()
	if err := w.update(ctx, contract.UpdateRequest{Step: contract.StepCreating}); err != nil {
		return err
	}
	// Renewed just before the call: a bridge that stalled must not create a Pane
	// for a run that another has since given up on.
	claim, err := w.Hub.Claim(ctx, w.claim.RunID, contract.ClaimRequest{Holder: w.holder})
	switch {
	case err != nil:
		return err
	case claim.State == contract.StateCanceling:
		return w.end(ctx, contract.EndExited, "canceled")
	case claim.State != contract.StateRunning:
		return nil
	case w.Clock.Now().Sub(recorded) >= contract.ClaimLease:
		return w.end(ctx, contract.EndExited, "nothing was started: this bridge stalled before it could create the pane")
	}
	item, err := p.create(ctx, w.claim.RunID, base, createTimeout)
	if err != nil {
		return fmt.Errorf("the create answer is lost, looking for the pane next: %w", err)
	}
	if item.PaneID == "" || (!item.OK && !item.pending()) {
		return w.note(ctx, "Pane did not confirm the create; looking for the pane")
	}
	p.paneID, p.panelID = item.PaneID, item.PanelID
	if err := p.associated(item); err != nil {
		// The create answer names the pane as this run's own.
		return w.abort(ctx, contract.UpdateRequest{Step: contract.StepCreated, PaneID: item.PaneID, PanelID: item.PanelID}, err)
	}
	created := contract.UpdateRequest{Step: contract.StepCreated, PaneID: item.PaneID, PanelID: item.PanelID}
	if err := w.update(ctx, created); err != nil || item.pending() {
		return err
	}
	if w.claim.State == contract.StateCanceling {
		return w.close(ctx, "canceled")
	}
	return w.deliver(ctx)
}

// find looks for the Pane of a launch whose answer never arrived. The run ID is
// its name. It is given the task only if this Session shows it on the run's
// machine.
func (w *worker) find(ctx context.Context) error {
	p := w.pane
	var out struct {
		Panes         []listedPane `json:"panes"`
		LateCreations []struct {
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"lateCreations"`
	}
	if err := p.call(ctx, "find", &out, p.remote("panes", "list", "--repo", p.Repo, "--json")...); err != nil {
		return errors.Join(err, w.note(ctx, "cannot reach the machine to look for the pane"))
	}
	var ids []string
	for _, pane := range out.Panes {
		if pane.Name == w.claim.RunID {
			ids = append(ids, pane.PaneID)
		}
	}
	switch {
	case len(ids) > 1:
		return w.note(ctx, "several panes have this run's name; none is touched. Archive the extra ones")
	case len(ids) == 0:
		for _, late := range out.LateCreations {
			if late.Name != w.claim.RunID {
				continue
			}
			if late.State == "failed" {
				return w.end(ctx, contract.EndExited, "Pane could not create the worktree")
			}
			return w.note(ctx, "Pane is still creating the worktree")
		}
		if time.Duration(w.claim.StepAgeMS)*time.Millisecond >= createSettle {
			return w.end(ctx, contract.EndExited, "no pane was created")
		}
		return w.note(ctx, "looking for the pane")
	}
	p.paneID = ids[0]
	mine, err := p.overview(ctx)
	if err != nil {
		return errors.Join(err, w.note(ctx, "cannot read this Session's overview"))
	}
	if len(mine) == 0 {
		// Pane records a member of a Session on another machine only once its
		// create has answered, so this one never will be. It gets no task.
		if w.claim.State == contract.StateCanceling {
			if err := w.update(ctx, contract.UpdateRequest{Step: contract.StepCreated, PaneID: p.paneID}); err != nil {
				return err
			}
			return w.close(ctx, "canceled")
		}
		return w.abort(ctx, contract.UpdateRequest{Step: contract.StepCreated, PaneID: p.paneID},
			errors.New("Pane was slow to make the pane or its answer was lost, so it never joined this Session; a new request_id starts over"))
	}
	if err := p.member(ctx); err != nil {
		w.Log.Warn("spawn pane not adopted", "run", w.claim.RunID, "error", err)
		return w.note(ctx, "a pane has this run's name but this Session does not show it as expected; it is not touched")
	}
	if err := w.update(ctx, contract.UpdateRequest{Step: contract.StepCreated, PaneID: p.paneID}); err != nil {
		return err
	}
	if w.claim.State == contract.StateCanceling {
		return w.close(ctx, "canceled")
	}
	return w.deliver(ctx)
}

// tab finds the agent's tab if the create answer had none yet. A Pane that was
// closed meanwhile, or whose agent Pane could not start, ends the run.
func (w *worker) tab(ctx context.Context) (found bool, err error) {
	p := w.pane
	if p.panelID != "" {
		return true, nil
	}
	if present, err := w.present(ctx); err != nil || !present {
		if err == nil {
			err = w.end(ctx, contract.EndExited, "the pane was closed before it had an agent")
		}
		return false, err
	}
	panel, err := p.agentPanel(ctx)
	if errors.Is(err, errSetupRunning) {
		return false, w.note(ctx, "setup is still running, so the agent has no tab yet")
	}
	if errors.Is(err, errNoTab) || errors.Is(err, errSeveralTabs) {
		// Nothing is guessed: the person can see which tab is which.
		return false, w.note(ctx, err.Error()+". Archive the pane to release it")
	}
	if errors.Is(err, errNoAgent) {
		return false, w.end(ctx, contract.EndExited, err.Error())
	}
	if err != nil {
		return false, err
	}
	p.panelID = panel
	return true, w.update(ctx, contract.UpdateRequest{PanelID: panel})
}

// deliver checks the Pane and then sends the task, once.
func (w *worker) deliver(ctx context.Context) error {
	p := w.pane
	if found, err := w.tab(ctx); !found || err != nil {
		return err
	}
	// Someone may have closed the Pane while it waited for its task.
	gone, waiting, err := w.gone(ctx)
	switch {
	case gone || err != nil:
		return err
	case waiting != "":
		return w.note(ctx, waiting)
	}
	var ready struct {
		OK      bool `json:"ok"`
		Matched bool `json:"matched"`
	}
	args := append(p.remote("panels", "wait", "--panel", p.panelID), "--for", "ready",
		"--timeout-ms", fmt.Sprint(readyCheck.Milliseconds()), "--json")
	if err := p.call(ctx, "ready", &ready, args...); err != nil {
		return err
	}
	if !ready.OK || !ready.Matched {
		return w.note(ctx, "the agent is not ready; check the pane for a prompt")
	}
	if _, err := p.owned(ctx); err != nil {
		var wrong mismatch
		if errors.As(err, &wrong) {
			return w.abort(ctx, contract.UpdateRequest{}, err)
		}
		return errors.Join(err, w.note(ctx, "waiting to verify the pane"))
	}
	task := w.claim.Task
	if err := w.update(ctx, contract.UpdateRequest{Step: contract.StepSending}); err != nil {
		return err
	}
	if err := w.send(ctx, task); err != nil {
		// Nothing of runpane's answer is logged: it may repeat the task.
		w.Log.Warn("task delivery unconfirmed", "run", w.claim.RunID)
		return w.note(ctx, "whether the task was delivered is unknown; it is not sent again. Check the pane")
	}
	return w.update(ctx, contract.UpdateRequest{Step: contract.StepSent})
}

// send passes the task in a file, never as an argument.
func (w *worker) send(ctx context.Context, task string) (err error) {
	f, err := os.CreateTemp("", "pane-cluster-task-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(f.Name())) }()
	_, err = io.WriteString(f, taskText(task))
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	var sent struct {
		OK bool `json:"ok"`
	}
	p := w.pane
	if err := p.call(ctx, "submit", &sent, p.remote("panels", "submit", "--panel", p.panelID, "--input-file", f.Name(), "--yes", "--json")...); err != nil {
		return err
	}
	if !sent.OK {
		return errors.New("Pane could not verify the text was submitted")
	}
	return nil
}

// taskText starts with fixed words, so that no task begins with a character the
// agent's input box treats as a command.
func taskText(task string) string {
	return "Your lead Session started you for this task:\n\n" + task +
		"\n\nWhen you have finished, run: runpane report --state done --summary \"<one line>\"" +
		"\nIf you cannot finish it, run it with --state failed instead. Use --state blocked while you wait for an answer." +
		"\nA done or failed report releases the capacity held for you.\n"
}

// abort closes a Pane that must not get the task, keeping its worktree. The
// decision is stored first, so that no later look sends the task after all.
func (w *worker) abort(ctx context.Context, record contract.UpdateRequest, cause error) error {
	w.Log.Warn("spawn stopped before the task was sent", "run", w.claim.RunID, "error", cause)
	record.Abort, record.Note = true, "stopped before the task was sent: "+cause.Error()
	if err := w.update(ctx, record); err != nil {
		return err
	}
	return w.close(ctx, record.Note)
}

type listedPanel struct {
	PanelID     string `json:"panelId"`
	AgentType   string `json:"agentType"`
	Initialized *bool  `json:"initialized"`
	Running     *bool  `json:"running"`
	Paused      any    `json:"paused"`
}

// stopped reports whether the tab's agent ended by itself. A tab that Pane has
// not started, as after a restart of Pane, or that it paused can be resumed, so
// neither has ended.
func (l listedPanel) stopped() bool {
	return l.Initialized != nil && *l.Initialized && l.Running != nil && !*l.Running && l.Paused == nil
}

// present reports whether the machine still has the run's Pane.
func (w *worker) present(ctx context.Context) (bool, error) {
	panes, err := w.pane.panes(ctx, "pane")
	if err != nil {
		return false, err
	}
	for _, pane := range panes {
		if pane.PaneID == w.pane.paneID {
			return true, nil
		}
	}
	return false, nil
}

// terminal reads the run's own tab. found is false when the Pane or the tab is
// gone, which confirms that its process ended.
func (w *worker) terminal(ctx context.Context) (panel listedPanel, found bool, err error) {
	p := w.pane
	if present, err := w.present(ctx); err != nil || !present {
		return panel, false, err
	}
	var out struct {
		Panels []listedPanel `json:"panels"`
	}
	if err := p.call(ctx, "panels", &out, p.remote("panels", "list", "--pane", p.paneID, "--json")...); err != nil {
		return panel, false, err
	}
	for _, panel := range out.Panels {
		if panel.PanelID == p.panelID {
			return panel, true, nil
		}
	}
	return panel, false, nil
}

// close closes exactly the run's tab and ends the run only once that is
// verified. The worktree stays.
func (w *worker) close(ctx context.Context, reason string) error {
	p := w.pane
	if p.paneID == "" {
		return errors.New("no pane is known to close")
	}
	if p.panelID == "" {
		if found, err := w.tab(ctx); !found || err != nil {
			return err
		}
	}
	panel, found, err := w.terminal(ctx)
	if err != nil {
		return errors.Join(err, w.note(ctx, "cannot confirm that the terminal ended: the machine does not answer"))
	}
	if !found {
		return w.end(ctx, contract.EndExited, reason)
	}
	if panel.AgentType != "" && panel.AgentType != p.Agent {
		return w.note(ctx, "the tab runs another agent now; it is not touched. Close it yourself")
	}
	var closed struct {
		OK bool `json:"ok"`
	}
	closeErr := p.call(ctx, "close", &closed, p.remote("panels", "close", "--panel", p.panelID,
		"--force", "--source", "agent", "--yes", "--json")...)
	panel, found, err = w.terminal(ctx)
	if err == nil && (!found || panel.stopped()) {
		return w.end(ctx, contract.EndExited, reason)
	}
	return errors.Join(closeErr, err, w.note(ctx, "the close is not confirmed; trying again"))
}

// monitor ends the run when the worker reports done or failed, or its terminal
// is gone.
func (w *worker) monitor(ctx context.Context, note string) error {
	p := w.pane
	mine, err := p.overview(ctx)
	if err != nil {
		return err
	}
	for _, pane := range mine {
		reports := []*paneReport{pane.Report}
		for _, panel := range pane.Panels {
			if panel.Report != nil {
				panel.Report.PanelID = panel.PanelID
				reports = append(reports, panel.Report)
			}
		}
		for _, r := range reports {
			if r == nil || r.PanelID != p.panelID {
				continue
			}
			switch r.State {
			case "done":
				return w.end(ctx, contract.EndDone, "")
			case "failed":
				return w.end(ctx, contract.EndFailed, "")
			}
		}
	}
	gone, waiting, err := w.gone(ctx)
	if gone || err != nil {
		return err
	}
	return w.note(ctx, orElse(note, waiting))
}

// gone ends the run if its terminal ended by itself. waiting is why a tab that
// still exists has no running agent.
func (w *worker) gone(ctx context.Context) (gone bool, waiting string, err error) {
	panel, found, err := w.terminal(ctx)
	if err != nil {
		return false, "", errors.Join(err, w.note(ctx, "the machine does not answer"))
	}
	if !found || panel.stopped() {
		return true, "", w.end(ctx, contract.EndExited, "")
	}
	if panel.Initialized != nil && !*panel.Initialized {
		return false, "Pane has not started the tab, as after a restart of Pane; resume it or close it", nil
	}
	return false, "", nil
}

func orElse(s, other string) string {
	if s != "" {
		return s
	}
	return other
}

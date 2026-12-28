package hub

// Spawn runs. The reservation is a child job like any other; what differs is
// that the hub cannot see the worker it stands for. The bridge that holds the
// run's claim does, so once a launch may have happened only that bridge, or the
// operator, ends the run.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// Nodes changes which nodes take new placements, for the quarantine of a node
// whose worker lost its reservation. internal/nomad implements it.
type Nodes interface {
	// Eligible reports whether the node takes new placements. A node that the
	// scheduler does not know takes none.
	Eligible(ctx context.Context, nodeID string) (bool, error)
	// Exclude stops new placements on the node.
	Exclude(ctx context.Context, nodeID string) error
	// Restore lets the node take placements again, unless it is draining or was
	// drained after since.
	Restore(ctx context.Context, nodeID string, since time.Time) error
}

// SetNodes gives the hub its node control. Call it before Run.
func (h *Hub) SetNodes(n Nodes) { h.nodes = n }

// Whose job it is to restore an excluded node.
const (
	quarantineNone   = iota
	quarantineWanted // not looked at yet
	quarantineOurs   // the hub excluded the node and restores it
	quarantineOther  // the node took no placements already
)

type spawnRow struct {
	RunID, Agent, Repo, Revision, Task string
	Step                               contract.Step
	Holder, NodeID, Machine            string
	PaneID, PanelID                    string
	// Times are Unix milliseconds, 0 if it has not happened.
	BeatAt, ReadyAt, StepAt, QuarantinedAt int64
	Lost                                   bool // the reservation went away under a worker
	Quarantine                             int
	// AbortReason is why the Pane must not get the task, or "".
	AbortReason string
}

func (s spawnRow) info() *contract.SpawnInfo {
	return &contract.SpawnInfo{Step: s.Step, Machine: s.Machine, PaneID: s.PaneID, PanelID: s.PanelID}
}

func isSpawn(r *run) bool { return r.Template == contract.ReserveTemplate }

func (s *Store) spawn(ctx context.Context, runID string) (spawnRow, error) {
	v := spawnRow{RunID: runID}
	err := s.db.QueryRowContext(ctx, `SELECT agent, repo, revision, task, step, holder, node_id, machine, pane_id,
		panel_id, beat_at, ready_at, step_at, quarantined_at, lost, quarantine, abort_reason FROM spawns WHERE run_id = ?`, runID).Scan(
		&v.Agent, &v.Repo, &v.Revision, &v.Task, &v.Step, &v.Holder, &v.NodeID, &v.Machine, &v.PaneID,
		&v.PanelID, &v.BeatAt, &v.ReadyAt, &v.StepAt, &v.QuarantinedAt, &v.Lost, &v.Quarantine, &v.AbortReason)
	return v, err
}

// saveSpawn writes the mutable columns. The caller holds the run's lock.
func (s *Store) saveSpawn(ctx context.Context, v spawnRow) error {
	return oneRow(s.db.ExecContext(ctx, `UPDATE spawns SET task = ?, step = ?, holder = ?, node_id = ?, machine = ?,
		pane_id = ?, panel_id = ?, beat_at = ?, ready_at = ?, step_at = ?, quarantined_at = ?, lost = ?, quarantine = ?,
		abort_reason = ? WHERE run_id = ?`,
		v.Task, v.Step, v.Holder, v.NodeID, v.Machine, v.PaneID, v.PanelID, v.BeatAt, v.ReadyAt, v.StepAt,
		v.QuarantinedAt, v.Lost, v.Quarantine, v.AbortReason, v.RunID))
}

// lostOn returns another unfinished run whose lost reservation was on the node,
// or "".
func (s *Store) lostOn(ctx context.Context, nodeID, except string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT s.run_id FROM spawns s JOIN runs r ON r.id = s.run_id
		WHERE s.node_id = ? AND s.lost AND s.run_id <> ? AND r.state NOT IN (?, ?, ?, ?) LIMIT 1`,
		nodeID, except, contract.StatePassed, contract.StateFailed, contract.StateInfraError, contract.StateCanceled).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ReleaseSpawn ends a spawn run whose worker the operator has checked is gone,
// such as one on a machine that will not come back. The running hub releases the
// reservation and the node on its next pass.
func (s *Store) ReleaseSpawn(ctx context.Context, runID string, now time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		r, err := queryRun(ctx, tx, "id = ?", runID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("no run %q", runID)
		}
		if err != nil {
			return err
		}
		var step contract.Step
		err = tx.QueryRowContext(ctx, "SELECT step FROM spawns WHERE run_id = ?", runID).Scan(&step)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (r.State.Terminal() || !step.Launched())) {
			return fmt.Errorf("run %s is not an unfinished spawn run with a worker; cancel it instead", runID)
		}
		if err != nil {
			return err
		}
		to, err := contract.FinalState(r.State, "", true)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE runs SET state = ?, reason = ?, finished_at = ?, stop_pending = 1 WHERE id = ?",
			to, "released by the hub's operator", now.UnixMilli(), runID)
		return err
	})
}

// observeReservation is observe for a spawn run.
func (h *Hub) observeReservation(ctx context.Context, r *run) error {
	sp, err := h.store.spawn(ctx, r.ID)
	if err != nil {
		return err
	}
	if sp.Lost {
		return h.hold(ctx, r, sp)
	}
	o, err := h.look(ctx, r.ChildID)
	gone := ""
	switch {
	case errors.Is(err, ErrChildNotFound):
		gone = "the scheduler no longer knows the reservation"
	case err != nil:
		return err
	default:
		replaced, err := h.sawAllocation(ctx, r, o.AllocationID)
		if err != nil {
			return err
		}
		switch {
		case replaced:
			gone = "the scheduler replaced the reservation"
		case o.State == ChildExited:
			gone = orElse(o.Reason, "the reservation ended")
		case o.State == ChildLost:
			gone = orElse(o.Reason, "the reservation was lost")
		}
	}
	if gone != "" {
		if !sp.Step.Launched() {
			// Nothing was started, and nothing will be: there is no replacement.
			return h.endReservation(ctx, r, gone)
		}
		sp.Lost = true
		if sp.NodeID != "" {
			sp.Quarantine = quarantineWanted
		}
		if err := h.store.saveSpawn(ctx, sp); err != nil {
			return err
		}
		r.Reason = contract.OneLine(gone, contract.MaxReasonBytes)
		if err := h.store.save(ctx, r.State, *r); err != nil {
			return err
		}
		return h.hold(ctx, r, sp)
	}
	switch o.State {
	case ChildQueued:
		if reason := contract.OneLine(o.Reason, contract.MaxReasonBytes); r.State == contract.StateQueued && r.Reason != reason {
			r.Reason = reason
			return h.store.save(ctx, r.State, *r)
		}
	case ChildRunning:
		if sp.ReadyAt == 0 {
			return h.ready(ctx, r, sp, o.NodeID)
		}
	}
	if sp.ReadyAt != 0 && sp.Holder == "" && h.since(sp.ReadyAt) >= contract.ClaimWindow {
		return h.endReservation(ctx, r, "no bridge claimed the reservation in time")
	}
	return nil
}

// ready maps a new reservation's node to its Pane machine and opens it to claims.
func (h *Hub) ready(ctx context.Context, r *run, sp spawnRow, nodeID string) error {
	if !h.policy.Spawn.Enabled {
		return h.endReservation(ctx, r, "spawn was turned off on this hub")
	}
	machine, ok := h.policy.Spawn.Nodes[nodeID]
	if !ok {
		return h.endReservation(ctx, r, "node "+nodeID+" has no Pane machine in the hub's config")
	}
	lost, err := h.store.lostOn(ctx, nodeID, r.ID)
	if err != nil {
		return err
	}
	if lost != "" {
		return h.endReservation(ctx, r, "the node is quarantined until run "+lost+" is reconciled")
	}
	sp.NodeID, sp.Machine, sp.ReadyAt = nodeID, machine, h.clock.Now().UnixMilli()
	if err := h.store.saveSpawn(ctx, sp); err != nil {
		return err
	}
	r.Reason = ""
	return h.move(ctx, r, contract.StateRunning)
}

// endReservation ends a run for which no worker exists, and stops its job.
func (h *Hub) endReservation(ctx context.Context, r *run, reason string) error {
	r.StopPending = true
	if err := h.finish(ctx, r, false, reason); err != nil {
		return err
	}
	return h.chase(ctx, r)
}

// hold keeps a run whose worker lost its reservation: the node stays out of new
// placements and the job stays stopped, so that nothing takes its place.
func (h *Hub) hold(ctx context.Context, r *run, sp spawnRow) error {
	if sp.Quarantine != quarantineNone {
		if h.nodes == nil {
			return errors.New("a node needs quarantine and the hub has no node control")
		}
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		eligible, err := h.nodes.Eligible(ctx, sp.NodeID)
		if err != nil {
			return err
		}
		if sp.Quarantine == quarantineWanted {
			// Recorded before the change, so that a crash cannot forget to restore.
			sp.Quarantine = quarantineOther
			if eligible {
				sp.Quarantine, sp.QuarantinedAt = quarantineOurs, h.clock.Now().UnixMilli()
			}
			if err := h.store.saveSpawn(ctx, sp); err != nil {
				return err
			}
		}
		if sp.Quarantine == quarantineOurs && eligible {
			if err := h.nodes.Exclude(ctx, sp.NodeID); err != nil {
				return err
			}
		}
	}
	if r.StopSent {
		return nil
	}
	switch err := h.stopChild(ctx, r.ChildID); {
	case errors.Is(err, ErrChildNotFound):
	case err != nil:
		return err
	}
	r.StopSent = true
	return h.store.save(ctx, r.State, *r)
}

// unquarantine gives a finished run's node back, or hands the duty to another
// run that still needs the node kept out.
func (h *Hub) unquarantine(ctx context.Context, r *run) error {
	sp, err := h.store.spawn(ctx, r.ID)
	if err != nil || sp.Quarantine == quarantineNone {
		return err
	}
	if sp.Quarantine == quarantineOurs {
		other, err := h.store.lostOn(ctx, sp.NodeID, r.ID)
		if err != nil {
			return err
		}
		if other != "" {
			if _, err := h.store.db.ExecContext(ctx, "UPDATE spawns SET quarantine = ?, quarantined_at = ? WHERE run_id = ?",
				quarantineOurs, sp.QuarantinedAt, other); err != nil {
				return err
			}
		} else {
			if h.nodes == nil {
				return errors.New("a node needs restoring and the hub has no node control")
			}
			ctx, cancel := context.WithTimeout(ctx, callTimeout)
			defer cancel()
			if err := h.nodes.Restore(ctx, sp.NodeID, time.UnixMilli(sp.QuarantinedAt)); err != nil {
				return err
			}
		}
	}
	sp.Quarantine = quarantineNone
	return h.store.saveSpawn(ctx, sp)
}

// lead refuses callers other than a lead Session.
func lead(who contract.Identity) error {
	if _, ok := who.Scope.Lead(); !ok {
		return contract.NewError(contract.CodePolicyDenied, "spawn is only for a lead Session")
	}
	return nil
}

func (h *Hub) spawnOffer(r *http.Request, who contract.Identity) (any, error) {
	offer := contract.SpawnOffer{}
	if lead(who) != nil {
		return offer, nil
	}
	offer.Enabled = h.policy.Spawn.Enabled
	rows, err := h.store.db.QueryContext(r.Context(), `SELECT id FROM runs WHERE client_id = ? AND scope = ? AND template = ?
		AND state NOT IN (?, ?, ?, ?) ORDER BY seq`, who.ClientID, string(who.Scope), contract.ReserveTemplate,
		contract.StatePassed, contract.StateFailed, contract.StateInfraError, contract.StateCanceled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		offer.Runs = append(offer.Runs, id)
	}
	return offer, rows.Err()
}

func (h *Hub) submitSpawn(r *http.Request, who contract.Identity) (any, error) {
	if err := lead(who); err != nil {
		return nil, err
	}
	var req contract.SpawnRequest
	if err := readJSON(r.Body, &req); err != nil {
		return nil, err
	}
	if err := req.ValidateResolved(); err != nil {
		return nil, err
	}
	ctx := context.WithoutCancel(r.Context())
	row, existing, err := h.insertSpawn(ctx, who, req)
	if err != nil {
		return nil, err
	}
	if !existing {
		if h.crash("submitted") {
			return nil, errCrash
		}
		if err := h.advance(ctx, row.ID); err != nil {
			h.log.Warn("run not dispatched yet", "run", row.ID, "err", err)
		}
		if row, err = h.store.run(ctx, row.ID); err != nil {
			return nil, err
		}
	}
	return contract.RunResponse{RunID: row.ID, State: row.State, Existing: existing, CertDays: h.certDays(r.Context())}, nil
}

// insertSpawn is insert for a spawn run. A request that is already known is
// answered also while spawn is off.
func (h *Hub) insertSpawn(ctx context.Context, who contract.Identity, req contract.SpawnRequest) (row run, existing bool, err error) {
	err = h.store.tx(ctx, func(tx *sql.Tx) error {
		old, err := queryRun(ctx, tx, "client_id = ? AND scope = ? AND request_id = ?", who.ClientID, string(who.Scope), req.RequestID)
		switch {
		case err == nil:
			if old.InputHash != req.InputHash() {
				return contract.NewError(contract.CodeRequestConflict, "request_id was used by run "+old.ID+" with different inputs")
			}
			row, existing = old, true
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if !h.policy.Spawn.Enabled {
			return contract.NewError(contract.CodePolicyDenied, "spawn is turned off on this hub")
		}
		if err := h.allowProfile(req.Profile); err != nil {
			return err
		}
		var revoked bool
		if err := tx.QueryRowContext(ctx, "SELECT revoked FROM clients WHERE name = ?", who.ClientID).Scan(&revoked); err != nil {
			return err
		}
		if revoked {
			return errUnauthorized
		}
		var pending, mine int
		if err := tx.QueryRowContext(ctx, `SELECT
				COUNT(*) FILTER (WHERE state = ?1),
				COUNT(*) FILTER (WHERE client_id = ?2 AND template = ?3 AND state NOT IN (?4, ?5, ?6, ?7))
			FROM runs`, contract.StatePending, who.ClientID, contract.ReserveTemplate,
			contract.StatePassed, contract.StateFailed, contract.StateInfraError, contract.StateCanceled,
		).Scan(&pending, &mine); err != nil {
			return err
		}
		now := h.clock.Now().UnixMilli()
		row = run{State: contract.StatePending, CreatedAt: now}
		if mine >= h.policy.Spawn.MaxPerClient {
			if pending >= h.policy.MaxQueued {
				return contract.NewError(contract.CodePolicyDenied, "too many runs are waiting; try again later")
			}
			row.Reason = "waiting for a free slot"
		}
		var random [16]byte
		rand.Read(random[:])
		row.ID = contract.NewRunID(random)
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs
			(id, client_id, scope, request_id, input_hash, template, profile, digest, state, reason, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?)`,
			row.ID, who.ClientID, string(who.Scope), req.RequestID, req.InputHash(), contract.ReserveTemplate, req.Profile,
			row.State, row.Reason, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO spawns (run_id, agent, repo, revision, task) VALUES (?, ?, ?, ?, ?)",
			row.ID, req.Agent, req.Repo, req.Revision, req.Task)
		return err
	})
	return row, existing, err
}

var errClaimRefused = contract.NewError(contract.CodeClaimRefused, "another bridge holds this run, or it cannot be claimed now")

// held locks a caller's spawn run and reads it.
func (h *Hub) held(ctx context.Context, who contract.Identity, runID string) (row run, sp spawnRow, unlock func(), err error) {
	if err := lead(who); err != nil {
		return run{}, spawnRow{}, nil, err
	}
	if err := contract.ValidateRunID(runID); err != nil {
		return run{}, spawnRow{}, nil, err
	}
	unlock = h.lock(runID)
	row, err = h.store.ownedRun(ctx, who, runID)
	if err == nil && !isSpawn(&row) {
		err = contract.NotFound()
	}
	if err == nil {
		sp, err = h.store.spawn(ctx, runID)
	}
	if err != nil {
		unlock()
		return run{}, spawnRow{}, nil, err
	}
	return row, sp, unlock, nil
}

func (h *Hub) claimView(r run, sp spawnRow) contract.Claim {
	c := contract.Claim{
		RunID: r.ID, State: r.State, SpawnInfo: *sp.info(),
		Agent: sp.Agent, Repo: sp.Repo, Revision: sp.Revision,
	}
	if !r.State.Terminal() {
		c.Task = sp.Task
	}
	if sp.StepAt != 0 {
		c.StepAgeMS = h.clock.Now().UnixMilli() - sp.StepAt
	}
	return c
}

// claimSpawn gives a ready reservation to one bridge, renews the holder's claim,
// or hands a lapsed one to another bridge of the same identity.
func (h *Hub) claimSpawn(r *http.Request, who contract.Identity) (any, error) {
	var req contract.ClaimRequest
	if err := readJSON(r.Body, &req); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	ctx := context.WithoutCancel(r.Context())
	row, sp, unlock, err := h.held(ctx, who, r.PathValue(contract.ParamRunID))
	if err != nil {
		return nil, err
	}
	defer unlock()
	if row.State.Terminal() {
		return h.claimView(row, sp), nil
	}
	now := h.clock.Now().UnixMilli()
	switch {
	case sp.Holder == req.Holder:
		sp.BeatAt = now
		err = h.store.saveSpawn(ctx, sp)
	case sp.Holder == "":
		// One statement decides between two claims, and against expiry.
		err = oneRow(h.store.db.ExecContext(ctx, `UPDATE spawns SET holder = ?, beat_at = ?, step = ?, step_at = ?
			WHERE run_id = ? AND holder = '' AND ready_at > ?
			AND EXISTS (SELECT 1 FROM runs WHERE id = spawns.run_id AND state = ?)`,
			req.Holder, now, contract.StepClaimed, now, row.ID, now-contract.ClaimWindow.Milliseconds(), contract.StateRunning))
		sp.Holder, sp.BeatAt, sp.Step, sp.StepAt = req.Holder, now, contract.StepClaimed, now
	case now-sp.BeatAt >= contract.ClaimLease.Milliseconds():
		err = oneRow(h.store.db.ExecContext(ctx, "UPDATE spawns SET holder = ?, beat_at = ? WHERE run_id = ? AND holder = ?",
			req.Holder, now, row.ID, sp.Holder))
		sp.Holder, sp.BeatAt = req.Holder, now
	default:
		err = errStale
	}
	if errors.Is(err, errStale) {
		return nil, errClaimRefused
	}
	if err != nil {
		return nil, err
	}
	return h.claimView(row, sp), nil
}

// updateSpawn records the holder's next step or the end of its worker.
func (h *Hub) updateSpawn(r *http.Request, who contract.Identity) (any, error) {
	var req contract.UpdateRequest
	if err := readJSON(r.Body, &req); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	ctx := context.WithoutCancel(r.Context())
	row, sp, unlock, err := h.held(ctx, who, r.PathValue(contract.ParamRunID))
	if err != nil {
		return nil, err
	}
	defer unlock()
	if sp.Holder != req.Holder {
		return nil, errClaimRefused
	}
	// A holder whose step is accepted acts on it, so a finished run accepts none.
	if row.State.Terminal() {
		if req.Step != contract.StepUnclaimed {
			return nil, errClaimRefused
		}
		return h.claimView(row, sp), nil
	}
	if req.Step == contract.StepCreating && !h.policy.Spawn.Enabled && row.State == contract.StateRunning && sp.Step.CanAdvance(req.Step) {
		if err := h.endReservation(ctx, &row, "spawn was turned off on this hub"); err != nil {
			h.log.Warn("reservation not released yet", "run", row.ID, "err", err)
		}
		return nil, errClaimRefused
	}
	now := h.clock.Now().UnixMilli()
	sp.BeatAt = now
	for _, id := range []struct {
		have *string
		got  string
	}{{&sp.PaneID, req.PaneID}, {&sp.PanelID, req.PanelID}} {
		switch {
		case id.got == "" || *id.have == id.got:
		case *id.have == "":
			*id.have = id.got
		default:
			return nil, errClaimRefused
		}
	}
	if req.Step != contract.StepUnclaimed {
		// A canceled or lost run records what was done and starts nothing more.
		starts := req.Step == contract.StepCreating || req.Step == contract.StepSending
		if !sp.Step.CanAdvance(req.Step) || (starts && (row.State != contract.StateRunning || sp.Lost)) ||
			(req.Step == contract.StepCreated && sp.PaneID == "") {
			return nil, errClaimRefused
		}
		sp.Step, sp.StepAt = req.Step, now
		if req.Step == contract.StepSending {
			sp.Task = "" // it is never sent again, so it is not kept
		}
	}
	note := contract.OneLine(req.Note, contract.MaxReasonBytes)
	if req.Abort {
		if sp.Step.CanAdvance(contract.StepSent) || sp.Step == contract.StepSent {
			return nil, errClaimRefused // the task is out
		}
		sp.AbortReason = note
	}
	if req.Abort {
		sp.Task = ""
	}
	if err := h.store.saveSpawn(ctx, sp); err != nil {
		return nil, err
	}
	switch {
	case req.Abort:
		row.Reason = note
		if row.State != contract.StateCanceling {
			err = h.move(ctx, &row, contract.StateCanceling)
		} else {
			err = h.store.save(ctx, row.State, row)
		}
		if err != nil {
			return nil, err
		}
	case req.End != "":
		if err := h.endWorker(ctx, &row, sp, req.End, note); err != nil {
			return nil, err
		}
		// The end is recorded; the Run loop retries the release.
		if err := h.step(ctx, &row); err != nil {
			h.log.Warn("reservation not released yet", "run", row.ID, "err", err)
		}
		if row, err = h.store.run(ctx, row.ID); err != nil {
			return nil, err
		}
	case req.Step == contract.StepUnclaimed || req.Note != "":
		// A lost reservation's reason stays.
		if !sp.Lost && row.Reason != note {
			row.Reason = note
			if err := h.store.save(ctx, row.State, row); err != nil {
				return nil, err
			}
		}
	}
	return h.claimView(row, sp), nil
}

// endWorker finishes a run whose holder saw the worker end.
func (h *Hub) endWorker(ctx context.Context, r *run, sp spawnRow, end contract.End, note string) error {
	var uploaded contract.Outcome
	reason := "the worker's terminal ended without a report"
	switch end {
	case contract.EndDone:
		uploaded, reason = contract.OutcomePassed, "the worker reported done"
	case contract.EndFailed:
		uploaded, reason = contract.OutcomeFailed, "the worker reported failed"
	}
	if sp.AbortReason != "" && end == contract.EndExited {
		uploaded, note = contract.OutcomeInfraError, sp.AbortReason
	}
	to, err := contract.FinalState(r.State, uploaded, true)
	if err != nil {
		return err
	}
	r.Reason = contract.OneLine(orElse(note, reason), contract.MaxReasonBytes)
	r.StopPending = r.ChildID != ""
	return h.move(ctx, r, to)
}

// spawnStatus adds what is particular to a spawn run.
func (h *Hub) spawnStatus(ctx context.Context, r run, resp *contract.StatusResponse) error {
	sp, err := h.store.spawn(ctx, r.ID)
	if err != nil {
		return err
	}
	resp.Spawn = sp.info()
	if r.State.Terminal() {
		return nil
	}
	if sp.Lost {
		resp.Reason = "reservation lost, node quarantined: " + resp.Reason
	}
	if sp.Holder != "" && h.since(sp.BeatAt) >= contract.ClaimLease {
		resp.Reason = "frozen, no bridge is watching. " + resp.Reason
	}
	return nil
}

// allowProfile applies the policy that run and spawn share.
func (h *Hub) allowProfile(profile string) error {
	for _, p := range h.policy.Profiles {
		if p == profile {
			return nil
		}
	}
	return contract.NewError(contract.CodePolicyDenied, "profile is not allowed")
}

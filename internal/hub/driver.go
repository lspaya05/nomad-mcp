package hub

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

const (
	// redispatchWindow is how long after the first attempt an uncertain run with
	// no child may be dispatched again. Within it the scheduler is certain to
	// remember an earlier child: Nomad keeps a dead job for job_gc_threshold, 4h
	// by default, counted from a time no earlier than the dispatch. The cluster
	// must not lower that threshold below this window, and a forced
	// "nomad system gc" inside it defeats the guarantee.
	redispatchWindow = 30 * time.Minute
	// dispatchSettle is how long a dispatch whose answer was lost may still take
	// to create its child. A canceling run waits this long before concluding
	// that no child exists.
	dispatchSettle = time.Minute
	// callTimeout bounds one scheduler call. It is shorter than dispatchSettle.
	callTimeout = 10 * time.Second
	// parallelRuns bounds how many sent runs one pass drives at once.
	parallelRuns = 8
)

var errCrash = errors.New("simulated crash")

// pendingKey marks the pending runs as being driven. No run has this ID.
const pendingKey = ""

// Reconcile advances every unfinished run one step and waits for that.
func (h *Hub) Reconcile(ctx context.Context) {
	var wg sync.WaitGroup
	h.reconcile(ctx, &wg)
	wg.Wait()
}

// reconcile starts a step for every unfinished run that is not being driven
// already, and returns without waiting, so that a hanging scheduler call holds up
// no other run. Sent runs are driven side by side, at most parallelRuns at once.
// Pending runs go one at a time, oldest first.
func (h *Hub) reconcile(ctx context.Context, wg *sync.WaitGroup) {
	pending, active, err := h.store.work(ctx)
	if err != nil {
		if ctx.Err() == nil {
			h.log.Error("list unfinished runs", "err", err)
		}
		return
	}
	try := func(id string) {
		if ctx.Err() != nil {
			return
		}
		if err := h.advance(ctx, id); err != nil {
			h.log.Warn("run not advanced; will retry", "run", id, "err", err)
		}
	}
	if h.claimDriving(pendingKey) {
		wg.Go(func() {
			defer h.doneDriving(pendingKey)
			for _, id := range pending {
				try(id)
			}
		})
	}
	for _, id := range active {
		if !h.claimDriving(id) {
			continue
		}
		wg.Go(func() {
			defer h.doneDriving(id)
			h.slots <- struct{}{}
			defer func() { <-h.slots }()
			try(id)
		})
	}
}

// claimDriving reports whether nothing drives key yet, and marks it if so.
func (h *Hub) claimDriving(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.driving[key] {
		return false
	}
	h.driving[key] = true
	return true
}

func (h *Hub) doneDriving(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.driving, key)
}

func (h *Hub) advance(ctx context.Context, runID string) error {
	defer h.lock(runID)()
	// A caller that goes away must not interrupt a dispatch or lose its answer.
	ctx = context.WithoutCancel(ctx)
	r, err := h.store.run(ctx, runID)
	if err != nil {
		return err
	}
	return h.step(ctx, &r)
}

// step does the next thing for a run. The caller holds its lock.
func (h *Hub) step(ctx context.Context, r *run) error {
	switch r.State {
	case contract.StatePending:
		limit := h.policy.MaxConcurrentPerClient
		if isSpawn(r) {
			limit = h.policy.Spawn.MaxPerClient // 0 while spawn is off, so it waits
		}
		claimed, err := h.store.claim(ctx, r, h.clock.Now(), limit)
		if err != nil || !claimed {
			return err
		}
		h.notify()
		if h.crash("dispatching") {
			return errCrash
		}
		return h.dispatch(ctx, r)
	case contract.StateDispatching:
		// The answer to an earlier dispatch is unknown: look before anything else.
		child, err := h.findChild(ctx, r.ID)
		switch {
		case errors.Is(err, ErrChildNotFound):
			if h.since(r.LastDispatchAt) < dispatchSettle {
				return nil // the earlier call may still be in flight
			}
			if h.since(r.DispatchedAt) >= redispatchWindow {
				return h.finish(ctx, r, false, "dispatch outcome unknown and too old to retry")
			}
			r.LastDispatchAt = h.clock.Now().UnixMilli()
			if err := h.store.save(ctx, r.State, *r); err != nil {
				return err
			}
			return h.dispatch(ctx, r)
		case err != nil:
			return err
		}
		if err := h.record(ctx, r, child); err != nil {
			return err
		}
		return h.observe(ctx, r)
	case contract.StateQueued, contract.StateRunning:
		return h.observe(ctx, r)
	case contract.StateCanceling:
		return h.stop(ctx, r)
	}
	if r.StopPending {
		if isSpawn(r) {
			if err := h.unquarantine(ctx, r); err != nil {
				// The job is stopped all the same. stop_pending stays set, so that
				// the node is tried again.
				stopErr := h.stopChild(ctx, r.ChildID)
				if errors.Is(stopErr, ErrChildNotFound) {
					stopErr = nil
				}
				return errors.Join(err, stopErr)
			}
		}
		return h.chase(ctx, r)
	}
	return nil
}

// dispatch sends a run that is already stored as dispatching.
func (h *Hub) dispatch(ctx context.Context, r *run) error {
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	child, err := h.scheduler.Dispatch(callCtx, Dispatch{
		RunID: r.ID, Template: r.Template, Profile: r.Profile, SnapshotDigest: r.Digest,
	})
	switch {
	case errors.Is(err, ErrDispatchRejected):
		h.log.Warn("dispatch rejected", "run", r.ID, "err", err)
		return h.finish(ctx, r, false, "the scheduler rejected the dispatch")
	case err != nil:
		return err // the child may exist; the run stays dispatching
	}
	if h.crash("dispatched") {
		return errCrash
	}
	if err := h.record(ctx, r, child); err != nil {
		return err
	}
	if h.crash("recorded") {
		return errCrash
	}
	return h.observe(ctx, r)
}

// record stores the child job of a dispatching run.
func (h *Hub) record(ctx context.Context, r *run, child string) error {
	r.ChildID = child
	return h.move(ctx, r, contract.StateQueued)
}

// observe brings a dispatching, queued or running run up to date with its child.
func (h *Hub) observe(ctx context.Context, r *run) error {
	if isSpawn(r) {
		return h.observeReservation(ctx, r)
	}
	o, err := h.look(ctx, r.ChildID)
	if errors.Is(err, ErrChildNotFound) {
		return h.finish(ctx, r, false, "the scheduler no longer knows the child job")
	}
	if err != nil {
		return err
	}
	replaced, err := h.sawAllocation(ctx, r, o.AllocationID)
	if err != nil {
		return err
	}
	if replaced {
		return h.lose(ctx, r, "the scheduler replaced the allocation")
	}
	before := *r
	switch o.State {
	case ChildQueued:
		if r.State == contract.StateQueued {
			r.Reason = contract.OneLine(o.Reason, contract.MaxReasonBytes)
		}
	case ChildRunning:
		if r.State != contract.StateRunning {
			r.Reason = ""
			return h.move(ctx, r, contract.StateRunning)
		}
	case ChildExited:
		return h.finish(ctx, r, true, orElse(o.Reason, "the allocation exited without a result"))
	case ChildLost:
		return h.lose(ctx, r, orElse(o.Reason, "the allocation was lost"))
	}
	if *r == before {
		return nil
	}
	return h.store.save(ctx, r.State, *r)
}

// stop works a canceling run towards a confirmed exit. It is repeated until the
// exit is confirmed, so a failed Stop is tried again.
func (h *Hub) stop(ctx context.Context, r *run) error {
	if r.DispatchedAt == 0 {
		return h.finish(ctx, r, true, "") // nothing was ever sent
	}
	if isSpawn(r) {
		// A reservation is released only after its worker's exit is verified,
		// which the holder of the claim does.
		sp, err := h.store.spawn(ctx, r.ID)
		if err != nil {
			return err
		}
		if sp.Step.Launched() {
			return h.observeReservation(ctx, r)
		}
	}
	if r.ChildID == "" {
		child, err := h.findChild(ctx, r.ID)
		switch {
		case errors.Is(err, ErrChildNotFound):
			switch {
			case h.since(r.LastDispatchAt) < dispatchSettle:
				return nil // the lost dispatch may still arrive
			case h.since(r.DispatchedAt) < redispatchWindow:
				return h.finish(ctx, r, true, "") // the child was never created
			}
			return h.finish(ctx, r, false, "no child job found, so the exit cannot be confirmed")
		case err != nil:
			return err
		}
		r.ChildID = child
		if err := h.store.save(ctx, r.State, *r); err != nil {
			return err
		}
	}
	for stopped := false; ; stopped = true {
		o, err := h.look(ctx, r.ChildID)
		if errors.Is(err, ErrChildNotFound) {
			// Forgetting confirms an exit only for a child that was stopped and
			// never had an allocation. A scheduler forgets a stopped job even if
			// its worker never came back.
			return h.finish(ctx, r, r.StopSent && r.AllocationID == "",
				"the scheduler no longer knows the child job, so the exit is unconfirmed")
		}
		if err != nil && stopped {
			return err
		}
		// Without a first look, still try to stop.
		if err == nil {
			replaced, err := h.sawAllocation(ctx, r, o.AllocationID)
			if err != nil {
				return err
			}
			switch {
			case replaced:
				return h.lose(ctx, r, "the scheduler replaced the allocation while canceling")
			case o.State == ChildExited:
				return h.finish(ctx, r, true, "")
			case o.State == ChildLost:
				return h.lose(ctx, r, orElse(o.Reason, "the allocation was lost while canceling"))
			}
		}
		if stopped {
			return nil
		}
		err = h.stopChild(ctx, r.ChildID)
		switch {
		case errors.Is(err, ErrChildNotFound):
		case err != nil:
			return err
		case !r.StopSent:
			r.StopSent = true
			if err := h.store.save(ctx, r.State, *r); err != nil {
				return err
			}
		}
	}
}

// sawAllocation binds a run to the first allocation seen for it, and reports
// whether this is another one.
func (h *Hub) sawAllocation(ctx context.Context, r *run, allocationID string) (replaced bool, err error) {
	switch {
	case allocationID == "":
		return false, nil
	case r.AllocationID == "":
		return false, h.store.bind(ctx, r, allocationID)
	}
	return r.AllocationID != allocationID, nil
}

// lose ends a run whose allocation the scheduler gave up on. Its child may still
// start or come back, so it stays to be stopped, across restarts.
func (h *Hub) lose(ctx context.Context, r *run, reason string) error {
	r.StopPending = true
	if err := h.finish(ctx, r, false, reason); err != nil {
		return err
	}
	return h.chase(ctx, r)
}

// chase stops the child of an ended run until the scheduler confirms that nothing
// runs or forgets the child.
func (h *Hub) chase(ctx context.Context, r *run) error {
	err := h.stopChild(ctx, r.ChildID)
	if err == nil {
		var o Observation
		if o, err = h.look(ctx, r.ChildID); err == nil && o.State != ChildExited {
			return nil
		}
	}
	if err != nil && !errors.Is(err, ErrChildNotFound) {
		return err
	}
	r.StopPending = false
	return h.store.save(ctx, r.State, *r)
}

func (h *Hub) stopChild(ctx context.Context, childID string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return h.scheduler.Stop(ctx, childID)
}

// finish ends a run that has no runner result.
func (h *Hub) finish(ctx context.Context, r *run, exitConfirmed bool, reason string) error {
	to, err := contract.FinalState(r.State, "", exitConfirmed)
	if err != nil {
		return err
	}
	r.Reason = ""
	if to == contract.StateInfraError {
		r.Reason = contract.OneLine(reason, contract.MaxReasonBytes)
	}
	return h.move(ctx, r, to)
}

// move changes a run's state and wakes whoever waits for that.
func (h *Hub) move(ctx context.Context, r *run, to contract.State) error {
	from := r.State
	r.State = to
	if to.Terminal() {
		r.FinishedAt = h.clock.Now().UnixMilli()
	}
	if err := h.store.save(ctx, from, *r); err != nil {
		r.State = from
		return err
	}
	h.notify()
	if to.Terminal() {
		// A slot is free for a pending run.
		select {
		case h.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

func (h *Hub) findChild(ctx context.Context, runID string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return h.scheduler.FindChild(ctx, runID)
}

func (h *Hub) look(ctx context.Context, childID string) (Observation, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return h.scheduler.Observe(ctx, childID)
}

func (h *Hub) since(unixMilli int64) time.Duration {
	return h.clock.Now().Sub(time.UnixMilli(unixMilli))
}

func orElse(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

package hub

import (
	"context"
	"errors"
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
)

var errCrash = errors.New("simulated crash")

// Reconcile advances every unfinished run one step, oldest first.
func (h *Hub) Reconcile(ctx context.Context) {
	ids, err := h.store.unfinished(ctx)
	if err != nil {
		if ctx.Err() == nil {
			h.log.Error("list unfinished runs", "err", err)
		}
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if err := h.advance(ctx, id); err != nil {
			h.log.Warn("run not advanced; will retry", "run", id, "err", err)
		}
	}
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
		claimed, err := h.store.claim(ctx, r, h.clock.Now(), h.policy.MaxConcurrentPerClient)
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
	o, err := h.look(ctx, r.ChildID)
	if errors.Is(err, ErrChildNotFound) {
		return h.finish(ctx, r, false, "the scheduler no longer knows the child job")
	}
	if err != nil {
		return err
	}
	before := *r
	if o.AllocationID != "" {
		r.AllocationID = o.AllocationID
	}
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
		h.stopLost(ctx, r)
		return h.finish(ctx, r, false, orElse(o.Reason, "the allocation was lost"))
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
			return h.finish(ctx, r, false, "the scheduler no longer knows the child job, so the exit is unconfirmed")
		}
		if err != nil && stopped {
			return err
		}
		// Without a first look, still try to stop.
		if err == nil {
			if o.AllocationID != "" && o.AllocationID != r.AllocationID {
				r.AllocationID = o.AllocationID
				if err := h.store.save(ctx, r.State, *r); err != nil {
					return err
				}
			}
			switch o.State {
			case ChildExited:
				return h.finish(ctx, r, true, "")
			case ChildLost:
				h.stopLost(ctx, r)
				return h.finish(ctx, r, false, orElse(o.Reason, "the allocation was lost while canceling"))
			}
		}
		if stopped {
			return nil
		}
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		err = h.scheduler.Stop(callCtx, r.ChildID)
		cancel()
		if err != nil && !errors.Is(err, ErrChildNotFound) {
			return err
		}
	}
}

// stopLost asks once that a lost child not come back.
func (h *Hub) stopLost(ctx context.Context, r *run) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if err := h.scheduler.Stop(ctx, r.ChildID); err != nil {
		h.log.Warn("could not stop a lost child", "run", r.ID, "err", err)
	}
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

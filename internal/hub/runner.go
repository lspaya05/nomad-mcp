package hub

import (
	"context"
	"errors"
	"net/http"
	"os"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

var errSchedulerUnavailable = contract.NewError(contract.CodeHubUnavailable, "the scheduler is unavailable; try again")

// verifyRunner returns the allocation a runner's identity token was issued to.
func (h *Hub) verifyRunner(r *http.Request) (runID, allocationID string, err error) {
	token, err := bearer(r)
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
	defer cancel()
	allocationID, err = h.scheduler.VerifyRunner(ctx, token)
	switch {
	case errors.Is(err, ErrTokenInvalid) || (err == nil && allocationID == ""):
		return "", "", errUnauthorized
	case err != nil:
		h.log.Warn("could not verify a runner", "err", err)
		return "", "", errSchedulerUnavailable
	}
	runID = r.PathValue(contract.ParamRunID)
	return runID, allocationID, contract.ValidateRunID(runID)
}

// runnerRun returns an unfinished run to the allocation it is bound to: the first
// one recorded for its child job. Any other is refused for good, also a
// replacement of the same child, so that tests do not run twice. The runner can
// call before the hub recorded the child or the allocation, so those are looked
// up. The caller holds the run's lock.
func (h *Hub) runnerRun(ctx context.Context, runID, allocationID string) (run, error) {
	row, err := h.store.run(ctx, runID)
	if err != nil {
		return run{}, err
	}
	if row.AllocationID != allocationID {
		if row.AllocationID != "" || row.DispatchedAt == 0 {
			return run{}, contract.NotFound()
		}
		child := row.ChildID
		if child == "" {
			child, err = h.findChild(ctx, row.ID)
		}
		var o Observation
		if err == nil {
			o, err = h.look(ctx, child)
		}
		// The token was issued, so an allocation exists. Until the scheduler shows
		// it, the answer for an unfinished run is "try again", not a refusal.
		unsure := !row.State.Terminal() &&
			(errors.Is(err, ErrChildNotFound) && row.ChildID == "" || err == nil && o.AllocationID == "")
		switch {
		case unsure:
			return run{}, errSchedulerUnavailable
		case errors.Is(err, ErrChildNotFound):
			return run{}, contract.NotFound()
		case err != nil:
			h.log.Warn("could not look up a runner's allocation", "run", row.ID, "err", err)
			return run{}, errSchedulerUnavailable
		case o.AllocationID != allocationID:
			return run{}, contract.NotFound()
		}
		// A finished run is not written to again.
		if !row.State.Terminal() {
			if err := h.store.bind(ctx, &row, allocationID); err != nil {
				return run{}, err
			}
			row.ChildID = child
			if row.State == contract.StateDispatching {
				err = h.move(ctx, &row, contract.StateQueued)
			} else {
				err = h.store.save(ctx, row.State, row)
			}
			if err != nil {
				return run{}, err
			}
		}
	}
	if row.State.Terminal() {
		return run{}, contract.NewError(contract.CodeRunFinished, "run already finished")
	}
	return row, nil
}

// lockedRunnerRun is runnerRun under the run's lock, for handlers that go on to
// move data and must not hold the lock meanwhile.
func (h *Hub) lockedRunnerRun(ctx context.Context, runID, allocationID string) (run, error) {
	defer h.lock(runID)()
	return h.runnerRun(context.WithoutCancel(ctx), runID, allocationID)
}

func (h *Hub) runnerSnapshot(_ http.ResponseWriter, r *http.Request) (any, error) {
	runID, allocationID, err := h.verifyRunner(r)
	if err != nil {
		return nil, err
	}
	row, err := h.lockedRunnerRun(r.Context(), runID, allocationID)
	if err != nil {
		return nil, err
	}
	if r.PathValue(contract.ParamDigest) != row.Digest {
		return nil, contract.NotFound()
	}
	f, err := os.Open(h.store.snapshotPath(row.ClientID, row.Digest))
	if err != nil {
		return nil, err
	}
	return fileBody{f}, nil
}

func (h *Hub) runnerArtifact(w http.ResponseWriter, r *http.Request) (any, error) {
	runID, allocationID, err := h.verifyRunner(r)
	if err != nil {
		return nil, err
	}
	artifact := contract.Artifact(r.PathValue(contract.ParamArtifact))
	column := map[contract.Artifact]string{contract.ArtifactLog: "log_size", contract.ArtifactJUnit: "junit_size"}[artifact]
	if column == "" {
		return nil, contract.NotFound()
	}
	if _, err := h.lockedRunnerRun(r.Context(), runID, allocationID); err != nil {
		return nil, err
	}
	u, err := h.store.receive(w, r, artifact.MaxBytes(), contract.CodeArtifactTooLarge)
	if err != nil {
		return nil, err
	}
	defer u.discard()

	ctx := context.WithoutCancel(r.Context())
	defer h.lock(runID)()
	// The run may have ended during the upload.
	if _, err := h.runnerRun(ctx, runID, allocationID); err != nil {
		return nil, err
	}
	if err := u.moveTo(h.store.artifactPath(runID, artifact)); err != nil {
		return nil, err
	}
	_, err = h.store.db.ExecContext(ctx, "UPDATE runs SET "+column+" = ? WHERE id = ?", u.size, runID)
	return nil, err
}

func (h *Hub) runnerResult(w http.ResponseWriter, r *http.Request) (any, error) {
	runID, allocationID, err := h.verifyRunner(r)
	if err != nil {
		return nil, err
	}
	var result contract.RunnerResult
	if err := readJSON(http.MaxBytesReader(w, r.Body, contract.MaxJSONBytes), &result); err != nil {
		return nil, err
	}
	if err := result.Validate(); err != nil {
		return nil, err
	}
	ctx := context.WithoutCancel(r.Context())
	defer h.lock(runID)()
	row, err := h.runnerRun(ctx, runID, allocationID)
	if err != nil {
		return nil, err
	}
	to, err := contract.FinalState(row.State, result.Outcome, false)
	if err != nil {
		return nil, err
	}
	row.Reason = contract.OneLine(result.Reason, contract.MaxReasonBytes)
	row.Counts = result.Counts
	if f := result.FirstFailure; f != nil {
		row.FailedTest, row.FailureMessage = contract.OneLine(f.Test, contract.MaxTestNameBytes), f.Message
	}
	return nil, h.move(ctx, &row, to)
}

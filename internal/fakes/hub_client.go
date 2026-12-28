package fakes

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"sync"

	"github.com/lspaya05/nomad-mcp/internal/bridge"
	"github.com/lspaya05/nomad-mcp/internal/contract"
)

var _ bridge.HubClient = (*HubClient)(nil)

// HubClient is a hub seen by a single identity. Runs stay pending until the test
// calls SetState or Finish, or cancels them. Status never waits.
type HubClient struct {
	mu        sync.Mutex
	snapshots map[string][]byte
	runs      map[string]*hubRun // by run ID
	byRequest map[string]string  // request ID to run ID
	failNext  error
}

type hubRun struct {
	inputHash string
	state     contract.State
	result    contract.RunnerResult
	reason    string
	log       string
	junit     string
}

func NewHubClient() *HubClient {
	return &HubClient{snapshots: map[string][]byte{}, runs: map[string]*hubRun{}, byRequest: map[string]string{}}
}

// FailNext makes the next call return err and do nothing else.
func (h *HubClient) FailNext(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failNext = err
}

// Snapshot returns an uploaded archive, or nil.
func (h *HubClient) Snapshot(digest string) []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snapshots[digest]
}

// Finish ends a run as if its runner had uploaded this result, log and
// JUnit report. Either file may be empty.
func (h *HubClient) Finish(runID string, r contract.RunnerResult, log, junit string) error {
	if err := r.Validate(); err != nil {
		return err
	}
	return h.change(runID, func(run *hubRun) {
		run.state, run.reason, run.result = contract.State(r.Outcome), r.Reason, r
		run.log, run.junit = log, junit
	})
}

// SetState moves an unfinished run to any state that needs no runner result, with
// the reason that Status reports. It does not check the transition. Use Finish for
// passed and failed.
func (h *HubClient) SetState(runID string, state contract.State, reason string) error {
	if !state.Valid() || state == contract.StatePassed || state == contract.StateFailed {
		return fmt.Errorf("fake: SetState cannot set %q", state)
	}
	return h.change(runID, func(run *hubRun) { run.state, run.reason = state, reason })
}

func (h *HubClient) change(runID string, f func(*hubRun)) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	run, ok := h.runs[runID]
	if !ok {
		return contract.NotFound()
	}
	if run.state.Terminal() {
		return contract.NewError(contract.CodeRunFinished, "run already finished")
	}
	f(run)
	return nil
}

// begin locks the fake. The caller must unlock it, also after an error.
func (h *HubClient) begin(ctx context.Context, invalid error) error {
	h.mu.Lock()
	if err := h.failNext; err != nil {
		h.failNext = nil
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return invalid
}

func (h *HubClient) UploadSnapshot(ctx context.Context, digest string, size int64, archive io.Reader) error {
	data, readErr := io.ReadAll(io.LimitReader(archive, contract.MaxSnapshotBytes+1))
	err := h.begin(ctx, contract.ValidateDigest(digest))
	defer h.mu.Unlock()
	if err != nil {
		return err
	}
	if readErr != nil {
		return readErr
	}
	if len(data) > contract.MaxSnapshotBytes {
		return contract.NewError(contract.CodeSnapshotTooLarge, "snapshot is too large")
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != size || hex.EncodeToString(sum[:]) != digest {
		return contract.NewError(contract.CodeSnapshotMismatch, "snapshot does not match its digest")
	}
	h.snapshots[digest] = data
	return nil
}

func (h *HubClient) Submit(ctx context.Context, r contract.SubmitRequest) (contract.RunResponse, error) {
	err := h.begin(ctx, r.Validate())
	defer h.mu.Unlock()
	if err != nil {
		return contract.RunResponse{}, err
	}
	if id, ok := h.byRequest[r.RequestID]; ok {
		run := h.runs[id]
		if run.inputHash != r.InputHash() {
			return contract.RunResponse{}, contract.NewError(contract.CodeRequestConflict, "request_id was used with different inputs")
		}
		return contract.RunResponse{RunID: id, State: run.state, Existing: true}, nil
	}
	if _, ok := h.snapshots[r.SnapshotDigest]; !ok {
		return contract.RunResponse{}, contract.NewError(contract.CodeSnapshotMissing, "upload the snapshot first")
	}
	var n [16]byte
	binary.BigEndian.PutUint64(n[8:], uint64(len(h.runs)+1))
	id := contract.NewRunID(n)
	h.runs[id] = &hubRun{inputHash: r.InputHash(), state: contract.StatePending}
	h.byRequest[r.RequestID] = id
	return contract.RunResponse{RunID: id, State: contract.StatePending}, nil
}

func (h *HubClient) Status(ctx context.Context, r contract.StatusRequest) (contract.StatusResponse, error) {
	err := h.begin(ctx, r.Validate())
	defer h.mu.Unlock()
	if err != nil {
		return contract.StatusResponse{}, err
	}
	run, ok := h.runs[r.RunID]
	if !ok {
		return contract.StatusResponse{}, contract.NotFound()
	}
	return contract.StatusResponse{RunID: r.RunID, State: run.state, Reason: run.reason}, nil
}

func (h *HubClient) Result(ctx context.Context, r contract.ResultRequest) (contract.ResultResponse, error) {
	err := h.begin(ctx, r.Validate())
	defer h.mu.Unlock()
	if err != nil {
		return contract.ResultResponse{}, err
	}
	run, ok := h.runs[r.RunID]
	if !ok {
		return contract.ResultResponse{}, contract.NotFound()
	}
	resp := contract.ResultResponse{RunID: r.RunID, State: run.state}
	if !run.state.Terminal() {
		return resp, nil
	}
	resp.Reason, resp.Counts = run.reason, run.result.Counts
	resp.LogSize, resp.JUnitSize = len(run.log), len(run.junit)
	failure := ""
	if f := run.result.FirstFailure; f != nil {
		resp.FailedTest, failure = f.Test, f.Message
	}

	c := contract.Cursor{Source: contract.SourceFailure}
	if r.Cursor != "" {
		if c, err = contract.ParseCursor(r.Cursor); err != nil {
			return contract.ResultResponse{}, err
		}
	} else if failure == "" {
		return resp, nil
	}
	text := failure
	switch c.Source {
	case contract.SourceLog:
		text = run.log
	case contract.SourceJUnit:
		text = run.junit
	}
	start := min(c.Offset, len(text))
	end := min(start+contract.MaxPageBytes, len(text))
	page := contract.NewPage(c, len(text), []byte(text[start:end]))
	resp.Page = &page
	return resp, nil
}

func (h *HubClient) Cancel(ctx context.Context, r contract.CancelRequest) (contract.CancelResponse, error) {
	err := h.begin(ctx, r.Validate())
	defer h.mu.Unlock()
	if err != nil {
		return contract.CancelResponse{}, err
	}
	run, ok := h.runs[r.RunID]
	if !ok {
		return contract.CancelResponse{}, contract.NotFound()
	}
	if !run.state.Terminal() {
		run.state, run.reason = contract.StateCanceling, ""
	}
	return contract.CancelResponse{RunID: r.RunID, State: run.state}, nil
}

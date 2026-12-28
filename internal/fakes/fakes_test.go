package fakes_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

func observe(t *testing.T, s *fakes.Scheduler, id string) hub.Observation {
	t.Helper()
	o, err := s.Observe(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func dispatch(t *testing.T, s *fakes.Scheduler, runID string) string {
	t.Helper()
	id, err := s.Dispatch(t.Context(), hub.Dispatch{RunID: runID})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSchedulerLostResponse(t *testing.T) {
	t.Parallel()
	s := fakes.NewScheduler()
	s.LoseNextDispatchResponse()
	if _, err := s.Dispatch(t.Context(), hub.Dispatch{RunID: "a"}); !errors.Is(err, fakes.ErrLostResponse) {
		t.Fatalf("err = %v", err)
	}
	found, err := s.FindChild(t.Context(), "a")
	if err != nil || found != dispatch(t, s, "a") || s.Children() != 1 {
		t.Fatalf("found %q, %v, %d children", found, err, s.Children())
	}
}

func TestSchedulerRejection(t *testing.T) {
	t.Parallel()
	s := fakes.NewScheduler()
	s.RejectNextDispatch()
	if _, err := s.Dispatch(t.Context(), hub.Dispatch{RunID: "a"}); !errors.Is(err, hub.ErrDispatchRejected) {
		t.Fatalf("err = %v", err)
	}
	if _, err := s.FindChild(t.Context(), "a"); !errors.Is(err, hub.ErrChildNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestSchedulerCapacity(t *testing.T) {
	t.Parallel()
	s := fakes.NewScheduler()
	s.SetNoCapacity("memory exhausted")
	id, stopped := dispatch(t, s, "a"), dispatch(t, s, "b")
	if o := observe(t, s, id); o.State != hub.ChildQueued || o.QueueReason != "memory exhausted" || o.AllocationID != "" {
		t.Fatalf("%+v", o)
	}
	if err := s.Stop(t.Context(), stopped); err != nil {
		t.Fatal(err)
	}
	s.AddCapacity()
	if o := observe(t, s, id); o.State != hub.ChildRunning || o.QueueReason != "" || o.AllocationID == "" {
		t.Fatalf("%+v", o)
	}
	if o := observe(t, s, stopped); o.State != hub.ChildExited || o.AllocationID != "" {
		t.Fatalf("%+v", o)
	}
}

func TestSchedulerDelayedExitAndLoss(t *testing.T) {
	t.Parallel()
	s := fakes.NewScheduler()
	s.HoldExits()
	stopped, lost := dispatch(t, s, "a"), dispatch(t, s, "b")
	for _, id := range []string{stopped, lost} {
		if err := s.Stop(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	if o := observe(t, s, stopped); o.State != hub.ChildRunning {
		t.Fatalf("exited early: %+v", o)
	}
	s.LoseAllocation(lost)
	s.ReleaseExits()
	if o := observe(t, s, stopped); o.State != hub.ChildExited {
		t.Fatalf("%+v", o)
	}
	if o := observe(t, s, lost); o.State != hub.ChildLost {
		t.Fatalf("%+v", o)
	}
}

func TestSchedulerVerifyRunner(t *testing.T) {
	t.Parallel()
	s := fakes.NewScheduler()
	want := observe(t, s, dispatch(t, s, "a")).AllocationID
	if got, err := s.VerifyRunner(t.Context(), fakes.Token(want)); err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, token := range []string{"", "nope", fakes.Token("")} {
		if _, err := s.VerifyRunner(t.Context(), token); !errors.Is(err, hub.ErrTokenInvalid) {
			t.Fatalf("%q: %v", token, err)
		}
	}
}

func TestClock(t *testing.T) {
	t.Parallel()
	c := fakes.NewClock()
	start := c.Now()
	done := make(chan time.Time)
	go func() { done <- <-c.After(time.Minute) }()
	if err := c.AwaitWaiters(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	later := c.After(time.Hour)
	c.Advance(time.Minute)
	if got := <-done; !got.Equal(start.Add(time.Minute)) {
		t.Fatalf("fired at %v", got)
	}
	select {
	case <-later:
		t.Fatal("fired early")
	case <-c.After(0):
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.AwaitWaiters(ctx, 9); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func wantCode(t *testing.T, err error, want contract.Code) {
	t.Helper()
	if got := contract.CodeOf(err); got != want {
		t.Fatalf("code = %q (%v), want %q", got, err, want)
	}
}

func TestHubClient(t *testing.T) {
	t.Parallel()
	ctx, h := t.Context(), fakes.NewHubClient()
	sum := sha256.Sum256([]byte("data"))
	req := contract.SubmitRequest{
		RunRequest:     contract.RunRequest{RequestID: "one", Template: "go", Profile: "small"},
		SnapshotDigest: hex.EncodeToString(sum[:]),
	}

	_, err := h.Submit(ctx, req)
	wantCode(t, err, contract.CodeSnapshotMissing)
	wantCode(t, h.UploadSnapshot(ctx, req.SnapshotDigest, 5, strings.NewReader("other")), contract.CodeSnapshotMismatch)
	wantCode(t, h.UploadSnapshot(ctx, req.SnapshotDigest, 4, strings.NewReader("data")), "")

	first, err := h.Submit(ctx, req)
	wantCode(t, err, "")
	again, err := h.Submit(ctx, req)
	if err != nil || again.RunID != first.RunID || !again.Existing || first.Existing {
		t.Fatalf("first %+v, again %+v, %v", first, again, err)
	}
	changed := req
	changed.Profile = "large"
	_, err = h.Submit(ctx, changed)
	wantCode(t, err, contract.CodeRequestConflict)

	h.FailNext(contract.NewError(contract.CodeHubUnavailable, "down"))
	_, err = h.Status(ctx, contract.StatusRequest{RunID: first.RunID})
	wantCode(t, err, contract.CodeHubUnavailable)
	_, err = h.Status(ctx, contract.StatusRequest{RunID: contract.NewRunID([16]byte{9})})
	wantCode(t, err, contract.CodeNotFound)

	canceled, err := h.Cancel(ctx, contract.CancelRequest{RunID: first.RunID})
	if err != nil || canceled.State != contract.StateCanceling {
		t.Fatalf("%+v, %v", canceled, err)
	}
	failed := contract.RunnerResult{
		Outcome:      contract.OutcomeFailed,
		Counts:       contract.Counts{Failed: 1},
		FirstFailure: &contract.Failure{Test: "TestX", Message: strings.Repeat("m", 3000)},
	}
	wantCode(t, h.Finish(first.RunID, failed, "the log"), "")
	wantCode(t, h.Finish(first.RunID, failed, ""), contract.CodeRunFinished)

	res, err := h.Result(ctx, contract.ResultRequest{RunID: first.RunID})
	if err != nil || res.State != contract.StateFailed || res.Page == nil || len(res.Page.Text) != contract.MaxPageBytes {
		t.Fatalf("%+v, %v", res, err)
	}
	res, err = h.Result(ctx, contract.ResultRequest{RunID: first.RunID, Cursor: "log:4"})
	if err != nil || res.Page.Text != "log" || res.Page.Size != 7 {
		t.Fatalf("%+v, %v", res.Page, err)
	}
	canceled, err = h.Cancel(ctx, contract.CancelRequest{RunID: first.RunID})
	if err != nil || canceled.State != contract.StateFailed {
		t.Fatalf("cancel changed a finished run: %+v, %v", canceled, err)
	}
}

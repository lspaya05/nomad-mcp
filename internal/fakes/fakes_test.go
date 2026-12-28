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
	s.FailNext(fakes.MethodDispatch, hub.ErrDispatchRejected)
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
	if o := observe(t, s, id); o.State != hub.ChildQueued || o.Reason != "memory exhausted" || o.AllocationID != "" {
		t.Fatalf("%+v", o)
	}
	if err := s.Stop(t.Context(), stopped); err != nil {
		t.Fatal(err)
	}
	s.AddCapacity()
	if o := observe(t, s, id); o.State != hub.ChildRunning || o.Reason != "" || o.AllocationID == "" {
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
	s.LoseAllocation(lost, "node down")
	s.ReleaseExits()
	if o := observe(t, s, stopped); o.State != hub.ChildExited {
		t.Fatalf("%+v", o)
	}
	if o := observe(t, s, lost); o.State != hub.ChildLost || o.Reason != "node down" {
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
	wantCode(t, h.Finish(first.RunID, failed, "the log", "<xml/>"), "")
	wantCode(t, h.Finish(first.RunID, failed, "", ""), contract.CodeRunFinished)

	res, err := h.Result(ctx, contract.ResultRequest{RunID: first.RunID})
	if err != nil || res.State != contract.StateFailed || res.Page == nil || len(res.Page.Text) != contract.MaxPageBytes {
		t.Fatalf("%+v, %v", res, err)
	}
	res, err = h.Result(ctx, contract.ResultRequest{RunID: first.RunID, Cursor: "log:4"})
	if err != nil || res.Page.Text != "log" || res.Page.Size != 7 {
		t.Fatalf("%+v, %v", res.Page, err)
	}
	res, err = h.Result(ctx, contract.ResultRequest{RunID: first.RunID, Cursor: "junit:1"})
	if err != nil || res.Page.Text != "xml/>" || res.JUnitSize != 6 || res.LogSize != 7 {
		t.Fatalf("%+v, %v", res, err)
	}
	canceled, err = h.Cancel(ctx, contract.CancelRequest{RunID: first.RunID})
	if err != nil || canceled.State != contract.StateFailed {
		t.Fatalf("cancel changed a finished run: %+v, %v", canceled, err)
	}
}

func TestSchedulerUnknownErrors(t *testing.T) {
	t.Parallel()
	s, unknown := fakes.NewScheduler(), errors.New("timeout")
	s.FailNext(fakes.MethodDispatch, unknown)
	if _, err := s.Dispatch(t.Context(), hub.Dispatch{RunID: "a"}); !errors.Is(err, unknown) {
		t.Fatalf("err = %v", err)
	}
	if _, err := s.FindChild(t.Context(), "a"); !errors.Is(err, hub.ErrChildNotFound) || s.Children() != 0 {
		t.Fatalf("a failed dispatch left a child: %v", err)
	}
	id := dispatch(t, s, "a")
	for m, call := range map[fakes.Method]func() error{
		fakes.MethodFindChild:    func() error { _, err := s.FindChild(t.Context(), "a"); return err },
		fakes.MethodObserve:      func() error { _, err := s.Observe(t.Context(), id); return err },
		fakes.MethodVerifyRunner: func() error { _, err := s.VerifyRunner(t.Context(), fakes.Token("alloc-"+id)); return err },
		fakes.MethodStop:         func() error { return s.Stop(t.Context(), id) },
	} {
		s.FailNext(m, unknown)
		if err := call(); !errors.Is(err, unknown) {
			t.Errorf("%s: %v", m, err)
		}
		if o := observe(t, s, id); m == fakes.MethodStop && o.State != hub.ChildRunning {
			t.Errorf("a failed stop took effect: %+v", o)
		}
		if err := call(); err != nil {
			t.Errorf("%s failed twice: %v", m, err)
		}
	}
}

func TestSchedulerDisconnect(t *testing.T) {
	t.Parallel()
	s := fakes.NewScheduler()
	kept, stopped := dispatch(t, s, "a"), dispatch(t, s, "b")
	s.Disconnect(kept)
	s.Disconnect(stopped)
	if err := s.Stop(t.Context(), stopped); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{kept, stopped} {
		if o := observe(t, s, id); o.State != hub.ChildDisconnected {
			t.Fatalf("%+v", o)
		}
		s.Reconnect(id)
	}
	if a, b := observe(t, s, kept), observe(t, s, stopped); a.State != hub.ChildRunning || b.State != hub.ChildExited {
		t.Fatalf("%+v, %+v", a, b)
	}
}

func TestSchedulerForgetAndExitReason(t *testing.T) {
	t.Parallel()
	s := fakes.NewScheduler()
	id := dispatch(t, s, "a")
	s.Exit(id, "out of memory")
	if o := observe(t, s, id); o.State != hub.ChildExited || o.Reason != "out of memory" {
		t.Fatalf("%+v", o)
	}
	s.Forget(id)
	_, findErr := s.FindChild(t.Context(), "a")
	_, observeErr := s.Observe(t.Context(), id)
	if !errors.Is(findErr, hub.ErrChildNotFound) || !errors.Is(observeErr, hub.ErrChildNotFound) {
		t.Fatalf("%v, %v", findErr, observeErr)
	}
	if again := dispatch(t, s, "a"); again == id || s.Children() != 2 {
		t.Fatalf("second child %q, %d children", again, s.Children())
	}
}

func TestHubClientSetState(t *testing.T) {
	t.Parallel()
	ctx, h := t.Context(), fakes.NewHubClient()
	sum := sha256.Sum256(nil)
	digest := hex.EncodeToString(sum[:])
	wantCode(t, h.UploadSnapshot(ctx, digest, 0, strings.NewReader("")), "")
	run, err := h.Submit(ctx, contract.SubmitRequest{
		RunRequest:     contract.RunRequest{RequestID: "one", Template: "go", Profile: "small"},
		SnapshotDigest: digest,
	})
	wantCode(t, err, "")
	for _, bad := range []contract.State{contract.StatePassed, contract.StateFailed, "bogus"} {
		if h.SetState(run.RunID, bad, "") == nil {
			t.Errorf("SetState accepted %q", bad)
		}
	}
	for _, c := range []struct {
		state  contract.State
		reason string
	}{
		{contract.StateQueued, "no capacity"}, {contract.StateRunning, ""}, {contract.StateCanceled, ""},
	} {
		wantCode(t, h.SetState(run.RunID, c.state, c.reason), "")
		got, err := h.Status(ctx, contract.StatusRequest{RunID: run.RunID})
		if err != nil || got.State != c.state || got.Reason != c.reason {
			t.Errorf("%+v, %v; want %+v", got, err, c)
		}
	}
	wantCode(t, h.SetState(run.RunID, contract.StateRunning, ""), contract.CodeRunFinished)
}

func TestSchedulerDisconnectAndReconnectOnlyInTheirStates(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		arrange func(*fakes.Scheduler, string)
		act     func(*fakes.Scheduler, string)
		want    hub.ChildState
	}{
		"disconnect queued":  {nil, (*fakes.Scheduler).Disconnect, hub.ChildQueued},
		"disconnect exited":  {func(s *fakes.Scheduler, id string) { s.AddCapacity(); s.Exit(id, "") }, (*fakes.Scheduler).Disconnect, hub.ChildExited},
		"disconnect lost":    {func(s *fakes.Scheduler, id string) { s.LoseAllocation(id, "") }, (*fakes.Scheduler).Disconnect, hub.ChildLost},
		"disconnect running": {func(s *fakes.Scheduler, _ string) { s.AddCapacity() }, (*fakes.Scheduler).Disconnect, hub.ChildDisconnected},
		"reconnect queued":   {nil, (*fakes.Scheduler).Reconnect, hub.ChildQueued},
		"reconnect exited":   {func(s *fakes.Scheduler, id string) { s.AddCapacity(); s.Exit(id, "") }, (*fakes.Scheduler).Reconnect, hub.ChildExited},
		"reconnect lost":     {func(s *fakes.Scheduler, id string) { s.LoseAllocation(id, "") }, (*fakes.Scheduler).Reconnect, hub.ChildLost},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := fakes.NewScheduler()
			s.SetNoCapacity("full")
			id, err := s.Dispatch(t.Context(), hub.Dispatch{RunID: "r"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.arrange != nil {
				tc.arrange(s, id)
			}
			tc.act(s, id)
			if o, err := s.Observe(t.Context(), id); err != nil || o.State != tc.want {
				t.Errorf("state = %q (%v), want %q", o.State, err, tc.want)
			}
		})
	}
}

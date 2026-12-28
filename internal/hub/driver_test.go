package hub_test

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

func TestSimultaneousDuplicatesDispatchOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.upload(e.token, archive)

	const n = 20
	responses := make([]contract.RunResponse, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			w := e.trySubmit(e.token, scope, "req")
			if w.Code != http.StatusOK {
				t.Errorf("status = %d: %s", w.Code, w.Body)
				return
			}
			responses[i] = decode[contract.RunResponse](t, w, http.StatusOK)
		})
	}
	wg.Wait()

	created := 0
	for _, r := range responses {
		if r.RunID != responses[0].RunID {
			t.Fatalf("two runs: %s and %s", r.RunID, responses[0].RunID)
		}
		if !r.Existing {
			created++
		}
	}
	if created != 1 || e.sched.dispatches.Load() != 1 {
		t.Fatalf("created %d, dispatched %d, want 1 and 1", created, e.sched.dispatches.Load())
	}
}

func TestRequestConflict(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.submit("req")
	e.upload(e.token, "other bytes")
	wantCode(t, e.do("POST", contract.SubmitPath(), e.token, scope, submitBody("req", "other bytes")), contract.CodeRequestConflict)

	again := e.submit("req")
	if !again.Existing || again.RunID != first.RunID {
		t.Fatalf("repeat = %+v, want the first run", again)
	}
}

func TestCrashAroundDispatch(t *testing.T) {
	t.Parallel()
	for point, dispatchedBeforeCrash := range map[string]int32{
		"submitted":   0, // recorded, nothing persisted as sent
		"dispatching": 0, // persisted, not sent
		"dispatched":  1, // child exists, not recorded
		"recorded":    1, // child recorded, allocation not
	} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.upload(e.token, archive)
			e.hub.CrashAt(point)
			// The submit handler reports only the crash that happens before the
			// dispatch; the driver's later ones are retried.
			e.trySubmit(e.token, scope, "req")
			if got := e.sched.dispatches.Load(); got != dispatchedBeforeCrash {
				t.Fatalf("dispatches before the restart = %d, want %d", got, dispatchedBeforeCrash)
			}

			e.restart()
			id := e.submit("req").RunID
			e.clock.Advance(time.Minute)
			e.hub.Reconcile(t.Context())

			e.wantState(id, contract.StateRunning)
			childID, alloc := e.child(id)
			if childID != "child-1" || alloc != "alloc-child-1" {
				t.Errorf("recorded %q %q", childID, alloc)
			}
			if e.sched.Children() != 1 || e.sched.dispatches.Load() != 1 {
				t.Errorf("children = %d, dispatches = %d, want 1 and 1", e.sched.Children(), e.sched.dispatches.Load())
			}
		})
	}
}

func TestUncertainDispatch(t *testing.T) {
	t.Parallel()
	unknown := errors.New("connection reset")
	noChild := func(e *env) { e.sched.FailNext(fakes.MethodDispatch, unknown) }
	lostResponse := func(e *env) { e.sched.LoseNextDispatchResponse() }

	for name, tc := range map[string]struct {
		arrange    func(*env)
		later      func(*env) // after the submit, before reconciling
		want       contract.State
		dispatches int32
		children   int
	}{
		"child found": {arrange: lostResponse, want: contract.StateRunning, dispatches: 1, children: 1},
		"child found however late": {arrange: lostResponse, later: func(e *env) { e.clock.Advance(24 * time.Hour) },
			want: contract.StateRunning, dispatches: 1, children: 1},
		"no child, redispatched": {arrange: noChild, later: func(e *env) { e.clock.Advance(29 * time.Minute) },
			want: contract.StateRunning, dispatches: 2, children: 1},
		"no child, too old": {arrange: noChild, later: func(e *env) { e.clock.Advance(30 * time.Minute) },
			want: contract.StateInfraError, dispatches: 1},
		"forgotten child": {arrange: lostResponse, later: func(e *env) {
			e.sched.Forget("child-1")
			e.clock.Advance(5 * time.Hour)
		}, want: contract.StateInfraError, dispatches: 1, children: 1},
		"FindChild fails": {arrange: noChild, later: func(e *env) { e.sched.FailNext(fakes.MethodFindChild, unknown) },
			want: contract.StateDispatching, dispatches: 1},
		"rejected": {arrange: func(e *env) { e.sched.FailNext(fakes.MethodDispatch, hub.ErrDispatchRejected) },
			want: contract.StateInfraError, dispatches: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			tc.arrange(e)
			id := e.submit("req").RunID
			e.restart()
			if tc.later != nil {
				tc.later(e)
			}
			e.hub.Reconcile(t.Context())

			s := e.wantState(id, tc.want)
			if tc.want == contract.StateInfraError && s.Reason == "" {
				t.Error("infra_error without a reason")
			}
			if e.sched.dispatches.Load() != tc.dispatches || e.sched.Children() != tc.children {
				t.Errorf("dispatches = %d, children = %d, want %d and %d",
					e.sched.dispatches.Load(), e.sched.Children(), tc.dispatches, tc.children)
			}
		})
	}
}

// Redispatching must not restart the window, or a run could be retried for ever.
func TestRedispatchWindowStartsAtFirstAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	unknown := errors.New("timeout")
	e.sched.FailNext(fakes.MethodDispatch, unknown)
	id := e.submit("req").RunID
	for range 2 {
		e.clock.Advance(14 * time.Minute)
		e.sched.FailNext(fakes.MethodDispatch, unknown)
		e.hub.Reconcile(t.Context())
	}
	e.clock.Advance(14 * time.Minute)
	e.hub.Reconcile(t.Context())
	e.wantState(id, contract.StateInfraError)
	if got := e.sched.dispatches.Load(); got != 3 {
		t.Errorf("dispatches = %d, want 3", got)
	}
}

func TestObservation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*env)
		want   contract.State
		reason string
	}{
		"exit without a result": {func(e *env) { e.sched.Exit("child-1", "out of memory") }, contract.StateInfraError, "out of memory"},
		"lost allocation":       {func(e *env) { e.sched.LoseAllocation("child-1", "node\ndown") }, contract.StateInfraError, "node down"},
		"forgotten child":       {func(e *env) { e.sched.Forget("child-1") }, contract.StateInfraError, "the scheduler no longer knows the child job"},
		"disconnected":          {func(e *env) { e.sched.Disconnect("child-1") }, contract.StateRunning, ""},
		"observe fails":         {func(e *env) { e.sched.FailNext(fakes.MethodObserve, errors.New("down")) }, contract.StateRunning, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			id := e.submit("req").RunID
			tc.change(e)
			e.hub.Reconcile(t.Context())
			if s := e.wantState(id, tc.want); s.Reason != tc.reason {
				t.Errorf("reason = %q, want %q", s.Reason, tc.reason)
			}
		})
	}
}

func TestQueuedUntilPlaced(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sched.SetNoCapacity("no node has 16 GB free")
	id := e.submit("req").RunID
	if s := e.wantState(id, contract.StateQueued); s.Reason != "no node has 16 GB free" {
		t.Errorf("reason = %q", s.Reason)
	}
	e.clock.Advance(time.Minute)
	e.sched.AddCapacity()
	e.hub.Reconcile(t.Context())
	s := e.wantState(id, contract.StateRunning)
	if s.Reason != "" || s.ElapsedMS != time.Minute.Milliseconds() {
		t.Errorf("status = %+v", s)
	}
}

func TestCancel(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		before func(*env) // before the cancel
		first  contract.State
		after  func(*env)
		want   contract.State
	}{
		"confirmed at once": {first: contract.StateCanceled, want: contract.StateCanceled},
		"exit not yet confirmed": {
			before: func(e *env) { e.sched.HoldExits() }, first: contract.StateCanceling,
			want: contract.StateCanceling,
		},
		"confirmed later": {
			before: func(e *env) { e.sched.HoldExits() }, first: contract.StateCanceling,
			after: func(e *env) { e.sched.ReleaseExits() }, want: contract.StateCanceled,
		},
		"exited before the cancel": {
			before: func(e *env) { e.sched.Exit("child-1", "") }, first: contract.StateCanceled,
			want: contract.StateCanceled,
		},
		"allocation lost while canceling": {
			before: func(e *env) { e.sched.HoldExits() }, first: contract.StateCanceling,
			after: func(e *env) { e.sched.LoseAllocation("child-1", "") }, want: contract.StateInfraError,
		},
		"disconnected": {
			before: func(e *env) { e.sched.Disconnect("child-1") }, first: contract.StateCanceling,
			want: contract.StateCanceling,
		},
		"stopped on reconnect": {
			before: func(e *env) { e.sched.Disconnect("child-1") }, first: contract.StateCanceling,
			after: func(e *env) { e.sched.Reconnect("child-1") }, want: contract.StateCanceled,
		},
		"first Stop fails": {
			before: func(e *env) { e.sched.FailNext(fakes.MethodStop, errors.New("down")) }, first: contract.StateCanceling,
			want: contract.StateCanceled,
		},
		"forgotten child": {
			before: func(e *env) { e.sched.Forget("child-1") }, first: contract.StateInfraError,
			want: contract.StateInfraError,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			id := e.submit("req").RunID
			if tc.before != nil {
				tc.before(e)
			}
			if got := e.cancel(id); got.State != tc.first {
				t.Fatalf("cancel = %s, want %s", got.State, tc.first)
			}
			if tc.after != nil {
				tc.after(e)
			}
			// A restarted hub carries the cancel on.
			e.restart()
			e.hub.Reconcile(t.Context())
			e.wantState(id, tc.want)
		})
	}
}

func TestCancelNeverDispatched(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.upload(e.token, archive)
	e.hub.CrashAt("submitted")
	e.trySubmit(e.token, scope, "req")
	id := e.submit("req").RunID

	if got := e.cancel(id); got.State != contract.StateCanceled {
		t.Fatalf("cancel = %s", got.State)
	}
	e.hub.Reconcile(t.Context())
	if got := e.sched.dispatches.Load(); got != 0 {
		t.Errorf("dispatches = %d, want 0", got)
	}
}

func TestCancelUncertainDispatch(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		arrange func(*env)
		wait    time.Duration
		want    contract.State
	}{
		"child exists":         {func(e *env) { e.sched.LoseNextDispatchResponse() }, 0, contract.StateCanceled},
		"child may still come": {func(e *env) { e.sched.FailNext(fakes.MethodDispatch, errors.New("timeout")) }, 59 * time.Second, contract.StateCanceling},
		"child never made":     {func(e *env) { e.sched.FailNext(fakes.MethodDispatch, errors.New("timeout")) }, time.Minute, contract.StateCanceled},
		"too old to know":      {func(e *env) { e.sched.FailNext(fakes.MethodDispatch, errors.New("timeout")) }, time.Hour, contract.StateInfraError},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			tc.arrange(e)
			id := e.submit("req").RunID
			e.clock.Advance(tc.wait)
			e.cancel(id)
			e.wantState(id, tc.want)
			// Canceling never dispatches again.
			if got := e.sched.dispatches.Load(); got != 1 {
				t.Errorf("dispatches = %d, want 1", got)
			}
		})
	}
}

func TestCancelAndCompletion(t *testing.T) {
	t.Parallel()
	t.Run("result first", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		id := e.submit("req").RunID
		wantNoContent(t, e.putResult(id, e.runnerToken(id), passed))
		if got := e.cancel(id); got.State != contract.StatePassed {
			t.Fatalf("cancel = %s", got.State)
		}
	})
	t.Run("result while canceling wins", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		id := e.submit("req").RunID
		e.sched.HoldExits()
		e.cancel(id)
		wantNoContent(t, e.putResult(id, e.runnerToken(id), passed))
		e.sched.ReleaseExits()
		e.hub.Reconcile(t.Context())
		e.wantState(id, contract.StatePassed)
	})
	t.Run("at once", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		for i := range 25 {
			id := e.submit("req-" + string(rune('a'+i))).RunID
			token := e.runnerToken(id)
			var canceled contract.CancelResponse
			var uploaded int
			var wg sync.WaitGroup
			wg.Go(func() { canceled = e.cancel(id) })
			wg.Go(func() { uploaded = e.putResult(id, token, passed).Code })
			wg.Wait()

			final := e.status(id).State
			switch {
			case uploaded == http.StatusNoContent && final == contract.StatePassed && canceled.State == contract.StatePassed:
			case uploaded == http.StatusConflict && final == contract.StateCanceled && canceled.State == contract.StateCanceled:
			default:
				t.Fatalf("upload %d, cancel %s, final %s", uploaded, canceled.State, final)
			}
		}
	})
}

func limitedPolicy(concurrent, queued int) hub.Policy {
	p := defaultPolicy()
	p.MaxConcurrentPerClient, p.MaxQueued = concurrent, queued
	return p
}

func TestConcurrencyAndQueue(t *testing.T) {
	t.Parallel()
	e := newEnv(t, limitedPolicy(1, 2))
	first := e.submit("one").RunID
	second := e.submit("two").RunID
	third := e.submit("three").RunID
	e.wantState(first, contract.StateRunning)
	if s := e.wantState(second, contract.StatePending); s.Reason == "" {
		t.Error("a waiting run should say why")
	}
	wantCode(t, e.trySubmit(e.token, scope, "four"), contract.CodePolicyDenied)
	// A known request is answered even when the queue is full.
	if r := e.submit("two"); r.RunID != second {
		t.Errorf("repeat = %+v", r)
	}
	// Another client has its own slots, whatever alice has waiting.
	bob := e.addClient("bob")
	e.upload(bob, archive)
	if r := decode[contract.RunResponse](t, e.trySubmit(bob, scope, "one"), http.StatusOK); r.State != contract.StateRunning {
		t.Errorf("bob = %s", r.State)
	}

	wantNoContent(t, e.putResult(first, e.runnerToken(first), passed))
	e.hub.Reconcile(t.Context())
	e.wantState(second, contract.StateRunning)
	e.wantState(third, contract.StatePending)
}

func TestNewRunDoesNotPassTheQueue(t *testing.T) {
	t.Parallel()
	e := newEnv(t, limitedPolicy(1, 5))
	first := e.submit("one").RunID
	second := e.submit("two").RunID
	wantNoContent(t, e.putResult(first, e.runnerToken(first), passed))
	third := e.submit("three").RunID // a slot is free, but two waited longer
	e.wantState(third, contract.StatePending)
	e.hub.Reconcile(t.Context())
	e.wantState(second, contract.StateRunning)
	e.wantState(third, contract.StatePending)
}

func TestStatusWaits(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		wake func(*env, string)
		want contract.State
	}{
		// One transition only: a cancel makes two, and either may be seen.
		"until the state changes": {func(e *env, id string) {
			wantNoContent(e.t, e.putResult(id, e.runnerToken(id), passed))
		}, contract.StatePassed},
		"until the wait ends": {func(e *env, _ string) { e.clock.Advance(30 * time.Second) }, contract.StateRunning},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			id := e.submit("req").RunID
			got := make(chan contract.StatusResponse, 1)
			go func() {
				w := e.do("GET", contract.StatusPath(contract.StatusRequest{RunID: id, WaitMS: 30000}), e.token, scope, nil)
				var s contract.StatusResponse
				if w.Code == http.StatusOK {
					s = decode[contract.StatusResponse](t, w, http.StatusOK)
				}
				got <- s
			}()
			if err := e.clock.AwaitWaiters(t.Context(), 1); err != nil {
				t.Fatal(err)
			}
			select {
			case s := <-got:
				t.Fatalf("answered before anything happened: %+v", s)
			default:
			}
			tc.wake(e, id)
			if s := <-got; s.State != tc.want {
				t.Errorf("state = %q, want %q", s.State, tc.want)
			}
		})
	}
}

func TestRunReconcilesAtStartupAndPeriodically(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.upload(e.token, archive)
	e.hub.CrashAt("dispatching")
	id := decode[contract.RunResponse](t, e.trySubmit(e.token, scope, "req"), http.StatusOK).RunID

	e.restart()
	e.clock.Advance(time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.hub.Run(ctx)
	}()
	defer func() { cancel(); <-done }()

	if err := e.clock.AwaitWaiters(ctx, 1); err != nil { // the loop is up
		t.Fatal(err)
	}
	e.runUntil(id, contract.StateRunning)

	e.sched.Exit("child-1", "")
	e.runUntil(id, contract.StateInfraError)
}

// runUntil lets a running Hub.Run pass its ticks until a run has the state.
func (e *env) runUntil(id string, want contract.State) {
	e.t.Helper()
	deadline, cancel := context.WithTimeout(e.t.Context(), 10*time.Second) // only a failing test gets there
	defer cancel()
	for e.stateOf(id) != want {
		if deadline.Err() != nil {
			e.t.Fatalf("run %s is %s, want %s", id, e.stateOf(id), want)
		}
		e.clock.Advance(3 * time.Second)
		runtime.Gosched()
	}
}

// A scheduler call that hangs holds up only its own run, and that run is not
// driven a second time meanwhile.
func TestHangingCallHoldsUpOneRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	stuck := e.submit("stuck").RunID
	other := e.submit("other").RunID
	var looks atomic.Int32
	release := make(chan struct{})
	seen := make(chan struct{}, 1)
	e.sched.onObserve = func(_ context.Context, childID string, _ *hub.Observation) {
		if childID == "child-1" {
			looks.Add(1)
			<-release
			return
		}
		select {
		case seen <- struct{}{}:
		default:
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second) // only a failing test gets there
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.hub.Run(ctx)
	}()
	<-seen // the first pass looked at the other run, and saw it running
	// More ticks than runs that may be driven at once.
	for range 20 {
		if err := e.clock.AwaitWaiters(ctx, 1); err != nil {
			t.Fatal("the loop stopped ticking")
		}
		e.clock.Advance(3 * time.Second)
	}
	e.sched.Exit("child-2", "")
	e.runUntil(other, contract.StateInfraError)
	if n := looks.Load(); n != 1 {
		t.Errorf("the stuck run was looked at %d times", n)
	}
	cancel()
	close(release)
	<-done // Run waits for the step it left running
	e.wantState(stuck, contract.StateRunning)
}

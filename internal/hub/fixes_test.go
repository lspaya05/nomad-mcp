package hub_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

var errTimeout = errors.New("timeout")

func TestRedispatchWaitsForTheEarlierCall(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sched.FailNext(fakes.MethodDispatch, errTimeout)
	id := e.submit("req").RunID
	e.clock.Advance(59 * time.Second)
	e.hub.Reconcile(t.Context())
	if got := e.sched.dispatches.Load(); got != 1 {
		t.Fatalf("dispatches at 59 s = %d, want 1", got)
	}
	e.wantState(id, contract.StateDispatching)
	e.clock.Advance(time.Second)
	e.hub.Reconcile(t.Context())
	e.wantState(id, contract.StateRunning)
}

// A cancel right after a retry must allow for that retry still being in flight.
func TestCancelAfterARedispatch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sched.FailNext(fakes.MethodDispatch, errTimeout)
	id := e.submit("req").RunID
	e.clock.Advance(2 * time.Minute)
	e.sched.FailNext(fakes.MethodDispatch, errTimeout)
	e.hub.Reconcile(t.Context())
	if got := e.sched.dispatches.Load(); got != 2 {
		t.Fatalf("dispatches = %d, want 2", got)
	}
	e.cancel(id)
	e.wantState(id, contract.StateCanceling)
}

func TestCancelAtTheEndOfTheWindow(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sched.FailNext(fakes.MethodDispatch, errTimeout)
	id := e.submit("req").RunID
	e.clock.Advance(30 * time.Minute)
	e.cancel(id)
	e.wantState(id, contract.StateInfraError)
}

func TestCancelingRunKeepsItsSlot(t *testing.T) {
	t.Parallel()
	e := newEnv(t, limitedPolicy(1, 5))
	first := e.submit("one").RunID
	e.sched.HoldExits()
	e.cancel(first)
	second := e.submit("two").RunID
	e.hub.Reconcile(t.Context())
	e.wantState(second, contract.StatePending)
}

func TestFreeSlotIsNotAFullQueue(t *testing.T) {
	t.Parallel()
	e := newEnv(t, limitedPolicy(2, 0))
	e.upload(e.token, archive)
	e.hub.CrashAt("submitted") // recorded, not yet claimed
	e.trySubmit(e.token, scope, "one")
	second := e.submit("two").RunID
	e.hub.Reconcile(t.Context())
	e.hub.Reconcile(t.Context())
	e.wantState(second, contract.StateRunning)
	e.wantState(e.submit("one").RunID, contract.StateRunning)
}

func TestCallerGoingAwayDoesNotInterruptADispatch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.upload(e.token, archive)
	e.hub.CrashAt("submitted")
	e.trySubmit(e.token, scope, "req")
	ctx, cancel := context.WithCancel(t.Context())
	e.sched.onDispatch = cancel
	e.hub.Reconcile(ctx)
	e.wantState(e.submit("req").RunID, contract.StateRunning)
}

func TestStopIsSentWhenTheFirstLookFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.submit("req").RunID
	e.sched.FailNext(fakes.MethodObserve, errTimeout)
	e.cancel(id)
	if got := e.sched.stops.Load(); got != 1 {
		t.Fatalf("stops = %d, want 1", got)
	}
	e.wantState(id, contract.StateCanceled)
}

func TestSlowRunDoesNotHoldUpOthers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	slow := e.submit("one").RunID
	other := e.submit("two").RunID
	release := make(chan struct{})
	e.sched.onObserve = func(ctx context.Context, childID string, _ *hub.Observation) {
		if childID == "child-1" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	e.sched.Exit("child-2", "")

	passed := make(chan struct{})
	go func() {
		defer close(passed)
		e.hub.Reconcile(t.Context())
	}()
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		// Returns once the other run ends; the fake clock never times it out.
		e.do("GET", contract.StatusPath(contract.StatusRequest{RunID: other, WaitMS: 30000}), e.token, scope, nil)
	}()
	select {
	case <-answered:
	case <-time.After(5 * time.Second): // only reached when broken
		t.Error("the other run waited for the slow one")
	}
	close(release)
	<-passed
	<-answered
	e.wantState(slow, contract.StateRunning)
}

func TestRevokeCancelsTheClientsRuns(t *testing.T) {
	t.Parallel()
	e := newEnv(t, limitedPolicy(1, 5))
	running := e.submit("one").RunID
	waiting := e.submit("two").RunID
	bob := e.addClient("bob")
	e.upload(bob, archive)
	theirs := decode[contract.RunResponse](t, e.trySubmit(bob, scope, "one"), http.StatusOK).RunID

	if err := e.store.RevokeClient(t.Context(), "alice"); err != nil {
		t.Fatal(err)
	}
	e.hub.Reconcile(t.Context())
	e.hub.Reconcile(t.Context())
	if got := e.sched.dispatches.Load(); got != 2 {
		t.Errorf("dispatches = %d, want 2: the waiting run must not start", got)
	}
	for id, want := range map[string]contract.State{
		running: contract.StateCanceled, waiting: contract.StateCanceled,
	} {
		if got := e.stateOf(id); got != want {
			t.Errorf("run %s = %s, want %s", id, got, want)
		}
	}
	w := e.do("GET", contract.StatusPath(contract.StatusRequest{RunID: theirs}), bob, scope, nil)
	if s := decode[contract.StatusResponse](t, w, http.StatusOK); s.State != contract.StateRunning {
		t.Errorf("another client's run = %s", s.State)
	}
}

// A request authenticated before the revoke must not add a run after it.
func TestSubmitThatRacesARevoke(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.upload(e.token, archive)
	body := &hookReader{r: strings.NewReader(string(submitBody("req", archive))), hook: func() {
		if err := e.store.RevokeClient(t.Context(), "alice"); err != nil {
			t.Error(err)
		}
	}}
	wantCode(t, e.serve(e.request("POST", contract.SubmitPath(), e.token, scope, body)), contract.CodeUnauthorized)
	if got := e.sched.dispatches.Load(); got != 0 {
		t.Errorf("dispatches = %d", got)
	}
}

func TestConflictNamesTheExistingRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.submit("req")
	e.upload(e.token, "other bytes")
	w := e.do("POST", contract.SubmitPath(), e.token, scope, submitBody("req", "other bytes"))
	wantCode(t, w, contract.CodeRequestConflict)
	if !strings.Contains(w.Body.String(), first.RunID) {
		t.Errorf("conflict does not name %s: %s", first.RunID, w.Body)
	}
}

func TestSnapshotLimits(t *testing.T) {
	t.Parallel()
	for name, limit := range map[string]func(*hub.Policy){
		"count": func(p *hub.Policy) { p.MaxSnapshotsPerClient = 2 },
		"bytes": func(p *hub.Policy) { p.MaxSnapshotBytesPerClient = 8 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := defaultPolicy()
			limit(&p)
			e := newEnv(t, p)
			has := func(data string) bool {
				_, err := os.Stat(filepath.Join(e.dir, "snapshots", "alice", digestOf(data)))
				return err == nil
			}
			submit := func(requestID, data string) string {
				w := e.do("POST", contract.SubmitPath(), e.token, scope, submitBody(requestID, data))
				return decode[contract.RunResponse](t, w, http.StatusOK).RunID
			}
			put := func(data string) {
				e.clock.Advance(time.Second)
				e.upload(e.token, data)
			}
			put("aaaa") // the oldest, but in use
			first := submit("one", "aaaa")
			put("bbbb")
			put("cccc")
			if !has("aaaa") || has("bbbb") || !has("cccc") {
				t.Fatalf("a=%v b=%v c=%v, want the oldest unused one removed", has("aaaa"), has("bbbb"), has("cccc"))
			}
			put("cccc") // already stored: needs no room
			bob := e.addClient("bob")
			e.upload(bob, "bobs")

			submit("two", "cccc")
			wantCode(t, e.do("PUT", contract.UploadSnapshotPath(digestOf("dddd")), e.token, scope, []byte("dddd")),
				contract.CodePolicyDenied)
			if !has("aaaa") || !has("cccc") || has("dddd") {
				t.Error("a refused upload changed what is stored")
			}
			wantNoContent(t, e.putResult(first, e.runnerToken(first), passed))
			put("dddd")
			if has("aaaa") || !has("dddd") {
				t.Error("a finished run's snapshot should make room")
			}
		})
	}
}

func TestRunIsBoundToItsFirstAllocation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.submit("req").RunID
	e.sched.onObserve = func(_ context.Context, _ string, o *hub.Observation) { o.AllocationID = replacement }
	token := fakes.Token(replacement)
	refused := func() {
		t.Helper()
		wantCode(t, e.download(id, digestOf(archive), token), contract.CodeNotFound)
		wantCode(t, e.putArtifact(id, token, contract.ArtifactLog, "x"), contract.CodeNotFound)
		wantCode(t, e.putResult(id, token, passed), contract.CodeNotFound)
	}
	refused()
	e.wantState(id, contract.StateRunning)
	if _, alloc := e.child(id); alloc != "alloc-child-1" {
		t.Fatalf("bound to %q", alloc)
	}
	// Seeing the replacement means the bound allocation was given up.
	e.hub.Reconcile(t.Context())
	e.wantState(id, contract.StateInfraError)
	if _, alloc := e.child(id); alloc != "alloc-child-1" {
		t.Errorf("rebound to %q", alloc)
	}
	if got := e.sched.stops.Load(); got == 0 {
		t.Error("the replacement was not stopped")
	}
	refused()
}

func TestReplacementWhileCancelingIsNotCanceled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.submit("req").RunID
	e.sched.onObserve = func(_ context.Context, _ string, o *hub.Observation) { o.AllocationID = replacement }
	e.cancel(id)
	e.wantState(id, contract.StateInfraError)
}

func TestLostChildIsStoppedUntilConfirmed(t *testing.T) {
	t.Parallel()
	for name, confirm := range map[string]func(*env){
		"exited":    func(e *env) { e.sched.Exit("child-1", "") },
		"forgotten": func(e *env) { e.sched.Forget("child-1") },
	} {
		for _, canceling := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				id := e.submit("req").RunID
				if canceling {
					e.sched.HoldExits()
					e.cancel(id)
				}
				e.sched.LoseAllocation("child-1", "node down")
				stopped := func() int32 {
					before := e.sched.stops.Load()
					e.hub.Reconcile(t.Context())
					return e.sched.stops.Load() - before
				}
				if stopped() == 0 {
					t.Fatal("a lost child received no Stop")
				}
				e.wantState(id, contract.StateInfraError)
				e.restart()
				e.sched.FailNext(fakes.MethodStop, errTimeout)
				if stopped() != 1 || stopped() != 1 {
					t.Fatal("stopping ended without a confirmation")
				}
				confirm(e)
				stopped()
				if stopped() != 0 {
					t.Error("still stopping a confirmed child")
				}
				e.wantState(id, contract.StateInfraError)
			})
		}
	}
}

func TestForgottenWhileCanceling(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		queued, stopAccepted bool
		disconnected         bool
		want                 contract.State
	}{
		"queued and stopped":  {queued: true, stopAccepted: true, want: contract.StateCanceled},
		"queued, not stopped": {queued: true, want: contract.StateInfraError},
		"after running":       {stopAccepted: true, want: contract.StateInfraError},
		"after disconnected":  {stopAccepted: true, disconnected: true, want: contract.StateInfraError},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			if tc.queued {
				e.sched.SetNoCapacity("full")
			}
			id := e.submit("req").RunID
			if tc.disconnected {
				e.sched.Disconnect("child-1")
			}
			// The child stays as it is, whether or not the Stop is accepted.
			e.sched.ignoreStop = tc.stopAccepted
			if !tc.stopAccepted {
				e.sched.FailNext(fakes.MethodStop, errTimeout)
			}
			e.cancel(id)
			e.wantState(id, contract.StateCanceling)
			e.sched.Forget("child-1")
			e.restart()
			e.hub.Reconcile(t.Context())
			if s := e.wantState(id, tc.want); tc.want == contract.StateInfraError && s.Reason == "" {
				t.Error("no reason")
			}
		})
	}
}

// The store itself refuses to rebind, whatever its caller believes.
func TestBindingIsCompareAndSet(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.submit("req").RunID
	if err := e.hub.Bind(t.Context(), id, replacement); err == nil {
		t.Error("rebound a bound run")
	}
	if _, alloc := e.child(id); alloc != "alloc-child-1" {
		t.Errorf("bound to %q", alloc)
	}
}

package e2e_test

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
)

const lead = contract.Scope("session:lead")

var cursors = regexp.MustCompile(`more: cursor (\S+)`)

// The committed file says one thing and the uncommitted edit another, so the
// state shows which one was tested.
func TestVerdicts(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		committed, edit string
		state           contract.State
		status          string
		result          []string
	}{
		"pass":          {"fail", "pass", contract.StatePassed, "", []string{"tests: 1 passed, 0 failed, 0 skipped"}},
		"failing test":  {"pass", "fail", contract.StateFailed, "", []string{"tests: 0 passed, 1 failed", "first failure: x/a.TestTwo", "a_test.go:5", "junit: cursor"}},
		"broken runner": {"pass", "broken", contract.StateInfraError, "without a test result: go: cannot find the toolchain", []string{"reason: go test exited 2"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStack(t)
			a := s.agent(s.client("alice"), lead, worktree(t, c.committed))
			write(t, a.tree, "verdict", c.edit)

			id, ack := a.run("req")
			if ack != "run "+id+" queued\nsnapshot left out 1 files" {
				t.Errorf("ack = %q", ack)
			}
			j := s.nomad.child(t, id)
			alloc := s.nomad.place(j)
			s.tick()
			a.wantStatus(id, contract.StateRunning)

			if err := <-s.start(j, alloc, false).done; err != nil {
				t.Fatal(err)
			}
			a.wantStatus(id, c.state, c.status)
			result, _ := a.call(contract.ToolResult, obj{"run_id": id})
			for _, want := range c.result {
				if !strings.Contains(result, want) {
					t.Errorf("result %q does not say %q", result, want)
				}
			}
			// Every page of the failure and then of the log is within the budget.
			pages := 0
			for m := cursors.FindStringSubmatch(result); m != nil; m = cursors.FindStringSubmatch(result) {
				result, _ = a.call(contract.ToolResult, obj{"run_id": id, "cursor": m[1]})
				if pages++; pages > 100 {
					t.Fatal("the cursor does not end")
				}
			}
			if c.state == contract.StateFailed && pages < 10 {
				t.Errorf("only %d pages of %d bytes of output", pages, 2*len(failureOutput))
			}
		})
	}
}

// The hub's own loop, not the test, carries the runs forward.
func TestRunLoopDrivesTheRuns(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	a := s.agent(s.client("alice"), lead, worktree(t, "pass"))
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.hub.Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	// await lets the loop tick until the status shows the state.
	await := func(id string, state contract.State) {
		t.Helper()
		for {
			if err := s.clock.AwaitWaiters(ctx, 1); err != nil {
				t.Fatalf("the run never became %s", state)
			}
			text, _ := a.call(contract.ToolStatus, obj{"run_id": id})
			if strings.HasPrefix(text, "run "+id+" "+string(state)+" ") {
				return
			}
			s.clock.Advance(3 * time.Second)
		}
	}

	id, _ := a.run("passes")
	j := s.nomad.child(t, id)
	alloc := s.nomad.place(j)
	await(id, contract.StateRunning)
	if err := <-s.start(j, alloc, false).done; err != nil {
		t.Fatal(err)
	}
	await(id, contract.StatePassed)

	id, _ = a.run("crashes")
	alloc = s.nomad.place(s.nomad.child(t, id))
	await(id, contract.StateRunning)
	s.nomad.set(alloc, "failed", 1)
	await(id, contract.StateInfraError)
}

// A runner that dies without a result is told apart from failing tests.
func TestRunnerCrash(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	a := s.agent(s.client("alice"), lead, worktree(t, "pass"))
	id, _ := a.run("req")
	alloc := s.nomad.place(s.nomad.child(t, id))
	s.tick()
	s.nomad.set(alloc, "failed", 1)
	s.tick()
	a.wantStatus(id, contract.StateInfraError, "reason: the runner exited with code 1")
}

func TestQueuedRunShowsItsReason(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.nomad.noCapacity = true
	a := s.agent(s.client("alice"), lead, worktree(t, "pass"))
	id, _ := a.run("req")
	s.tick()
	a.wantStatus(id, contract.StateQueued, "reason: no capacity: memory exhausted on 1 node(s)")
}

func TestRequestID(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	a := s.agent(s.client("alice"), lead, worktree(t, "pass"))
	id, _ := a.run("req")
	again, ack := a.run("req")
	if again != id || !strings.Contains(ack, "(existing)") {
		t.Errorf("second run = %q", ack)
	}
	if children, dispatches := s.nomad.counts(); children != 1 || dispatches != 1 {
		t.Errorf("%d jobs from %d dispatches", children, dispatches)
	}
	write(t, a.tree, "verdict", "fail")
	text, isError := a.call(contract.ToolRun, obj{"request_id": "req", "template": "go", "profile": "small"})
	if !isError || !strings.HasPrefix(text, "REQUEST_CONFLICT: ") || !strings.Contains(text, id) {
		t.Errorf("conflict = %q", text)
	}
}

// The answer to the dispatch is lost, and the hub restarts, once before it has
// found the child and once while the tests run.
func TestLostDispatchAndRestarts(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.nomad.loseDispatch = true
	a := s.agent(s.client("alice"), lead, worktree(t, "pass"))
	id, ack := a.run("req")
	if !strings.Contains(ack, " dispatching") {
		t.Fatalf("ack = %q", ack)
	}
	s.restart()
	s.tick()
	a.wantStatus(id, contract.StateQueued)

	j := s.nomad.child(t, id)
	c := s.start(j, s.nomad.place(j), true)
	s.awaitHeld(c)
	s.tick()
	a.wantStatus(id, contract.StateRunning)
	s.restart()
	s.tick()
	a.wantStatus(id, contract.StateRunning)

	c.free()
	if err := <-c.done; err != nil {
		t.Fatal(err)
	}
	a.wantStatus(id, contract.StatePassed)
	if children, dispatches := s.nomad.counts(); children != 1 || dispatches != 1 {
		t.Errorf("%d jobs from %d dispatches", children, dispatches)
	}
}

func TestCancelIsConfirmedByTheExit(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	a := s.agent(s.client("alice"), lead, worktree(t, "pass"))
	id, _ := a.run("req")
	j := s.nomad.child(t, id)
	alloc := s.nomad.place(j)
	c := s.start(j, alloc, true)
	s.awaitHeld(c)
	s.tick()

	if text, _ := a.call(contract.ToolCancel, obj{"run_id": id}); text != "run "+id+" canceling" {
		t.Errorf("cancel = %q", text)
	}
	if !s.nomad.stopped(j) {
		t.Fatal("the job was not stopped")
	}
	s.tick()
	a.wantStatus(id, contract.StateCanceling)

	// Nomad signals the runner, which uploads nothing for interrupted tests.
	c.stop()
	if err := <-c.done; err == nil {
		t.Error("a stopped runner reported success")
	}
	s.tick()
	a.wantStatus(id, contract.StateCanceling)
	s.nomad.set(alloc, "complete", 0)
	s.tick()
	a.wantStatus(id, contract.StateCanceled)
	if s.resultUploads.Load() != 0 {
		t.Error("the runner uploaded a result")
	}
}

// Nomad's "lost" can turn into "complete" when the worker returns, after it has
// placed a replacement. The run keeps its one test execution either way.
func TestLostThenReplacementThenComplete(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		hubSawTheLoss bool
		reason        string
	}{
		"the hub saw the loss":    {true, "reason: the worker was lost"},
		"the hub missed the loss": {false, "reason: the scheduler replaced the allocation"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStack(t)
			a := s.agent(s.client("alice"), lead, worktree(t, "pass"))
			id, _ := a.run("req")
			j := s.nomad.child(t, id)
			first := s.nomad.place(j)
			original := s.start(j, first, true)
			s.awaitHeld(original)
			s.tick()

			s.nomad.set(first, "lost", 0)
			if c.hubSawTheLoss {
				s.tick()
				a.wantStatus(id, contract.StateInfraError, c.reason)
			}
			second := s.nomad.place(j)
			// The replacement may call before the hub looks again.
			refused := s.start(j, second, true)
			if err := <-refused.done; err == nil || !strings.Contains(err.Error(), "404") {
				t.Errorf("replacement runner: %v", err)
			}
			select {
			case <-refused.held:
				t.Error("the replacement ran the tests")
			default:
			}
			s.nomad.set(first, "complete", 0)
			s.tick()
			a.wantStatus(id, contract.StateInfraError, c.reason)
			if !s.nomad.stopped(j) {
				t.Error("the job was not stopped")
			}
			// The returning worker's result comes too late.
			original.free()
			if err := <-original.done; err == nil {
				t.Error("a late result was accepted")
			}
			a.wantStatus(id, contract.StateInfraError, c.reason)
		})
	}
}

// The hub accepts the result and the answer is lost. The runner sends it again,
// is told the run finished, and takes that as delivered.
func TestRepeatedResultUpload(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	a := s.agent(s.client("alice"), lead, worktree(t, "pass"))
	id, _ := a.run("req")
	j := s.nomad.child(t, id)
	alloc := s.nomad.place(j)
	s.dropResult.Store(true)

	// The runner waits a second before it tries again.
	clock := fakes.NewClock()
	done := s.startWithClock(j, alloc, clock)
	// One wait is the tests' timeout, the other the retry.
	if err := clock.AwaitWaiters(s.ctx, 2); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	if err := <-done; err != nil {
		t.Fatalf("runner: %v", err)
	}
	if n := s.resultUploads.Load(); n != 2 {
		t.Errorf("%d result uploads", n)
	}
	a.wantStatus(id, contract.StatePassed)
}

func TestAnotherOwnerSeesNothing(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	alice := s.client("alice")
	tree := worktree(t, "pass")
	mine := s.agent(alice, lead, tree)
	id, _ := mine.run("req")

	for name, other := range map[string]*agent{
		"another client":  s.agent(s.client("bob"), lead, tree),
		"another session": s.agent(alice, "pane:worker", tree),
	} {
		for _, tool := range []string{contract.ToolStatus, contract.ToolResult, contract.ToolCancel} {
			theirs, isError := other.call(tool, obj{"run_id": id})
			absent, _ := other.call(tool, obj{"run_id": "r-" + strings.Repeat("0", 32)})
			if !isError || theirs != absent || theirs != "NOT_FOUND: run not found" {
				t.Errorf("%s, %s: %q, absent: %q", name, tool, theirs, absent)
			}
		}
	}
	mine.wantStatus(id, contract.StateQueued)
}

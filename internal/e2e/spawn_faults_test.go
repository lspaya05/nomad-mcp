package e2e_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

// pokes steps the bridge a few times, a few seconds apart.
func (c *cluster) pokes(p *proc, id string, n int) contract.StatusResponse {
	c.t.Helper()
	for range n {
		c.tick()
		_, _, _ = p.Step(c.ctx, id)
		c.check()
		c.clock.Advance(5 * time.Second)
	}
	return c.status(id)
}

func (c *cluster) sent() (n int) {
	c.world.mu.Lock()
	defer c.world.mu.Unlock()
	for _, sends := range c.world.sends {
		n += sends
	}
	return n
}

// once runs f ahead of the bridge's first call whose text contains match.
func once(p *proc, match string, f func()) {
	done := false
	p.before = func(call string) {
		if !done && strings.Contains(call, match) {
			done = true
			f()
		}
	}
}

// A run that ends while the bridge is in the middle of a step accepts no further
// one, so nothing is started or sent for it.
func TestEndedDuringAStep(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		during string
		end    func(c *cluster, id string)
	}{
		"canceled before the create": {"repos list", func(c *cluster, id string) { c.cancel(id) }},
		"drained before the create":  {"repos list", func(c *cluster, id string) { c.sched.Exit("child-1", "node drain") }},
		"released before the send": {"rev-parse HEAD", func(c *cluster, id string) {
			if err := c.store.ReleaseSpawn(c.ctx, id, c.clock.Now()); err != nil {
				c.t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			p := c.bridge()
			id := c.spawn(p, "req")
			once(p, tc.during, func() {
				tc.end(c, id)
				c.tick()
			})
			s := c.pokes(p, id, 3)
			if !s.State.Terminal() || c.sent() != 0 {
				t.Fatalf("%s %q, %d tasks", s.State, s.Reason, c.sent())
			}
			if tc.during == "repos list" && c.world.creates[id] != 0 {
				t.Fatal("a pane was made")
			}
		})
	}
}

// Pane makes a Pane a member of the Session only once its create has answered.
// One whose answer was lost or late gets no task, and is closed.
func TestLostCreateAnswer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		set    func(*world)
		cancel bool
		want   contract.State
	}{
		"lost":          {func(w *world) { w.noJoin = true }, false, contract.StateInfraError},
		"late":          {func(w *world) { w.late = true }, false, contract.StateInfraError},
		"lost canceled": {func(w *world) { w.noJoin = true }, true, contract.StateCanceled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			tc.set(c.world)
			p := c.bridge()
			id := c.spawn(p, "req")
			c.pokes(p, id, 1)
			if tc.cancel {
				c.cancel(id)
			}
			if name == "late" {
				if s := c.pokes(p, id, 3); s.State != contract.StateRunning || !strings.Contains(s.Reason, "still creating") {
					t.Fatalf("while Pane is creating: %s %q", s.State, s.Reason)
				}
			}
			c.world.finishSetup()
			s := c.drive(p, id, ended)
			if s.State != tc.want || (!tc.cancel && !strings.Contains(s.Reason, "a new request_id starts over")) || c.sent() != 0 {
				t.Fatalf("%s %q, %d tasks", s.State, s.Reason, c.sent())
			}
			c.noOrphan(id)
		})
	}
}

// With two Panes of the run's name there is no telling which is its own.
func TestTwoPanesOfOneNameAreNotTouched(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	c.world.noJoin = true
	p := c.bridge()
	id := c.spawn(p, "req")
	c.pokes(p, id, 1)
	c.world.set(func() {
		c.world.panes["pane-copy"] = &paneState{id: "pane-copy", name: id, panels: map[string]*panelState{}}
	})
	s := c.pokes(p, id, 5)
	if s.State != contract.StateRunning || !strings.Contains(s.Reason, "several panes") || len(c.world.agentTabs()) != 1 {
		t.Fatalf("%s %q", s.State, s.Reason)
	}
}

// A tab that Pane has not started after its own restart has not ended.
func TestPaneRestartKeepsCapacity(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	p := c.bridge()
	id := c.spawn(p, "req")
	c.drive(p, id, atStep(contract.StepSent))
	c.world.restartApp(false)
	if s := c.pokes(p, id, 5); s.State != contract.StateRunning || !strings.Contains(s.Reason, "restart of Pane") {
		t.Fatalf("%s %q", s.State, s.Reason)
	}
	c.world.restartApp(true)
	c.world.report("done")
	if got := c.drive(p, id, ended).State; got != contract.StatePassed {
		t.Fatalf("state = %s", got)
	}
}

// A bridge that stalls between recording the create and making it makes nothing.
func TestStalledBeforeCreate(t *testing.T) {
	t.Parallel()
	for name, another := range map[string]bool{"alone": false, "another took over": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			first := c.bridge()
			id := c.spawn(first, "req")
			recorded, stalled := false, false
			first.before = func(call string) {
				switch {
				case strings.Contains(call, `step="creating"`):
					recorded = true
				case recorded && !stalled:
					stalled = true
					c.clock.Advance(contract.ClaimLease)
					if another {
						second := c.bridge()
						c.pokes(second, id, 1)
						c.clock.Advance(10 * time.Minute)
						c.pokes(second, id, 1)
					}
				}
			}
			s := c.pokes(first, id, 2)
			if !stalled || s.State != contract.StateInfraError || c.world.creates[id] != 0 {
				t.Fatalf("%s %q, %d creates", s.State, s.Reason, c.world.creates[id])
			}
			c.noOrphan(id)
		})
	}
}

// Pane can report that it never started the agent. Such a run ends instead of
// waiting for a tab.
func TestAgentNeverStarted(t *testing.T) {
	t.Parallel()
	for name, lost := range map[string]bool{"answered": false, "answer lost": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			c.world.setup, c.world.noJoin = true, lost
			p := c.bridge()
			id := c.spawn(p, "req")
			c.pokes(p, id, 1)
			c.world.set(func() {
				pane := c.world.panes["pane-1"]
				pane.pending, pane.agentFailed = false, true
			})
			c.cancel(id)
			if got := c.drive(p, id, ended).State; got != contract.StateCanceled {
				t.Fatalf("state = %s", got)
			}
			c.noOrphan(id)
		})
	}
}

// No Pane is created once spawn is off, also for a reservation that was ready.
func TestTurnedOffWithAReadyReservation(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	p := c.bridge()
	id := c.spawn(p, "req")
	c.tick()
	c.policy.Spawn.Enabled = false
	c.restart()
	s := c.pokes(p, id, 2)
	if s.State != contract.StateInfraError || !strings.Contains(s.Reason, "turned off") || c.world.creates[id] != 0 {
		t.Fatalf("%s %q, %d creates", s.State, s.Reason, c.world.creates[id])
	}
	c.noOrphan(id)
}

// A create may take the two minutes Pane gives it. The watcher renews its claim
// all along, a cancel releases nothing before the Pane is known, and the Pane
// then gets no task.
func TestLongCreate(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	id := c.spawn(c.bridge(), "req")
	c.tick()
	creating, release := make(chan struct{}), make(chan struct{})
	c.world.onCreate = func() {
		close(creating)
		<-release
	}
	p := c.bridge()
	ctx, cancel := context.WithCancel(c.ctx)
	p.Start(ctx)
	defer p.Wait()
	defer cancel()
	select {
	case <-creating:
	case <-c.ctx.Done():
		t.Fatal("no create")
	}
	beats := int(2 * time.Minute / contract.HeartbeatEvery)
	for i := range beats {
		if err := c.clock.AwaitWaiters(c.ctx, 1); err != nil {
			t.Fatal(err)
		}
		c.clock.Advance(contract.HeartbeatEvery)
		if i == beats/2 {
			c.cancel(id)
			c.tick()
		}
	}
	if err := c.clock.AwaitWaiters(c.ctx, 1); err != nil {
		t.Fatal(err)
	}
	c.tick()
	_, err := c.client(leadSession).Claim(c.ctx, id, contract.ClaimRequest{Holder: "ab"})
	o, _ := c.sched.Observe(c.ctx, "child-1")
	s := c.status(id)
	close(release)
	if contract.CodeOf(err) != contract.CodeClaimRefused {
		t.Fatalf("another bridge took over: %v", err)
	}
	if s.State != contract.StateCanceling || o.State != hub.ChildRunning {
		t.Fatalf("during the create: %s, reservation %v", s.State, o.State)
	}
	for !c.status(id).State.Terminal() {
		if err := c.clock.AwaitWaiters(c.ctx, 1); err != nil {
			t.Fatalf("stuck: %+v\n%s", c.status(id), c.logs)
		}
		c.tick()
		c.clock.Advance(2 * time.Second)
	}
	if got := c.status(id).State; got != contract.StateCanceled || c.sent() != 0 {
		t.Fatalf("%s, %d tasks", got, c.sent())
	}
	c.noOrphan(id)
}

// Setup that outlasts Pane's default create timeout answers with the Pane and no
// tab. The Pane is in the Session, and gets the task once the tab is there.
func TestSlowSetup(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	c.world.setup = true
	p := c.bridge()
	p.before = func(call string) {
		if strings.Contains(call, "--timeout") && strings.Contains(call, "panes create") {
			t.Errorf("the create was given a timeout: %s", call)
		}
	}
	id := c.spawn(p, "req")
	if s := c.pokes(p, id, 5); s.State != contract.StateRunning || s.Spawn.Step != contract.StepCreated || c.sent() != 0 {
		t.Fatalf("while setting up: %s step %q, %d tasks", s.State, s.Spawn.Step, c.sent())
	}
	c.world.finishSetup()
	c.drive(p, id, atStep(contract.StepSent))
	c.pokes(p, id, 3)
	if c.sent() != 1 || c.world.creates[id] != 1 {
		t.Fatalf("%d tasks, %d creates", c.sent(), c.world.creates[id])
	}
}

// Only the agent the run started is closed, and a paused tab has not ended.
func TestTabsThatStay(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		set    func(*panelState)
		cancel bool
		state  contract.State
		reason string
	}{
		"another agent": {func(p *panelState) { p.agent = "claude" }, true, contract.StateCanceling, "another agent"},
		"paused":        {func(p *panelState) { p.exited, p.paused = true, true }, false, contract.StateRunning, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			p := c.bridge()
			id := c.spawn(p, "req")
			c.drive(p, id, atStep(contract.StepSent))
			c.world.set(func() { tc.set(c.world.panes["pane-1"].panels["panel-1"]) })
			if tc.cancel {
				c.cancel(id)
			}
			s := c.pokes(p, id, 5)
			if s.State != tc.state || !strings.Contains(s.Reason, tc.reason) || c.world.panes["pane-1"].panels["panel-1"] == nil {
				t.Fatalf("%s %q", s.State, s.Reason)
			}
		})
	}
}

// The hub itself lets nothing start for a canceled run or a lost reservation.
func TestHubRefusesToStart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		created bool // the Pane is recorded before the run is stopped
		stop    func(c *cluster, id string)
		step    contract.Step
	}{
		"create canceled": {false, func(c *cluster, id string) { c.cancel(id) }, contract.StepCreating},
		"send canceled":   {true, func(c *cluster, id string) { c.cancel(id) }, contract.StepSending},
		"send lost":       {true, func(c *cluster, _ string) { c.sched.Exit("child-1", "drained") }, contract.StepSending},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			id := c.spawn(c.bridge(), "req")
			c.tick()
			client := c.client(leadSession)
			update := func(u contract.UpdateRequest) error {
				u.Holder = "ab"
				_, err := client.Update(c.ctx, id, u)
				return err
			}
			if _, err := client.Claim(c.ctx, id, contract.ClaimRequest{Holder: "ab"}); err != nil {
				t.Fatal(err)
			}
			if tc.created {
				if err := update(contract.UpdateRequest{Step: contract.StepCreating}); err != nil {
					t.Fatal(err)
				}
				if err := update(contract.UpdateRequest{Step: contract.StepCreated, PaneID: "p", PanelID: "t"}); err != nil {
					t.Fatal(err)
				}
			} else {
				// Canceling a claimed run would end it on the next pass.
				c.sched.FailNext(fakes.MethodObserve, errors.New("unused"))
			}
			tc.stop(c, id)
			if tc.created {
				c.tick()
			}
			if err := update(contract.UpdateRequest{Step: tc.step}); contract.CodeOf(err) != contract.CodeClaimRefused {
				t.Fatalf("%s was accepted: %v", tc.step, err)
			}
		})
	}
}

// A node that cannot be given back does not keep the run's job from being
// stopped.
func TestStopWithoutNodeControl(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	p := c.bridge()
	id := c.spawn(p, "req")
	c.drive(p, id, atStep(contract.StepSent))
	c.sched.LoseAllocation("child-1", "lost")
	c.tick() // the node is excluded
	c.noNodes = true
	c.restart()
	if err := c.store.ReleaseSpawn(c.ctx, id, c.clock.Now()); err != nil {
		t.Fatal(err)
	}
	c.sched.FailNext(fakes.MethodStop, errors.New("stop-was-called"))
	c.tick()
	if !strings.Contains(c.logs.String(), "stop-was-called") {
		t.Fatalf("the job was not stopped:\n%s", c.logs)
	}
}

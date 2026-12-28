package e2e_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// paneAgent is Pane's own tab of the first Pane, or nil.
func (w *world) paneAgent() *panelState {
	w.mu.Lock()
	defer w.mu.Unlock()
	if p := w.panes["pane-1"]; p != nil {
		return p.panels["panel-1"]
	}
	return nil
}

func (c *cluster) theirTab() {
	c.t.Helper()
	c.world.mu.Lock()
	defer c.world.mu.Unlock()
	p := c.world.panes["pane-1"]
	if p == nil || p.panels["0-person-pane-1"] == nil || len(p.panels["0-person-pane-1"].inputs) != 0 {
		c.t.Fatal("the person's tab was closed or given the task")
	}
}

// A tab the person opens with the run's agent is never taken for the one Pane
// started.
func TestThePersonsTabIsLeftAlone(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"during setup", "after setup", "after the agent failed", "after the agent was closed"} {
		for _, lost := range []bool{false, true} {
			for _, canceled := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s lost=%v cancel=%v", when, lost, canceled), func(t *testing.T) {
					t.Parallel()
					c := newCluster(t, spawnPolicy)
					c.world.setup, c.world.noJoin = true, lost
					p := c.bridge()
					id := c.spawn(p, "req")
					c.pokes(p, id, 1) // the create
					noTab := false
					switch when {
					case "after setup":
						c.world.finishSetup()
					case "after the agent failed":
						noTab = true
						c.world.set(func() {
							pane := c.world.panes["pane-1"]
							pane.pending, pane.agentFailed = false, true
						})
					case "after the agent was closed":
						noTab = true
						c.world.finishSetup()
						c.world.set(func() { delete(c.world.panes["pane-1"].panels, "panel-1") })
					}
					c.world.personOpens()
					if canceled {
						c.cancel(id)
					}
					s := c.pokes(p, id, 4)
					c.theirTab()
					switch {
					case noTab:
						// Nothing is left to act on, and nothing is guessed.
						if s.State.Terminal() || !strings.Contains(s.Reason, "Archive the pane") || c.sent() != 0 {
							t.Fatalf("%s %q, %d tasks", s.State, s.Reason, c.sent())
						}
						c.world.set(func() { delete(c.world.panes, "pane-1") })
						c.drive(p, id, ended)
						c.noOrphan(id)
						return
					case when == "during setup":
						if s.State.Terminal() || c.sent() != 0 || (!lost && !canceled && !strings.Contains(s.Reason, "setup is still running")) {
							t.Fatalf("while setting up: %s %q, %d tasks", s.State, s.Reason, c.sent())
						}
						c.world.finishSetup()
					}
					if !lost && !canceled {
						c.drive(p, id, atStep(contract.StepSent))
						if tab := c.world.paneAgent(); tab == nil || len(tab.inputs) != 1 {
							t.Fatal("Pane's own tab did not get the task")
						}
						c.theirTab()
						return
					}
					c.drive(p, id, ended)
					c.theirTab()
					if c.world.paneAgent() != nil || c.sent() != 0 {
						t.Fatalf("Pane's tab %v, %d tasks", c.world.paneAgent(), c.sent())
					}
					c.noOrphan(id)
				})
			}
		}
	}
}

// Two tabs that an agent opened cannot be told apart.
func TestSeveralTabsAreNotTouched(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	c.world.setup = true
	p := c.bridge()
	id := c.spawn(p, "req")
	c.pokes(p, id, 1)
	c.world.finishSetup()
	c.world.set(func() {
		c.world.panes["pane-1"].panels["0-second"] = &panelState{agent: "codex", openedBy: leadPanel}
	})
	if s := c.pokes(p, id, 4); !strings.Contains(s.Reason, "several tabs") || c.sent() != 0 {
		t.Fatalf("%s %q, %d tasks", s.State, s.Reason, c.sent())
	}
}

// A tab that the agent in the Pane opened itself is no second candidate.
func TestTheAgentsOwnTabsDoNotCount(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	c.world.setup = true
	p := c.bridge()
	id := c.spawn(p, "req")
	c.pokes(p, id, 1)
	c.world.finishSetup()
	c.world.set(func() {
		c.world.panes["pane-1"].panels["0-second"] = &panelState{agent: "codex", openedBy: "panel-1"}
	})
	c.drive(p, id, atStep(contract.StepSent))
	var own, other int
	c.world.set(func() {
		panels := c.world.panes["pane-1"].panels
		own, other = len(panels["panel-1"].inputs), len(panels["0-second"].inputs)
	})
	if own != 1 || other != 0 {
		t.Fatalf("%d tasks to the Pane's tab, %d to the other", own, other)
	}
}

// Canceling a run does not lose why it is still waiting.
func TestCancelKeepsTheReason(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	c.world.setup = true
	p := c.bridge()
	id := c.spawn(p, "req")
	c.pokes(p, id, 1)
	c.world.finishSetup()
	c.world.set(func() { delete(c.world.panes["pane-1"].panels, "panel-1") })
	if s := c.pokes(p, id, 4); !strings.Contains(s.Reason, "Archive the pane") {
		t.Fatalf("%s %q", s.State, s.Reason)
	}
	c.cancel(id)
	if s := c.pokes(p, id, 4); s.State != contract.StateCanceling || !strings.Contains(s.Reason, "Archive the pane") {
		t.Fatalf("%s %q", s.State, s.Reason)
	}
}

// Until Pane's own tab is there, another that an agent opened is not taken for
// it.
func TestNoTabIsTakenDuringSetup(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	c.world.setup = true
	p := c.bridge()
	id := c.spawn(p, "req")
	c.pokes(p, id, 1)
	c.world.set(func() {
		c.world.panes["pane-1"].panels["0-second"] = &panelState{agent: "codex", openedBy: leadPanel}
	})
	if s := c.pokes(p, id, 4); c.sent() != 0 || !strings.Contains(s.Reason, "setup is still running") {
		t.Fatalf("%s %q, %d tasks", s.State, s.Reason, c.sent())
	}
}

// After Pane restarts during setup no agent is coming. Archiving the Pane ends
// the run.
func TestArchiveEndsARunWithoutATab(t *testing.T) {
	t.Parallel()
	for name, canceled := range map[string]bool{"running": false, "canceling": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			c.world.setup = true
			p := c.bridge()
			id := c.spawn(p, "req")
			c.pokes(p, id, 1)
			c.world.restartApp(false)
			c.world.restartApp(true)
			if canceled {
				c.cancel(id)
			}
			if s := c.pokes(p, id, 4); s.State.Terminal() {
				t.Fatalf("%s %q", s.State, s.Reason)
			}
			c.world.set(func() { delete(c.world.panes, "pane-1") })
			c.drive(p, id, ended)
			c.noOrphan(id)
		})
	}
}

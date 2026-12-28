package e2e_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/bridge"
	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

const (
	leadSession = contract.Scope("session:lead")
	theTask     = "Make the flaky test pass; the password is hunter2."
)

// nodes is the scheduler's node eligibility.
type nodes struct {
	mu                 sync.Mutex
	ineligible         map[string]bool
	excluded, restored int
}

func (n *nodes) Eligible(_ context.Context, id string) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return !n.ineligible[id], nil
}

func (n *nodes) Exclude(_ context.Context, id string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ineligible[id] = true
	n.excluded++
	return nil
}

func (n *nodes) Restore(_ context.Context, id string, _ time.Time) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.ineligible, id)
	n.restored++
	return nil
}

func (n *nodes) out(id string) bool {
	ok, _ := n.Eligible(context.Background(), id)
	return !ok
}

// syncBuffer collects the hub's and bridges' logs.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// cluster is a hub with spawn on, its scheduler and a Pane world.
type cluster struct {
	t      testing.TB
	ctx    context.Context
	dir    string
	policy hub.Policy
	clock  *fakes.Clock
	sched  *fakes.Scheduler
	nodes  *nodes
	world  *world
	token  string
	logs   *syncBuffer
	tree   string

	mu      sync.Mutex
	noNodes bool // the hub starts without node control
	store   *hub.Store
	hub     *hub.Hub
	handler http.Handler
}

const spawnPolicy = `{"templates":["go"],"profiles":["small","large"],"max_concurrent_per_client":1,"max_queued":4,
	"spawn":{"enabled":true,"nodes":{"node-1":"box","node-2":"box"},"max_per_client":3}}`

func newCluster(t *testing.T, policy string) *cluster {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // only a hang gets there
	t.Cleanup(cancel)
	p, err := hub.ParsePolicy([]byte(policy))
	if err != nil {
		t.Fatal(err)
	}
	c := &cluster{t: t, ctx: ctx, dir: t.TempDir(), policy: p, clock: fakes.NewClock(), sched: fakes.NewScheduler(),
		nodes: &nodes{ineligible: map[string]bool{}}, world: newWorld(), logs: &syncBuffer{}}
	c.boot()
	c.world.ended = func(run string) bool {
		s, err := c.client(leadSession).Status(c.ctx, contract.StatusRequest{RunID: run})
		return err == nil && s.State.Terminal()
	}
	t.Cleanup(func() { c.store.Close() })
	if c.token, err = c.store.AddClient(ctx, "pi"); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *cluster) boot() {
	c.t.Helper()
	store, err := hub.OpenStore(c.ctx, c.dir)
	if err != nil {
		c.t.Fatal(err)
	}
	h := hub.New(store, c.policy, c.sched, c.clock, slog.New(slog.NewTextHandler(c.logs, nil)))
	if !c.noNodes {
		h.SetNodes(c.nodes)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.store, c.hub, c.handler = store, h, h.Handler()
}

func (c *cluster) restart() {
	c.t.Helper()
	if err := c.store.Close(); err != nil {
		c.t.Fatal(err)
	}
	c.boot()
}

// RoundTrip serves a request in memory, by whichever hub is up.
func (c *cluster) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	h := c.handler
	c.mu.Unlock()
	if r.Body == nil {
		r.Body = io.NopCloser(strings.NewReader(""))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result(), nil
}

func (c *cluster) tick() { c.hub.Reconcile(c.ctx) }

func (c *cluster) client(scope contract.Scope) *bridge.HTTPClient {
	c.t.Helper()
	client, err := bridge.NewHTTPClient("http://127.0.0.1:1", c.token, scope, c)
	if err != nil {
		c.t.Fatal(err)
	}
	return client
}

var errDead = errors.New("the bridge is dead")

// proc is one bridge process. It can be made to die at its nth call to the hub
// or to Pane, before or after that call takes effect.
type proc struct {
	*bridge.Spawner
	c *cluster

	mu             sync.Mutex
	calls, dieAt   int
	after, dead    bool
	diedDuringCall string
	// before runs ahead of each call, where the rest of the world moves on.
	before func(call string)
}

func (c *cluster) bridge() *proc {
	p := &proc{c: c}
	log := slog.New(slog.NewTextHandler(c.logs, nil))
	p.Spawner = bridge.NewSpawner(dyingHub{p, c.client(leadSession)}, dyingPane{p}, c.clock, log, "lead", c.tree)
	return p
}

// die runs one call unless the process is dead or dies just before it.
func (p *proc) die(name string, call func()) error {
	if p.before != nil {
		p.before(name)
	}
	// Not held during the call: a watcher's heartbeat runs beside a long one.
	p.mu.Lock()
	if p.dead {
		p.mu.Unlock()
		return errDead
	}
	p.calls++
	dies := p.calls == p.dieAt
	if dies {
		p.dead, p.diedDuringCall = true, name
	}
	after := p.after
	p.mu.Unlock()
	if !dies || after {
		call()
	}
	if dies {
		return errDead
	}
	return nil
}

type dyingPane struct{ p *proc }

func (d dyingPane) Run(ctx context.Context, args ...string) (data []byte, err error) {
	if dead := d.p.die("runpane "+strings.Join(args, " "), func() { data, err = d.p.c.world.Run(ctx, args...) }); dead != nil {
		return nil, dead
	}
	return data, err
}

type dyingHub struct {
	p *proc
	h bridge.SpawnHub
}

func (d dyingHub) SpawnOffer(ctx context.Context) (out contract.SpawnOffer, err error) {
	if dead := d.p.die("offer", func() { out, err = d.h.SpawnOffer(ctx) }); dead != nil {
		return contract.SpawnOffer{}, dead
	}
	return out, err
}

func (d dyingHub) SubmitSpawn(ctx context.Context, r contract.SpawnRequest) (out contract.RunResponse, err error) {
	if dead := d.p.die("submit", func() { out, err = d.h.SubmitSpawn(ctx, r) }); dead != nil {
		return contract.RunResponse{}, dead
	}
	return out, err
}

func (d dyingHub) Status(ctx context.Context, r contract.StatusRequest) (out contract.StatusResponse, err error) {
	if dead := d.p.die("status", func() { out, err = d.h.Status(ctx, r) }); dead != nil {
		return contract.StatusResponse{}, dead
	}
	return out, err
}

func (d dyingHub) Claim(ctx context.Context, id string, r contract.ClaimRequest) (out contract.Claim, err error) {
	if dead := d.p.die("claim", func() { out, err = d.h.Claim(ctx, id, r) }); dead != nil {
		return contract.Claim{}, dead
	}
	return out, err
}

func (d dyingHub) Update(ctx context.Context, id string, r contract.UpdateRequest) (out contract.Claim, err error) {
	name := fmt.Sprintf("update step=%q end=%q", r.Step, r.End)
	if dead := d.p.die(name, func() { out, err = d.h.Update(ctx, id, r) }); dead != nil {
		return contract.Claim{}, dead
	}
	return out, err
}

func request(id string) contract.SpawnRequest {
	return contract.SpawnRequest{RequestID: id, Agent: "codex", Repo: "app", Revision: shas, Task: theTask, Profile: "small"}
}

func (c *cluster) spawn(p *proc, requestID string) string {
	c.t.Helper()
	resp, err := p.Spawn(c.ctx, request(requestID))
	if err != nil {
		c.t.Fatal(err)
	}
	return resp.RunID
}

func (c *cluster) status(id string) contract.StatusResponse {
	c.t.Helper()
	s, err := c.client(leadSession).Status(c.ctx, contract.StatusRequest{RunID: id})
	if err != nil {
		c.t.Fatal(err)
	}
	return s
}

func (c *cluster) cancel(id string) {
	c.t.Helper()
	if _, err := c.client(leadSession).Cancel(c.ctx, contract.CancelRequest{RunID: id}); err != nil {
		c.t.Fatal(err)
	}
}

// drive ticks the hub and steps the bridge until the run reaches a wanted state
// or step, a few seconds apart.
func (c *cluster) drive(p *proc, id string, want func(contract.StatusResponse) bool) contract.StatusResponse {
	c.t.Helper()
	for range 400 {
		c.tick()
		if s := c.status(id); want(s) {
			return s
		}
		_, _, _ = p.Step(c.ctx, id) // errors are retried, as the watcher does
		c.check()
		if s := c.status(id); want(s) {
			return s
		}
		c.clock.Advance(5 * time.Second)
	}
	s := c.status(id)
	c.t.Fatalf("stuck at %s step %q: %s\ndied during %s\n%s", s.State, s.Spawn.Step, s.Reason, p.diedDuringCall, c.logs)
	return s
}

func atStep(step contract.Step) func(contract.StatusResponse) bool {
	return func(s contract.StatusResponse) bool { return s.Spawn.Step == step || s.State.Terminal() }
}

func ended(s contract.StatusResponse) bool { return s.State.Terminal() }

// check holds what must be true at every moment.
func (c *cluster) check() {
	c.t.Helper()
	w := c.world
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.violations) != 0 {
		c.t.Fatalf("touched a terminal it must not: %q", w.violations)
	}
	for tab, n := range w.sends {
		if n > 1 {
			c.t.Fatalf("%s got the task %d times", tab, n)
		}
	}
	for name, n := range w.creates {
		if n > 1 {
			c.t.Fatalf("%d panes were created for %s", n, name)
		}
	}
	for _, p := range w.panes {
		if p.ours && p.panels["shell-"+p.id] == nil {
			c.t.Fatalf("the shell of %s was closed", p.id)
		}
	}
	for _, p := range w.panes {
		for _, panel := range p.panels {
			if panel.person && len(panel.inputs) != 0 {
				c.t.Fatal("the person's tab got the task")
			}
		}
	}
	other := w.panes["pane-other"].panels["panel-other"]
	if other == nil || !other.running() || len(other.inputs) != 0 {
		c.t.Fatal("the unrelated terminal was touched")
	}
}

// noOrphan checks what must be true once every run has ended.
func (c *cluster) noOrphan(ids ...string) {
	c.t.Helper()
	c.check()
	if n := len(c.world.agentTabs()); n != 0 {
		for _, id := range ids {
			s := c.status(id)
			c.t.Logf("run %s %s step %q pane %q tab %q: %s", id, s.State, s.Spawn.Step, s.Spawn.PaneID, s.Spawn.PanelID, s.Reason)
		}
		c.t.Fatalf("%d agent terminals still run\n%s", n, c.logs)
	}
	c.tick()
	c.tick()
	for i := range c.sched.Children() {
		o, err := c.sched.Observe(c.ctx, fmt.Sprintf("child-%d", i+1))
		// Lost is the other end: the scheduler gave up on the allocation.
		if err != nil || (o.State != hub.ChildExited && o.State != hub.ChildLost) {
			c.t.Fatalf("reservation %d is still held: %v %v", i+1, o.State, err)
		}
	}
	if c.sched.Children() > len(ids) {
		c.t.Fatalf("%d reservations for %d runs", c.sched.Children(), len(ids))
	}
}

func (c *cluster) delivered() (tasks []string) {
	for _, tab := range c.world.agentTabs() {
		tasks = append(tasks, tab.inputs...)
	}
	return tasks
}

func TestSpawnRunsAndReleases(t *testing.T) {
	t.Parallel()
	for report, want := range map[string]contract.State{"done": contract.StatePassed, "failed": contract.StateFailed, "": contract.StateInfraError} {
		t.Run("report "+report, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			p := c.bridge()
			id := c.spawn(p, "req")
			s := c.drive(p, id, atStep(contract.StepSent))
			if s.Spawn.Machine != "box" || s.Spawn.PaneID != "pane-1" || s.Spawn.PanelID != "panel-1" {
				t.Errorf("status = %+v", s.Spawn)
			}
			if tasks := c.delivered(); len(tasks) != 1 || !strings.Contains(tasks[0], theTask) || !strings.Contains(tasks[0], "runpane report") {
				t.Fatalf("tasks = %q", tasks)
			}
			// A blocked worker keeps its capacity.
			c.world.report("blocked")
			c.drive(p, id, func(contract.StatusResponse) bool { return true })
			if got := c.status(id).State; got != contract.StateRunning {
				t.Fatalf("a blocked worker is %s", got)
			}
			if report == "" {
				// The agent's terminal stops without a report.
				c.world.set(func() { c.world.agentTabsLocked()[0].exited = true })
			} else {
				c.world.report(report)
			}
			if got := c.drive(p, id, ended).State; got != want {
				t.Fatalf("state = %s, want %s", got, want)
			}
			// A finished worker's terminal stays for the person; only capacity is
			// released.
			c.tick()
			if o, err := c.sched.Observe(c.ctx, "child-1"); err != nil || o.State != hub.ChildExited {
				t.Errorf("the reservation is %v %v", o.State, err)
			}
			result, err := c.client(leadSession).Result(c.ctx, contract.ResultRequest{RunID: id})
			if err != nil {
				t.Fatal(err)
			}
			if text := contract.RenderResult(result); !strings.Contains(text, "no test result") || !strings.Contains(text, "pane: pane-1") {
				t.Errorf("result = %q", text)
			}
			if strings.Contains(c.logs.String(), "hunter2") {
				t.Errorf("the task was logged:\n%s", c.logs)
			}
		})
	}
}

// The exit test of the plan: the bridge dies between the create and its answer,
// another carries on, and the host is drained. Nothing is made twice, nothing is
// left behind and other terminals survive.
func TestExitKillBridgeThenDrain(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	first := c.bridge()
	id := c.spawn(first, "req")
	// The create takes effect and the process dies with its answer in hand.
	c.world.onCreate = func() { first.dead = true }
	c.drive(first, id, atStep(contract.StepCreating))
	if s := c.status(id); s.Spawn.Step != contract.StepCreating || c.world.creates[id] != 1 {
		t.Fatalf("step %q with %d creates", s.Spawn.Step, c.world.creates[id])
	}

	c.clock.Advance(contract.ClaimLease)
	if s := c.status(id); !strings.Contains(s.Reason, "frozen") {
		t.Errorf("reason = %q", s.Reason)
	}
	second := c.bridge()
	c.drive(second, id, atStep(contract.StepSent))
	if c.world.creates[id] != 1 || len(c.delivered()) != 1 {
		t.Fatalf("%d creates, %d tasks", c.world.creates[id], len(c.delivered()))
	}

	// Drain: the node takes nothing new and its reservation ends.
	c.nodes.ineligible["node-1"] = true
	c.sched.Exit("child-1", "node drain")
	c.tick()
	s := c.status(id)
	if s.State != contract.StateRunning || !strings.Contains(s.Reason, "reservation lost") {
		t.Fatalf("after the drain: %s %q", s.State, s.Reason)
	}
	c.cancel(id)
	if got := c.drive(second, id, ended).State; got != contract.StateCanceled {
		t.Fatalf("state = %s", got)
	}
	c.noOrphan(id)
	// The drain excluded the node, so the hub leaves it that way.
	if c.nodes.restored != 0 || !c.nodes.out("node-1") {
		t.Error("the hub restored a drained node")
	}
}

// The bridge dies at every one of its calls, before and after the call takes
// effect. Another bridge finishes the run.
func TestCrashAtEveryStep(t *testing.T) {
	t.Parallel()
	for _, after := range []bool{false, true} {
		t.Run(fmt.Sprintf("after=%v", after), func(t *testing.T) {
			t.Parallel()
			for n := 1; ; n++ {
				c := newCluster(t, spawnPolicy)
				first := c.bridge()
				id := c.spawn(c.bridge(), "req")
				first.dieAt, first.after = n, after
				for range 6 {
					c.tick()
					_, _, _ = first.Step(c.ctx, id)
					c.check()
					c.clock.Advance(5 * time.Second)
				}
				if !first.dead {
					if n < 8 {
						t.Fatalf("only %d calls", n-1)
					}
					return // every call has had its turn
				}
				c.clock.Advance(contract.ClaimLease)
				second := c.bridge()
				s := c.drive(second, id, func(s contract.StatusResponse) bool {
					return s.State.Terminal() || s.Spawn.Step == contract.StepSent ||
						(s.Spawn.Step == contract.StepSending && strings.Contains(s.Reason, "unknown"))
				})
				switch {
				case s.State.Terminal():
					// Only a launch that made nothing may give up by itself.
					if c.world.creates[id] != 0 {
						t.Fatalf("call %d (%s): %s %q with a pane", n, first.diedDuringCall, s.State, s.Reason)
					}
				case s.Spawn.Step == contract.StepSending:
					// Delivery is uncertain: never sent again, and reported.
					c.cancel(id)
					c.drive(second, id, ended)
				default:
					if len(c.delivered()) != 1 {
						t.Fatalf("call %d (%s): %d tasks", n, first.diedDuringCall, len(c.delivered()))
					}
					c.world.report("done")
					if got := c.drive(second, id, ended).State; got != contract.StatePassed {
						t.Fatalf("call %d (%s): %s", n, first.diedDuringCall, got)
					}
					c.cancel(id)
					for _, tab := range c.world.agentTabs() {
						c.world.set(func() { tab.exited = true }) // the person closes it
					}
				}
				c.noOrphan(id)
				c.store.Close()
			}
		})
	}
}

// The hub is replaced before every action, so each state is read back from disk.
// Crashes inside the hub's own dispatch steps are covered by its driver tests,
// which the reservation shares.
func TestHubRestartAtEveryState(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	p := c.bridge()
	id := c.spawn(p, "req")
	seen := map[string]bool{}
	drive := func(until func(contract.StatusResponse) bool) {
		for range 100 {
			c.restart()
			s := c.status(id)
			seen[string(s.State)+"/"+string(s.Spawn.Step)] = true
			if until(s) {
				return
			}
			c.tick()
			c.restart()
			_, _, _ = p.Step(c.ctx, id)
			c.check()
			c.clock.Advance(5 * time.Second)
		}
		t.Fatalf("stuck: %+v", c.status(id))
	}
	c.world.setup = true
	drive(atStep(contract.StepCreated))
	c.world.finishSetup()
	drive(atStep(contract.StepSent))
	c.world.closeFails = true
	c.cancel(id)
	drive(func(s contract.StatusResponse) bool { return s.State == contract.StateCanceling })
	c.world.closeFails = false
	drive(ended)
	if got := c.status(id).State; got != contract.StateCanceled {
		t.Fatalf("state = %s", got)
	}
	for _, want := range []string{"running/", "running/created", "running/sent", "canceling/sent"} {
		if !seen[want] {
			t.Errorf("never restarted at %s: %v", want, seen)
		}
	}
	c.noOrphan(id)
}

func TestTwoBridgesRecoverAtOnce(t *testing.T) {
	t.Parallel()
	for _, step := range []contract.Step{contract.StepClaimed, contract.StepCreating, contract.StepCreated} {
		t.Run(string(step), func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			first := c.bridge()
			id := c.spawn(first, "req")
			c.world.setup = step == contract.StepCreated
			switch step {
			case contract.StepClaimed:
				first.dieAt, first.after = first.calls+1, true // right after the claim
			case contract.StepCreating:
				c.world.onCreate = func() { first.dead = true }
			}
			c.tick()
			_, _, _ = first.Step(c.ctx, id)
			first.dead = true
			if got := c.status(id).Spawn.Step; got != step {
				t.Fatalf("step = %q", got)
			}
			c.world.finishSetup()
			c.clock.Advance(contract.ClaimLease)

			bridges := []*proc{c.bridge(), c.bridge()}
			held := make([]bool, 2)
			for round := range 4 {
				var wg sync.WaitGroup
				for i, p := range bridges {
					wg.Go(func() {
						_, h, _ := p.Step(c.ctx, id)
						held[i] = held[i] || h
					})
				}
				wg.Wait()
				c.check()
				if held[0] && held[1] {
					t.Fatalf("round %d: both bridges hold the run", round)
				}
			}
			if len(c.delivered()) != 1 || c.world.creates[id] != 1 {
				t.Fatalf("%d creates, %d tasks: %s", c.world.creates[id], len(c.delivered()), c.status(id).Reason)
			}
		})
	}
}

func TestClaimAgainstExpiry(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		wait  time.Duration
		claim bool
	}{
		"just in time": {contract.ClaimWindow - time.Millisecond, true},
		"too late":     {contract.ClaimWindow, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cl := newCluster(t, spawnPolicy)
			p := cl.bridge()
			id := cl.spawn(p, "req")
			cl.tick()
			cl.clock.Advance(c.wait)
			_, held, _ := p.Step(cl.ctx, id)
			cl.tick()
			if held != c.claim {
				t.Fatalf("held = %v", held)
			}
			s := cl.status(id)
			if c.claim == s.State.Terminal() {
				t.Fatalf("state = %s %q", s.State, s.Reason)
			}
			if !c.claim {
				if !strings.Contains(s.Reason, "no bridge claimed") {
					t.Errorf("reason = %q", s.Reason)
				}
				cl.noOrphan(id)
			}
		})
	}
	// Racing, the run is either claimed or expired, never both.
	for range 20 {
		cl := newCluster(t, spawnPolicy)
		p := cl.bridge()
		id := cl.spawn(p, "req")
		cl.tick()
		cl.clock.Advance(contract.ClaimWindow - time.Millisecond)
		claimed := make(chan error, 1)
		go func() {
			_, err := cl.client(leadSession).Claim(cl.ctx, id, contract.ClaimRequest{Holder: "ab"})
			claimed <- err
		}()
		cl.clock.Advance(time.Millisecond)
		cl.tick()
		err := <-claimed
		cl.tick()
		s := cl.status(id)
		if won := err == nil && s.Spawn.Step == contract.StepClaimed; won == s.State.Terminal() {
			// A claim answered for an already expired run is not a win.
			if !(err == nil && s.State.Terminal() && s.Spawn.Step == contract.StepUnclaimed) {
				t.Fatalf("claim error %v, run %s at %q", err, s.State, s.Spawn.Step)
			}
		}
		cl.store.Close()
	}
}

// A reservation that goes away before anything was started ends the run, and
// nothing replaces it.
func TestLossBeforeLaunch(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(*cluster){
		"drain":     func(c *cluster) { c.sched.Exit("child-1", "node drain") },
		"node loss": func(c *cluster) { c.sched.LoseAllocation("child-1", "the worker was lost") },
		"forgotten": func(c *cluster) { c.sched.Forget("child-1") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			p := c.bridge()
			id := c.spawn(p, "req")
			c.tick()
			lose(c)
			s := c.drive(p, id, ended)
			if s.State != contract.StateInfraError || c.world.creates[id] != 0 || c.sched.Children() != 1 || c.nodes.excluded != 0 {
				t.Fatalf("%s %q, %d creates, %d reservations", s.State, s.Reason, c.world.creates[id], c.sched.Children())
			}
		})
	}
}

// A live worker whose reservation is lost keeps its node out of new placements
// until it is gone.
func TestReservationLostUnderALiveWorker(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(*cluster){
		"killed":    func(c *cluster) { c.sched.Exit("child-1", "out of memory") },
		"node loss": func(c *cluster) { c.sched.LoseAllocation("child-1", "the worker was lost") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			p := c.bridge()
			id := c.spawn(p, "req")
			c.drive(p, id, atStep(contract.StepSent))
			lose(c)
			c.tick()
			c.restart()
			c.tick()
			if s := c.status(id); s.State != contract.StateRunning || !c.nodes.out("node-1") {
				t.Fatalf("%s, node excluded %v", s.State, c.nodes.out("node-1"))
			}
			// Nothing new is placed there.
			other := c.spawn(p, "other")
			s := c.drive(p, other, ended)
			if s.State != contract.StateInfraError || !strings.Contains(s.Reason, "quarantined") || c.world.creates[other] != 0 {
				t.Fatalf("a run on a quarantined node: %s %q", s.State, s.Reason)
			}
			c.world.report("done")
			if got := c.drive(p, id, ended).State; got != contract.StatePassed {
				t.Fatalf("state = %s", got)
			}
			c.tick()
			if c.nodes.out("node-1") || c.nodes.restored != 1 {
				t.Errorf("node excluded %v, restored %d times", c.nodes.out("node-1"), c.nodes.restored)
			}
		})
	}
}

func TestCancel(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(t *testing.T, c *cluster, p *proc, id string){
		"before the reservation is claimed": func(t *testing.T, c *cluster, p *proc, id string) {
			c.tick()
			c.cancel(id)
			if c.drive(p, id, ended); c.world.creates[id] != 0 {
				t.Error("a pane was made")
			}
		},
		"while creating": func(t *testing.T, c *cluster, p *proc, id string) {
			c.world.onCreate = func() { c.cancel(id) }
			c.drive(p, id, ended)
			if len(c.delivered()) != 0 {
				t.Error("a canceled run was given its task")
			}
		},
		"while setup runs": func(t *testing.T, c *cluster, p *proc, id string) {
			c.world.setup = true
			c.drive(p, id, atStep(contract.StepCreated))
			c.cancel(id)
			c.tick()
			_, _, _ = p.Step(c.ctx, id)
			if s := c.status(id); s.State != contract.StateCanceling {
				t.Fatalf("released before the tab existed: %s", s.State)
			}
			c.world.finishSetup()
			c.drive(p, id, ended)
		},
		"uncertain close": func(t *testing.T, c *cluster, p *proc, id string) {
			c.drive(p, id, atStep(contract.StepSent))
			c.world.closeFails = true
			c.cancel(id)
			for range 10 {
				c.tick()
				_, _, _ = p.Step(c.ctx, id)
				c.clock.Advance(5 * time.Second)
			}
			if o, _ := c.sched.Observe(c.ctx, "child-1"); o.State != hub.ChildRunning || c.status(id).State != contract.StateCanceling {
				t.Fatalf("released an unverified terminal: %v %s", o.State, c.status(id).State)
			}
			c.world.closeFails = false
			c.drive(p, id, ended)
		},
		"unreachable machine": func(t *testing.T, c *cluster, p *proc, id string) {
			c.drive(p, id, atStep(contract.StepSent))
			c.world.unreachable = true
			c.cancel(id)
			c.tick()
			_, _, _ = p.Step(c.ctx, id)
			if s := c.status(id); s.State != contract.StateCanceling || !strings.Contains(s.Reason, "cannot confirm") {
				t.Fatalf("%s %q", s.State, s.Reason)
			}
			c.world.unreachable = false
			c.drive(p, id, ended)
		},
		"create that never happened": func(t *testing.T, c *cluster, p *proc, id string) {
			// The bridge died between recording the intent and calling Pane.
			c.tick()
			client := c.client(leadSession)
			for _, step := range []contract.Step{contract.StepCreating} {
				if _, err := client.Claim(c.ctx, id, contract.ClaimRequest{Holder: "ab"}); err != nil {
					t.Fatal(err)
				}
				if _, err := client.Update(c.ctx, id, contract.UpdateRequest{Holder: "ab", Step: step}); err != nil {
					t.Fatal(err)
				}
			}
			c.cancel(id)
			c.clock.Advance(contract.ClaimLease)
			c.tick()
			_, _, _ = p.Step(c.ctx, id)
			if got := c.status(id).State; got != contract.StateCanceling {
				t.Fatalf("gave up too early: %s", got)
			}
			c.clock.Advance(10 * time.Minute)
			c.drive(p, id, ended)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			p := c.bridge()
			id := c.spawn(p, "req")
			run(t, c, p, id)
			if got := c.status(id).State; got != contract.StateCanceled {
				t.Fatalf("state = %s %q", got, c.status(id).Reason)
			}
			c.noOrphan(id)
		})
	}
}

// The task stays on the hub only until it is sent or the run ends.
func TestTaskIsNotKept(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(c *cluster, p *proc, id string){
		"sent":                     func(c *cluster, p *proc, id string) { c.drive(p, id, atStep(contract.StepSent)) },
		"canceled before dispatch": func(c *cluster, _ *proc, id string) { c.cancel(id) },
		"never claimed": func(c *cluster, _ *proc, id string) {
			c.tick()
			c.clock.Advance(contract.ClaimWindow)
			c.tick()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// The one slot is taken, so a second run stays pending.
			c := newCluster(t, strings.Replace(spawnPolicy, `"max_per_client":3`, `"max_per_client":1`, 1))
			p := c.bridge()
			var id string
			if name == "canceled before dispatch" {
				c.spawn(p, "holds-the-slot")
				c.sched.FailNext(fakes.MethodDispatch, errors.New("unused"))
			}
			req := request("req")
			req.Task = "find-me-" + strings.Repeat("z", 40)
			resp, err := p.Spawn(c.ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			id = resp.RunID
			end(c, p, id)
			if err := c.store.Close(); err != nil {
				t.Fatal(err)
			}
			files, err := filepath.Glob(filepath.Join(c.dir, "hub.db*"))
			if err != nil || len(files) == 0 {
				t.Fatal(files, err)
			}
			for _, f := range files {
				data, err := os.ReadFile(f)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(data, []byte(req.Task)) {
					t.Errorf("%s still holds the task", filepath.Base(f))
				}
			}
			c.boot() // for the cleanup
		})
	}
}

// Closing the Pane by hand releases the capacity, before and after the task.
func TestClosedPaneReleases(t *testing.T) {
	t.Parallel()
	for _, step := range []contract.Step{contract.StepCreated, contract.StepSent} {
		t.Run(string(step), func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			c.world.setup = step == contract.StepCreated
			p := c.bridge()
			id := c.spawn(p, "req")
			c.drive(p, id, atStep(step))
			c.world.finishSetup()
			c.world.set(func() { delete(c.world.panes, "pane-1") })
			if got := c.drive(p, id, ended).State; got != contract.StateInfraError {
				t.Fatalf("state = %s", got)
			}
		})
	}
}

// The watcher of a bridge that starts while the hub is down takes the run up
// once the hub answers.
func TestStartWithoutHub(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	id := c.spawn(c.bridge(), "req")
	c.tick()
	p := c.bridge()
	p.dieAt = 1
	ctx, cancel := context.WithCancel(c.ctx)
	p.Start(ctx)
	defer p.Wait()
	defer cancel()
	p.mu.Lock()
	p.dead = false // the hub answers again
	p.mu.Unlock()
	for c.status(id).Spawn.Step != contract.StepSent {
		if err := c.clock.AwaitWaiters(c.ctx, 1); err != nil {
			t.Fatalf("stuck: %+v\n%s", c.status(id), c.logs)
		}
		c.tick()
		c.clock.Advance(2 * time.Second)
	}
}

// The operator ends a run whose machine will not come back.
func TestOperatorRelease(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	p := c.bridge()
	id := c.spawn(p, "req")
	c.tick()
	if err := c.store.ReleaseSpawn(c.ctx, id, c.clock.Now()); err == nil {
		t.Error("a run without a worker was released")
	}
	c.drive(p, id, atStep(contract.StepSent))
	c.world.unreachable = true
	c.sched.LoseAllocation("child-1", "lost")
	c.tick()
	c.cancel(id)
	if err := c.store.ReleaseSpawn(c.ctx, id, c.clock.Now()); err != nil {
		t.Fatal(err)
	}
	c.tick()
	if s := c.status(id); s.State != contract.StateCanceled || c.nodes.out("node-1") {
		t.Fatalf("%s, node excluded %v", s.State, c.nodes.out("node-1"))
	}
}

// A Pane that fails a check never gets the task, also when the bridge dies
// before it has closed it.
func TestMismatchSendsNothing(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*world){
		"wrong head":               func(w *world) { w.head = strings.Repeat("cd", 20) },
		"association":              func(w *world) { w.association = "NOT_JOINED" },
		"association during setup": func(w *world) { w.association, w.setup = "NOT_JOINED", true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, spawnPolicy)
			set(c.world)
			p := c.bridge()
			id := c.spawn(p, "req")
			c.world.closeFails = true
			c.tick()
			_, _, _ = p.Step(c.ctx, id)
			if got := c.status(id).State; got != contract.StateCanceling {
				t.Fatalf("state = %s", got)
			}
			c.world.head, c.world.association, c.world.closeFails = "", "", false
			c.world.finishSetup()
			c.clock.Advance(contract.ClaimLease)
			s := c.drive(c.bridge(), id, ended)
			if s.State != contract.StateInfraError || !strings.Contains(s.Reason, "before the task was sent") {
				t.Fatalf("%s %q", s.State, s.Reason)
			}
			for _, pane := range c.world.panes {
				for _, panel := range pane.panels {
					if len(panel.inputs) != 0 {
						t.Fatal("the task was sent")
					}
				}
			}
			c.noOrphan(id)
		})
	}
}

func TestSubmitSpawn(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	client := c.client(leadSession)
	first, err := client.SubmitSpawn(c.ctx, request("req"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := client.SubmitSpawn(c.ctx, request("req"))
	if err != nil || again.RunID != first.RunID || !again.Existing {
		t.Errorf("repeat = %+v, %v", again, err)
	}
	changed := request("req")
	changed.Task = "something else"
	if _, err := client.SubmitSpawn(c.ctx, changed); contract.CodeOf(err) != contract.CodeRequestConflict {
		t.Errorf("changed input: %v", err)
	}
	if _, err := c.client("pane:worker").SubmitSpawn(c.ctx, request("w")); contract.CodeOf(err) != contract.CodePolicyDenied {
		t.Errorf("a worker may spawn: %v", err)
	}
	if offer, err := c.client("pane:worker").SpawnOffer(c.ctx); err != nil || offer.Enabled {
		t.Errorf("offer to a worker = %+v, %v", offer, err)
	}
	// Another Session does not see the run.
	if _, err := c.client("session:other").Claim(c.ctx, first.RunID, contract.ClaimRequest{Holder: "ab"}); contract.CodeOf(err) != contract.CodeNotFound {
		t.Errorf("claim from another Session: %v", err)
	}
}

func TestUnmappedNodeIsAnError(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	c.sched.SetNode("node-9")
	p := c.bridge()
	id := c.spawn(p, "req")
	s := c.drive(p, id, ended)
	if s.State != contract.StateInfraError || !strings.Contains(s.Reason, "node-9 has no Pane machine") || c.world.creates[id] != 0 {
		t.Fatalf("%s %q", s.State, s.Reason)
	}
	c.noOrphan(id)
}

// A spawn run does not take a test run's slot.
func TestSpawnAndTestSlotsAreSeparate(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy) // one test run at a time
	p := c.bridge()
	c.spawn(p, "req")
	client := c.client(leadSession)
	data := "snapshot"
	digest := fmt.Sprintf("%x", sha256Sum(data))
	if err := client.UploadSnapshot(c.ctx, digest, int64(len(data)), strings.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	run, err := client.Submit(c.ctx, contract.SubmitRequest{
		RunRequest: contract.RunRequest{RequestID: "t", Template: "go", Profile: "small"}, SnapshotDigest: digest,
	})
	if err != nil || run.State == contract.StatePending {
		t.Fatalf("test run = %+v, %v", run, err)
	}
	if _, err := client.Submit(c.ctx, contract.SubmitRequest{
		RunRequest: contract.RunRequest{RequestID: "r", Template: contract.ReserveTemplate, Profile: "small"}, SnapshotDigest: digest,
	}); contract.CodeOf(err) != contract.CodePolicyDenied {
		t.Errorf("run may submit a reservation: %v", err)
	}
}

func TestSpawnOffByDefault(t *testing.T) {
	t.Parallel()
	c := newCluster(t, `{"templates":["go"],"profiles":["small"],"max_concurrent_per_client":1,"max_queued":1}`)
	if _, err := c.client(leadSession).SubmitSpawn(c.ctx, request("req")); contract.CodeOf(err) != contract.CodePolicyDenied {
		t.Errorf("submit while off: %v", err)
	}
	p := c.bridge()
	ctx, cancel := context.WithCancel(c.ctx)
	p.Start(ctx)
	defer p.Wait()
	defer cancel()
	a := connect(t, c.ctx, &bridge.Server{Hub: c.client(leadSession), Log: slog.New(slog.DiscardHandler), Spawn: p.Spawner})
	if tools := string(a.request("tools/list", obj{})); strings.Contains(tools, `"spawn"`) || !strings.Contains(tools, `"run"`) {
		t.Errorf("tools = %s", tools)
	}
}

// A spawn reply warns about the certificates, as a run reply does.
func TestSpawnReplyWarnsAboutCertificates(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	c.hub.ServerCertExpiry = c.clock.Now().Add(3*24*time.Hour + time.Hour)
	resp, err := c.client(leadSession).SubmitSpawn(c.ctx, request("req"))
	if err != nil {
		t.Fatal(err)
	}
	if text := contract.RenderRun(resp); !strings.Contains(text, "certificates expire in 3 days") || len(text) > contract.MaxAckReply {
		t.Errorf("reply %q", text)
	}
}

// Turning spawn off stops runs that have no worker yet, and lets the others
// finish.
func TestSpawnTurnedOff(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	p := c.bridge()
	working := c.spawn(p, "working")
	c.drive(p, working, atStep(contract.StepSent))
	c.sched.SetNoCapacity("full")
	waiting := c.spawn(p, "waiting")
	c.policy.Spawn.Enabled = false
	c.restart()
	c.sched.AddCapacity()
	if s := c.drive(p, waiting, ended); s.State != contract.StateInfraError || c.world.creates[waiting] != 0 {
		t.Fatalf("waiting run: %s %q", s.State, s.Reason)
	}
	c.world.report("done")
	if got := c.drive(p, working, ended).State; got != contract.StatePassed {
		t.Fatalf("working run: %s", got)
	}
}

// Through MCP and the watcher goroutine: the revision is resolved in the lead's
// worktree and the replies stay small.
func TestSpawnTool(t *testing.T) {
	t.Parallel()
	c := newCluster(t, spawnPolicy)
	c.tree = worktree(t, "pass")
	p := c.bridge()
	ctx, cancel := context.WithCancel(c.ctx)
	p.Start(ctx)
	defer p.Wait()
	defer cancel()
	a := connect(t, c.ctx, &bridge.Server{Hub: c.client(leadSession), Log: slog.New(slog.DiscardHandler), Spawn: p.Spawner})
	args := obj{"request_id": "req", "agent": "codex", "repo": "app", "revision": "HEAD", "task": theTask, "profile": "small"}
	text, isError := a.call(contract.ToolSpawn, args)
	if isError {
		t.Fatal(text)
	}
	id := runIDs.FindString(text)
	// The watcher claims, launches and, once the worker reports, releases.
	await := func(want func(contract.StatusResponse) bool) {
		t.Helper()
		for !want(c.status(id)) {
			if err := c.clock.AwaitWaiters(c.ctx, 1); err != nil {
				t.Fatalf("stuck: %+v\n%s", c.status(id), c.logs)
			}
			c.tick()
			c.clock.Advance(2 * time.Second)
		}
	}
	await(atStep(contract.StepSent))
	status, _ := a.call(contract.ToolStatus, obj{"run_id": id})
	for _, want := range []string{"host: box", "pane: pane-1"} {
		if !strings.Contains(status, want) {
			t.Errorf("status %q does not say %q", status, want)
		}
	}
	if head := c.world.panes["pane-1"].head; len(head) != 40 || head == shas {
		t.Errorf("the pane was based on %q", head)
	}
	a.call(contract.ToolCancel, obj{"run_id": id})
	await(ended)
	c.noOrphan(id)

	if text, isError := a.call(contract.ToolSpawn, obj{"request_id": "x", "agent": "codex", "repo": "app",
		"revision": "no-such-branch", "task": "t", "profile": "small"}); !isError || !strings.Contains(text, "not a commit") {
		t.Errorf("unknown revision: %q", text)
	}
}

var seeds = flag.Uint64("spawn.seeds", 100, "how many orders TestRandomOrder tries")

// Every event in random order, also in front of each single call a bridge makes
// to Pane or to the hub. Nothing is made or sent twice, no task goes to an ended
// run, other terminals are untouched, and once the faults stop, no agent is left
// running without a reservation.
func TestRandomOrder(t *testing.T) {
	t.Parallel()
	for seed := range *seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			randomOrder(t, rand.New(rand.NewPCG(seed, 1)))
		})
	}
}

func randomOrder(t *testing.T, r *rand.Rand) {
	c := newCluster(t, spawnPolicy)
	var (
		bridges [2]*proc
		id      string
		trace   []string
		inside  bool // an event is running, so no other starts
		quiet   bool // the faults have stopped
	)
	step := func(i int) { _, _, _ = bridges[i].Step(c.ctx, id) }
	type event struct {
		name   string
		weight int
		do     func()
	}
	// ending stops the run or its reservation. These fall mostly in front of a
	// single call: between whole steps they would end most runs before a bridge
	// has begun.
	var faults, ending []event
	pick := func(events []event) {
		total := 0
		for _, e := range events {
			total += e.weight
		}
		n := r.IntN(total)
		for _, e := range events {
			if n -= e.weight; n < 0 {
				trace = append(trace, e.name)
				e.do()
				return
			}
		}
	}
	start := func(i int) {
		p := c.bridge()
		p.before = func(call string) {
			if id == "" || quiet || inside || r.IntN(8) != 0 {
				return
			}
			inside = true
			defer func() { inside = false }()
			trace = append(trace, "before "+call[:min(len(call), 40)]+":")
			events := slices.Concat(faults, ending)
			// Another bridge runs, or this one stalls for longer than the time a
			// create is given. Just before the create itself that last one is
			// the window that stays open; see docs/manual-setup.md.
			events = append(events, event{"other bridge", 4, func() { step(1 - i) }})
			if !strings.Contains(call, "panes create") {
				events = append(events, event{"long stall", 1, func() {
					c.clock.Advance(contract.ClaimLease)
					step(1 - i)
					c.clock.Advance(11 * time.Minute)
					step(1 - i)
				}})
			}
			pick(events)
		}
		bridges[i] = p
	}
	toggle := func(v *bool) func() { return func() { c.world.set(func() { *v = !*v }) } }
	child := func(f func(string, string), reason string) func() {
		return func() {
			if c.sched.Children() > 0 {
				f("child-1", reason)
				c.tick()
			}
		}
	}
	faults = []event{
		{"tick", 6, c.tick},
		{"wait", 3, func() { c.clock.Advance(5 * time.Second) }},
		{"lapse", 4, func() {
			c.clock.Advance(contract.ClaimLease)
			c.tick()
		}},
		{"expiry", 1, func() {
			c.clock.Advance(contract.ClaimWindow)
			c.tick()
		}},
		{"restart hub", 2, c.restart},
		{"report", 1, func() { c.world.report("done") }},
		{"unreachable", 1, toggle(&c.world.unreachable)},
		{"close fails", 1, toggle(&c.world.closeFails)},
		{"setup", 1, toggle(&c.world.setup)},
		{"finish setup", 2, c.world.finishSetup},
		{"late create", 1, toggle(&c.world.late)},
		{"lost create answer", 1, toggle(&c.world.noJoin)},
		{"app restart", 1, func() { c.world.restartApp(false) }},
		{"resume", 2, func() { c.world.restartApp(true) }},
		{"a person opens an agent tab", 2, c.world.personOpens},
	}
	ending = []event{
		{"cancel", 4, func() {
			c.cancel(id)
			c.tick()
		}},
		{"drain", 2, child(c.sched.Exit, "drained")},
		{"loss", 2, child(c.sched.LoseAllocation, "lost")},
	}
	start(0)
	start(1)
	id = c.spawn(bridges[0], "req")
	events := append([]event{
		{"step 0", 16, func() { step(0) }},
		{"end it", 1, func() { pick(ending) }},
		{"step 1", 8, func() { step(1) }},
		{"crash", 3, func() {
			i := r.IntN(2)
			start(i)
			bridges[i].dieAt, bridges[i].after = 1+r.IntN(12), r.IntN(2) == 0
		}},
	}, faults...)
	for range 100 {
		pick(events)
		c.check()
	}

	// The faults stop, the run is canceled and one bridge finishes.
	quiet = true
	c.world.set(func() {
		c.world.unreachable, c.world.closeFails, c.world.noJoin, c.world.onCreate = false, false, false, nil
	})
	c.world.finishSetup()
	c.world.restartApp(true)
	c.cancel(id)
	c.clock.Advance(10 * time.Minute)
	p := c.bridge()
	for range 40 {
		c.tick()
		_, _, _ = p.Step(c.ctx, id)
		c.check()
		c.clock.Advance(time.Minute)
		c.world.finishSetup()
		c.world.archiveStranded()
	}
	s := c.status(id)
	if !s.State.Terminal() {
		t.Fatalf("stuck at %s %q %q\n%v", s.State, s.Spawn.Step, s.Reason, trace)
	}
	// A worker that reported keeps its terminal.
	if s.State == contract.StatePassed {
		c.world.set(func() {
			for _, tab := range c.world.agentTabsLocked() {
				tab.exited = true
			}
		})
	}
	if t.Failed() || len(c.world.agentTabs()) != 0 {
		t.Log(trace)
	}
	c.noOrphan(id)
	c.tick()
	if c.nodes.out("node-1") {
		t.Fatalf("the node stayed excluded: %v", trace)
	}
}

func sha256Sum(s string) [32]byte { return sha256.Sum256([]byte(s)) }

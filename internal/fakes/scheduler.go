package fakes

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/lspaya05/nomad-mcp/internal/hub"
)

var _ hub.Scheduler = (*Scheduler)(nil)

// ErrLostResponse is what Dispatch returns after LoseNextDispatchResponse.
var ErrLostResponse = errors.New("fake: dispatch response lost")

// Scheduler runs child jobs in memory. By default a dispatched child runs at
// once and keeps running until Exit or Stop.
type Scheduler struct {
	mu         sync.Mutex
	children   map[string]*child // by child job ID
	created    int
	byRun      map[string]string // run ID to child job ID
	loseNext   bool
	failNext   map[Method]error
	noCapacity string // non-empty means no capacity
	holdExits  bool
	node       string // where children are placed
}

// Method names a Scheduler method for FailNext.
type Method string

const (
	MethodDispatch     Method = "Dispatch"
	MethodFindChild    Method = "FindChild"
	MethodObserve      Method = "Observe"
	MethodStop         Method = "Stop"
	MethodVerifyRunner Method = "VerifyRunner"
)

type child struct {
	hub.Observation
	stopping bool
}

func NewScheduler() *Scheduler {
	return &Scheduler{children: map[string]*child{}, byRun: map[string]string{}, failNext: map[Method]error{}, node: "node-1"}
}

// begin locks the fake. The caller must unlock it, also after an error.
func (s *Scheduler) begin(ctx context.Context, m Method) error {
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		return err
	}
	err := s.failNext[m]
	delete(s.failNext, m)
	return err
}

func (s *Scheduler) Dispatch(ctx context.Context, d hub.Dispatch) (string, error) {
	err := s.begin(ctx, MethodDispatch)
	defer s.mu.Unlock()
	if err != nil {
		return "", err
	}
	id, ok := s.byRun[d.RunID]
	if !ok {
		s.created++
		id = fmt.Sprintf("child-%d", s.created)
		c := &child{Observation: hub.Observation{ChildJobID: id, State: hub.ChildQueued, Reason: s.noCapacity}}
		if s.noCapacity == "" {
			c.place(s.node)
		}
		s.children[id], s.byRun[d.RunID] = c, id
	}
	if s.loseNext {
		s.loseNext = false
		return "", ErrLostResponse
	}
	return id, nil
}

func (c *child) place(node string) {
	c.State, c.Reason, c.AllocationID, c.NodeID = hub.ChildRunning, "", "alloc-"+c.ChildJobID, node
}

func (s *Scheduler) FindChild(ctx context.Context, runID string) (string, error) {
	err := s.begin(ctx, MethodFindChild)
	defer s.mu.Unlock()
	if err != nil {
		return "", err
	}
	if id, ok := s.byRun[runID]; ok {
		return id, nil
	}
	return "", hub.ErrChildNotFound
}

func (s *Scheduler) Observe(ctx context.Context, childJobID string) (hub.Observation, error) {
	err := s.begin(ctx, MethodObserve)
	defer s.mu.Unlock()
	if err != nil {
		return hub.Observation{}, err
	}
	if c, ok := s.children[childJobID]; ok {
		return c.Observation, nil
	}
	return hub.Observation{}, hub.ErrChildNotFound
}

func (s *Scheduler) Stop(ctx context.Context, childJobID string) error {
	err := s.begin(ctx, MethodStop)
	defer s.mu.Unlock()
	if err != nil {
		return err
	}
	c, ok := s.children[childJobID]
	if !ok {
		return hub.ErrChildNotFound
	}
	c.stopping = true
	if c.State == hub.ChildQueued || (c.State == hub.ChildRunning && !s.holdExits) {
		c.exit("")
	}
	return nil
}

func (c *child) exit(reason string) { c.State, c.Reason = hub.ChildExited, reason }

func (s *Scheduler) VerifyRunner(ctx context.Context, token string) (string, error) {
	err := s.begin(ctx, MethodVerifyRunner)
	defer s.mu.Unlock()
	if err != nil {
		return "", err
	}
	for _, c := range s.children {
		if c.AllocationID != "" && token == Token(c.AllocationID) {
			return c.AllocationID, nil
		}
	}
	return "", hub.ErrTokenInvalid
}

// Token returns the identity token of an allocation.
func Token(allocationID string) string { return "token-" + allocationID }

// LoseNextDispatchResponse makes the next Dispatch create its child but fail
// with ErrLostResponse.
func (s *Scheduler) LoseNextDispatchResponse() { s.set(func() { s.loseNext = true }) }

// FailNext makes the next call of a method return err and do nothing else. For
// Dispatch, hub.ErrDispatchRejected is a refusal and any other error is an
// unknown answer that left no child.
func (s *Scheduler) FailNext(m Method, err error) { s.set(func() { s.failNext[m] = err }) }

// SetNoCapacity leaves later children queued with this reason.
func (s *Scheduler) SetNoCapacity(reason string) { s.set(func() { s.noCapacity = reason }) }

// AddCapacity places every queued child and ends SetNoCapacity.
func (s *Scheduler) AddCapacity() {
	s.set(func() {
		s.noCapacity = ""
		for _, c := range s.children {
			if c.State == hub.ChildQueued {
				c.place(s.node)
			}
		}
	})
}

// SetNode places later children on this node instead of "node-1".
func (s *Scheduler) SetNode(node string) { s.set(func() { s.node = node }) }

// HoldExits makes stopped children keep running until ReleaseExits.
func (s *Scheduler) HoldExits() { s.set(func() { s.holdExits = true }) }

// ReleaseExits ends HoldExits and exits every child that was asked to stop.
func (s *Scheduler) ReleaseExits() {
	s.set(func() {
		s.holdExits = false
		for _, c := range s.children {
			if c.stopping && c.State == hub.ChildRunning {
				c.exit("")
			}
		}
	})
}

// Exit ends a child on its own, as when its process finishes or is killed. The
// reason may be empty.
func (s *Scheduler) Exit(childJobID, reason string) {
	s.set(func() { s.children[childJobID].exit(reason) })
}

// LoseAllocation marks a child lost, as when its machine disappears for good.
func (s *Scheduler) LoseAllocation(childJobID, reason string) {
	s.set(func() {
		c := s.children[childJobID]
		c.State, c.Reason = hub.ChildLost, reason
	})
}

// Disconnect makes a running child's machine unreachable until Reconnect. A Stop
// takes effect only after that. A child that is not running is left alone.
func (s *Scheduler) Disconnect(childJobID string) {
	s.set(func() {
		if c := s.children[childJobID]; c.State == hub.ChildRunning {
			c.State = hub.ChildDisconnected
		}
	})
}

// Reconnect ends Disconnect. The child runs again, or exits if it was stopped. A
// child that is not disconnected is left alone.
func (s *Scheduler) Reconnect(childJobID string) {
	s.set(func() {
		c := s.children[childJobID]
		if c.State != hub.ChildDisconnected {
			return
		}
		c.State = hub.ChildRunning
		if c.stopping && !s.holdExits {
			c.exit("")
		}
	})
}

// Forget drops a child, as when the scheduler garbage-collects it. Dispatching
// its run again creates a second child, which Children counts.
func (s *Scheduler) Forget(childJobID string) {
	s.set(func() {
		delete(s.children, childJobID)
		for run, id := range s.byRun {
			if id == childJobID {
				delete(s.byRun, run)
			}
		}
	})
}

// Children returns how many child jobs were ever created.
func (s *Scheduler) Children() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.created
}

func (s *Scheduler) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

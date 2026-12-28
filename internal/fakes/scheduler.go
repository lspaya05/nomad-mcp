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
	mu          sync.Mutex
	children    map[string]*child // by child job ID
	byRun       map[string]string // run ID to child job ID
	loseNext    bool
	rejectNext  bool
	queueReason string // non-empty means no capacity
	holdExits   bool
}

type child struct {
	hub.Observation
	stopping bool
}

func NewScheduler() *Scheduler {
	return &Scheduler{children: map[string]*child{}, byRun: map[string]string{}}
}

func (s *Scheduler) Dispatch(ctx context.Context, d hub.Dispatch) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rejectNext {
		s.rejectNext = false
		return "", hub.ErrDispatchRejected
	}
	id, ok := s.byRun[d.RunID]
	if !ok {
		id = fmt.Sprintf("child-%d", len(s.children)+1)
		c := &child{Observation: hub.Observation{ChildJobID: id, State: hub.ChildQueued, QueueReason: s.queueReason}}
		if s.queueReason == "" {
			c.place()
		}
		s.children[id], s.byRun[d.RunID] = c, id
	}
	if s.loseNext {
		s.loseNext = false
		return "", ErrLostResponse
	}
	return id, nil
}

func (c *child) place() {
	c.State, c.QueueReason, c.AllocationID = hub.ChildRunning, "", "alloc-"+c.ChildJobID
}

func (s *Scheduler) FindChild(ctx context.Context, runID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.byRun[runID]; ok {
		return id, nil
	}
	return "", hub.ErrChildNotFound
}

func (s *Scheduler) Observe(ctx context.Context, childJobID string) (hub.Observation, error) {
	if err := ctx.Err(); err != nil {
		return hub.Observation{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.children[childJobID]; ok {
		return c.Observation, nil
	}
	return hub.Observation{}, hub.ErrChildNotFound
}

func (s *Scheduler) Stop(ctx context.Context, childJobID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.children[childJobID]
	if !ok {
		return hub.ErrChildNotFound
	}
	c.stopping = true
	if c.State == hub.ChildQueued || (c.State == hub.ChildRunning && !s.holdExits) {
		c.exit()
	}
	return nil
}

func (c *child) exit() { c.State, c.QueueReason = hub.ChildExited, "" }

func (s *Scheduler) VerifyRunner(ctx context.Context, token string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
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

// RejectNextDispatch makes the next Dispatch fail with ErrDispatchRejected.
func (s *Scheduler) RejectNextDispatch() { s.set(func() { s.rejectNext = true }) }

// SetNoCapacity leaves later children queued with this reason.
func (s *Scheduler) SetNoCapacity(reason string) { s.set(func() { s.queueReason = reason }) }

// AddCapacity places every queued child and ends SetNoCapacity.
func (s *Scheduler) AddCapacity() {
	s.set(func() {
		s.queueReason = ""
		for _, c := range s.children {
			if c.State == hub.ChildQueued {
				c.place()
			}
		}
	})
}

// HoldExits makes stopped children keep running until ReleaseExits.
func (s *Scheduler) HoldExits() { s.set(func() { s.holdExits = true }) }

// ReleaseExits ends HoldExits and exits every child that was asked to stop.
func (s *Scheduler) ReleaseExits() {
	s.set(func() {
		s.holdExits = false
		for _, c := range s.children {
			if c.stopping && c.State == hub.ChildRunning {
				c.exit()
			}
		}
	})
}

// Exit ends a child on its own, as when its process finishes.
func (s *Scheduler) Exit(childJobID string) { s.set(func() { s.children[childJobID].exit() }) }

// LoseAllocation marks a child lost, as when its machine disappears for good.
func (s *Scheduler) LoseAllocation(childJobID string) {
	s.set(func() { s.children[childJobID].State = hub.ChildLost })
}

// Children returns how many child jobs were ever created.
func (s *Scheduler) Children() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.children)
}

func (s *Scheduler) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

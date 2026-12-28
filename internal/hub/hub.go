package hub

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/clock"
)

// Hub records runs, drives them through the scheduler and serves the HTTP API.
// Only one Hub may drive a data directory at a time.
type Hub struct {
	store     *Store
	policy    Policy
	scheduler Scheduler
	clock     clock.Clock
	log       *slog.Logger

	// nodes is set when spawn may be used.
	nodes Nodes

	// wake asks the Run loop for a pass before its next tick.
	wake chan struct{}
	// ServerCertExpiry is when the hub's own certificates stop working, if known.
	// Set it before the hub serves.
	ServerCertExpiry time.Time

	// joins limits failed attempts to redeem an invite.
	joins limiter
	// files serializes snapshot writes with cleanup.
	files sync.Mutex

	// slots bounds the sent runs that are driven at once.
	slots chan struct{}

	mu      sync.Mutex
	changed chan struct{} // closed and replaced when a run changes state
	locks   map[string]*runLock
	driving map[string]bool // runs a step was started for

	// crash lets tests abandon the driver where a real crash would.
	crash func(point string) bool
}

type runLock struct {
	sync.Mutex
	users int
}

// New returns a hub. Call Run to drive runs.
func New(store *Store, policy Policy, scheduler Scheduler, c clock.Clock, log *slog.Logger) *Hub {
	return &Hub{
		store: store, policy: policy, scheduler: scheduler, clock: c, log: log,
		wake:    make(chan struct{}, 1),
		changed: make(chan struct{}),
		locks:   map[string]*runLock{},
		driving: map[string]bool{},
		slots:   make(chan struct{}, parallelRuns),
		crash:   func(string) bool { return false },
	}
}

const (
	reconcileEvery = 3 * time.Second
	cleanupEvery   = time.Hour
)

// Run reconciles every unfinished run at once and then periodically, and removes
// old files, until ctx ends. It returns once every step it started has ended.
func (h *Hub) Run(ctx context.Context) {
	var steps sync.WaitGroup
	defer steps.Wait()
	nextCleanup := h.clock.Now()
	for {
		h.reconcile(ctx, &steps)
		if !h.clock.Now().Before(nextCleanup) {
			if err := h.Cleanup(ctx); err != nil && ctx.Err() == nil {
				h.log.Error("cleanup failed", "err", err)
			}
			nextCleanup = h.clock.Now().Add(cleanupEvery)
		}
		select {
		case <-ctx.Done():
			return
		case <-h.wake:
		case <-h.clock.After(reconcileEvery):
		}
	}
}

// lock serializes everything that drives or finishes one run.
func (h *Hub) lock(runID string) (unlock func()) {
	h.mu.Lock()
	l := h.locks[runID]
	if l == nil {
		l = &runLock{}
		h.locks[runID] = l
	}
	l.users++
	h.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		h.mu.Lock()
		defer h.mu.Unlock()
		if l.users--; l.users == 0 {
			delete(h.locks, runID)
		}
	}
}

// watch returns a channel that is closed at the next change of any run's state.
func (h *Hub) watch() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.changed
}

func (h *Hub) notify() {
	h.mu.Lock()
	defer h.mu.Unlock()
	close(h.changed)
	h.changed = make(chan struct{})
}

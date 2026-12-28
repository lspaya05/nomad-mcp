// Package hub records runs and drives them through the scheduler.
package hub

import (
	"context"
	"errors"
)

var (
	// ErrDispatchRejected means the scheduler refused and no child job exists.
	ErrDispatchRejected = errors.New("dispatch rejected")
	// ErrChildNotFound means the scheduler has no such child job. It may never
	// have existed, or it may have been garbage-collected.
	ErrChildNotFound = errors.New("child job not found")
	// ErrTokenInvalid means a runner's identity token failed verification.
	ErrTokenInvalid = errors.New("runner token invalid")
)

// Scheduler starts and watches one child job per run. internal/nomad implements
// it. Errors other than the ones above mean the answer is unknown.
type Scheduler interface {
	// Dispatch starts a child job, using the run ID as idempotency token, and
	// returns the child job ID. After any error except ErrDispatchRejected the
	// child may exist: call FindChild before trying again. Dispatching a run
	// whose child the scheduler still remembers returns that child.
	Dispatch(ctx context.Context, d Dispatch) (childJobID string, err error)

	// FindChild returns the child job of a run, or ErrChildNotFound.
	FindChild(ctx context.Context, runID string) (childJobID string, err error)

	// Observe reports a child job's current state, or ErrChildNotFound.
	Observe(ctx context.Context, childJobID string) (Observation, error)

	// Stop asks the child job to stop and returns without waiting for its exit.
	// Stopping a stopped child succeeds.
	Stop(ctx context.Context, childJobID string) error

	// VerifyRunner checks a workload identity token and returns the allocation
	// it was issued to, or ErrTokenInvalid. The caller must still check that the
	// allocation belongs to the run.
	VerifyRunner(ctx context.Context, token string) (allocationID string, err error)
}

// Dispatch is everything a child job is told. None of it is secret.
type Dispatch struct {
	RunID          string
	Template       string
	Profile        string
	SnapshotDigest string
}

// ChildState is what the scheduler knows about a child job.
type ChildState string

const (
	ChildQueued  ChildState = "queued"  // no allocation has started
	ChildRunning ChildState = "running" // the allocation runs
	// ChildDisconnected means the worker is unreachable and may come back. The
	// run keeps its state.
	ChildDisconnected ChildState = "disconnected"
	// ChildExited confirms that nothing runs: the allocation exited, or the job
	// was stopped before it had one.
	ChildExited ChildState = "exited"
	// ChildLost means the scheduler gave up on the allocation. Its exit is not
	// confirmed.
	ChildLost ChildState = "lost"
)

// Observation is one look at a child job.
type Observation struct {
	ChildJobID   string
	AllocationID string // empty until placed
	NodeID       string // where the allocation is, empty until placed
	State        ChildState
	// Reason says why the child is queued, exited or lost, if known: for example
	// no capacity, out of memory or a failed image pull. The hub passes it on as
	// the reason of a queued or infra_error run.
	Reason string
}

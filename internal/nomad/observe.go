package nomad

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/nomad/api"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

// Nomad 2.1.1 status strings.
const (
	evalPending = "pending"
	jobDead     = "dead"

	// The server sets these two without hearing from the worker. Only the
	// worker reports "complete" and "failed".
	allocUnknown = "unknown"
	allocLost    = "lost"

	timedOut = "allocation exceeded max_run_duration"
)

// Observe maps the job, its evaluations and its allocations to one state.
func (s *Scheduler) Observe(ctx context.Context, childJobID string) (hub.Observation, error) {
	// The order matters: allocations are read last, so that one placed by an
	// evaluation already seen as finished is not missed.
	job, err := s.job(ctx, childJobID)
	if err != nil {
		return hub.Observation{}, err
	}
	evals, _, err := s.client.Jobs().Evaluations(childJobID, query(ctx))
	if err != nil {
		return hub.Observation{}, fmt.Errorf("nomad: read evaluations: %w", err)
	}
	allocs, _, err := s.client.Jobs().Allocations(childJobID, true, query(ctx))
	if err != nil {
		return hub.Observation{}, fmt.Errorf("nomad: read allocations: %w", err)
	}
	o := observe(job, evals, allocs)
	o.ChildJobID = childJobID
	o.Reason = contract.OneLine(o.Reason, contract.MaxReasonBytes)
	return o, nil
}

// Task states of an allocation that may still have a process.
const (
	taskPending = "pending"
	taskRunning = "running"
)

// status is the client status, corrected for max_run_duration: the worker
// reports "complete" before it kills the tasks, so the task states decide.
func status(a *api.AllocationListStub) string {
	if a.ClientStatus == api.AllocClientStatusComplete || a.ClientStatus == api.AllocClientStatusFailed {
		for _, t := range a.TaskStates {
			if t != nil && (t.State == taskPending || t.State == taskRunning) {
				return api.AllocClientStatusRunning
			}
		}
	}
	return a.ClientStatus
}

// rank orders allocations by how much they say about the child. A lost one
// outweighs all: Nomad may place a replacement, which would test the run again
// and must not hide the loss. Otherwise one that still runs outweighs one that
// may, and that outweighs a confirmed end.
func rank(clientStatus string) int {
	switch clientStatus {
	case allocLost:
		return 5
	case api.AllocClientStatusRunning:
		return 4
	case allocUnknown:
		return 3
	case api.AllocClientStatusPending:
		return 2
	case api.AllocClientStatusComplete, api.AllocClientStatusFailed:
		return 0
	}
	return 3 // a status this code does not know confirms nothing
}

func observe(job *api.Job, evals []*api.Evaluation, allocs []*api.AllocationListStub) hub.Observation {
	if len(allocs) == 0 {
		return unplaced(job, evals)
	}
	a := slices.MaxFunc(allocs, func(a, b *api.AllocationListStub) int {
		if d := rank(status(a)) - rank(status(b)); d != 0 {
			return d
		}
		// Of several lost ones the first is the run's own; otherwise the newest
		// says the most.
		if a.ClientStatus == allocLost {
			return cmp.Compare(b.CreateIndex, a.CreateIndex)
		}
		return cmp.Compare(a.CreateIndex, b.CreateIndex)
	})
	o := hub.Observation{AllocationID: a.ID, NodeID: a.NodeID}
	switch status(a) {
	case api.AllocClientStatusRunning:
		o.State = hub.ChildRunning
	case api.AllocClientStatusPending:
		o.State, o.Reason = hub.ChildQueued, failureReason(a)
	case allocLost:
		o.State, o.Reason = hub.ChildLost, "the worker was lost"
	case api.AllocClientStatusComplete, api.AllocClientStatusFailed:
		o.State, o.Reason = hub.ChildExited, failureReason(a)
	default:
		o.State = hub.ChildDisconnected
	}
	return o
}

// unplaced reports a child without an allocation.
func unplaced(job *api.Job, evals []*api.Evaluation) hub.Observation {
	stopped := job.Stop != nil && *job.Stop
	dead := job.Status != nil && *job.Status == jobDead
	pending, blocked := false, false
	var latest *api.Evaluation // the newest that says why nothing was placed
	for _, e := range evals {
		pending = pending || e.Status == evalPending
		blocked = blocked || e.Status == api.EvalStatusBlocked
		if len(e.FailedTGAllocs) > 0 && (latest == nil || e.ModifyIndex > latest.ModifyIndex) {
			latest = e
		}
	}
	switch {
	case stopped && !pending:
		return hub.Observation{State: hub.ChildExited, Reason: "stopped before it started"}
	case dead && !stopped && !pending && !blocked:
		// Nothing will be placed. Nomad removes only finished allocations.
		return hub.Observation{State: hub.ChildExited, Reason: "nomad holds no allocation for the job"}
	}
	o := hub.Observation{State: hub.ChildQueued}
	if latest != nil {
		o.Reason = placementReason(latest.FailedTGAllocs)
	}
	return o
}

// placementReason says why the scheduler found no node.
func placementReason(failed map[string]*api.AllocationMetric) string {
	var parts []string
	for _, group := range slices.Sorted(maps.Keys(failed)) {
		m := failed[group]
		if m == nil {
			continue
		}
		if m.NodesEvaluated == 0 {
			parts = append(parts, "no eligible node")
		}
		for _, d := range slices.Sorted(maps.Keys(m.DimensionExhausted)) {
			parts = append(parts, fmt.Sprintf("%s exhausted on %d node(s)", d, m.DimensionExhausted[d]))
		}
		for _, c := range slices.Sorted(maps.Keys(m.ConstraintFiltered)) {
			parts = append(parts, fmt.Sprintf("%d node(s) filtered by %s", m.ConstraintFiltered[c], c))
		}
		for _, q := range m.QuotaExhausted {
			parts = append(parts, "quota exhausted: "+q)
		}
	}
	if len(parts) == 0 {
		return "no node can take the job"
	}
	return "no capacity: " + strings.Join(parts, "; ")
}

// failureReason explains an allocation from its task events. It is empty when
// nothing went wrong that Nomad knows of.
func failureReason(a *api.AllocationListStub) string {
	if a.ClientDescription == timedOut {
		return "the run exceeded its time limit"
	}
	driver, exit := "", ""
	for _, name := range slices.Sorted(maps.Keys(a.TaskStates)) {
		if a.TaskStates[name] == nil {
			continue
		}
		for _, e := range a.TaskStates[name].Events {
			switch e.Type {
			case api.TaskTerminated:
				if e.Details["oom_killed"] == "true" {
					return "the runner was killed: out of memory"
				}
				if e.ExitCode != 0 {
					exit = fmt.Sprintf("the runner exited with code %d", e.ExitCode)
				}
			case api.TaskDriverFailure, api.TaskSetupFailure:
				msg := e.DisplayMessage
				if msg == "" {
					msg = e.DriverError + e.SetupError
				}
				switch {
				case strings.Contains(msg, "Failed to pull"):
					driver = "image pull failed: " + msg
				case e.Type == api.TaskSetupFailure:
					driver = "setup failed: " + msg
				default:
					driver = "driver failed: " + msg
				}
			}
		}
	}
	switch {
	case driver != "":
		return driver
	case exit != "":
		return exit
	case a.ClientStatus == api.AllocClientStatusFailed:
		return a.ClientDescription
	}
	return ""
}

package contract

import "fmt"

// State is the lifecycle state of a run.
type State string

const (
	StatePending     State = "pending"     // recorded, nothing sent to the scheduler
	StateDispatching State = "dispatching" // dispatch may or may not have reached the scheduler
	StateQueued      State = "queued"      // a child job exists, waiting for an allocation
	StateRunning     State = "running"     // the allocation is running
	StateCanceling   State = "canceling"   // cancel requested, exit not yet confirmed

	StatePassed     State = "passed"
	StateFailed     State = "failed"      // the tests ran, or failed to build, and did not pass
	StateInfraError State = "infra_error" // the tests gave no trustworthy answer
	StateCanceled   State = "canceled"    // exit confirmed after a cancel
)

// transitions is the only definition of legal state changes. Observation is
// periodic, so a run may skip queued or running. Terminal states have no exits.
var transitions = map[State][]State{
	StatePending:     {StateDispatching, StateCanceling},
	StateDispatching: {StateQueued, StateRunning, StatePassed, StateFailed, StateInfraError, StateCanceling},
	StateQueued:      {StateRunning, StatePassed, StateFailed, StateInfraError, StateCanceling},
	StateRunning:     {StatePassed, StateFailed, StateInfraError, StateCanceling},
	StateCanceling:   {StatePassed, StateFailed, StateInfraError, StateCanceled},
	StatePassed:      nil,
	StateFailed:      nil,
	StateInfraError:  nil,
	StateCanceled:    nil,
}

// Valid reports whether s is a known state.
func (s State) Valid() bool {
	_, ok := transitions[s]
	return ok
}

// Terminal reports whether s is a known state that never changes again.
func (s State) Terminal() bool {
	next, ok := transitions[s]
	return ok && len(next) == 0
}

// CanTransition reports whether a run may move from one state to another.
// Staying in the same state is not a transition.
func CanTransition(from, to State) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Outcome is the verdict a runner uploads.
type Outcome string

const (
	OutcomePassed     Outcome = "passed"
	OutcomeFailed     Outcome = "failed"
	OutcomeInfraError Outcome = "infra_error"
)

// Valid reports whether o is a known outcome.
func (o Outcome) Valid() bool {
	return o == OutcomePassed || o == OutcomeFailed || o == OutcomeInfraError
}

// FinalState decides how a run ends. uploaded is the runner's outcome, or empty
// if none was accepted. exitConfirmed means the scheduler confirmed that nothing
// is running for this run; a lost allocation is not a confirmed exit.
//
// An uploaded outcome always wins, even while canceling. Otherwise a confirmed
// cancel is canceled and everything else is infra_error.
func FinalState(from State, uploaded Outcome, exitConfirmed bool) (State, error) {
	to := StateInfraError
	switch {
	case uploaded != "":
		if !uploaded.Valid() {
			return "", fmt.Errorf("unknown outcome %q", uploaded)
		}
		to = State(uploaded)
	case from == StateCanceling && exitConfirmed:
		to = StateCanceled
	}
	if !CanTransition(from, to) {
		return "", fmt.Errorf("run cannot move from %q to %q", from, to)
	}
	return to, nil
}

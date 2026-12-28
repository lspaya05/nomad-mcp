package contract

import "testing"

var allStates = []State{
	StatePending, StateDispatching, StateQueued, StateRunning, StateCanceling,
	StatePassed, StateFailed, StateInfraError, StateCanceled,
}

func TestTransitionInvariants(t *testing.T) {
	t.Parallel()
	if len(transitions) != len(allStates) {
		t.Fatalf("table has %d states, want %d", len(transitions), len(allStates))
	}
	terminal := map[State]bool{StatePassed: true, StateFailed: true, StateInfraError: true, StateCanceled: true}
	for _, from := range allStates {
		if from.Terminal() != terminal[from] {
			t.Errorf("%s.Terminal() = %v", from, from.Terminal())
		}
		wantCancel := !terminal[from] && from != StateCanceling
		if got := CanTransition(from, StateCanceling); got != wantCancel {
			t.Errorf("%s -> canceling = %v, want %v", from, got, wantCancel)
		}
		if got, want := CanTransition(from, StateCanceled), from == StateCanceling; got != want {
			t.Errorf("%s -> canceled = %v, want %v", from, got, want)
		}
		for _, to := range allStates {
			if CanTransition(from, to) && (terminal[from] || from == to) {
				t.Errorf("%s -> %s must be illegal", from, to)
			}
		}
	}
	for _, c := range []struct{ from, to State }{
		{StateRunning, StateQueued}, {StateQueued, StateDispatching},
		{StateCanceling, StateRunning}, {StatePending, StatePassed}, {"bogus", StatePassed},
	} {
		if CanTransition(c.from, c.to) {
			t.Errorf("%s -> %s must be illegal", c.from, c.to)
		}
	}
	if State("bogus").Valid() || State("bogus").Terminal() {
		t.Error("an unknown state must be neither valid nor terminal")
	}
}

func TestFinalState(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		from     State
		uploaded Outcome
		exited   bool
		want     State // empty means an error
	}{
		"passed":                       {StateRunning, OutcomePassed, false, StatePassed},
		"upload before observation":    {StateDispatching, OutcomeFailed, false, StateFailed},
		"exit without upload":          {StateRunning, "", true, StateInfraError},
		"lost":                         {StateRunning, "", false, StateInfraError},
		"canceling keeps true outcome": {StateCanceling, OutcomePassed, true, StatePassed},
		"canceled":                     {StateCanceling, "", true, StateCanceled},
		"canceling but lost":           {StateCanceling, "", false, StateInfraError},
		"already terminal":             {StatePassed, OutcomeFailed, true, ""},
		"unknown outcome":              {StateRunning, "canceled", true, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := FinalState(c.from, c.uploaded, c.exited)
			if got != c.want || (err != nil) != (c.want == "") {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

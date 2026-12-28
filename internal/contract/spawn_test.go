package contract

import (
	"math"
	"strings"
	"testing"
)

func spawnRequest() SpawnRequest {
	return SpawnRequest{RequestID: "req", Agent: "codex", Repo: "app", Revision: strings.Repeat("a", 40), Task: "fix it", Profile: "small"}
}

func TestSpawnRequestValidate(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change         func(*SpawnRequest)
		tool, resolved bool // whether each check accepts it
	}{
		"complete":           {func(*SpawnRequest) {}, true, true},
		"branch":             {func(r *SpawnRequest) { r.Revision = "origin/main~1" }, true, false},
		"unknown agent":      {func(r *SpawnRequest) { r.Agent = "other" }, false, false},
		"repo with a space":  {func(r *SpawnRequest) { r.Repo = "my app" }, false, false},
		"repo like a flag":   {func(r *SpawnRequest) { r.Repo = "--yes" }, false, false},
		"revision like flag": {func(r *SpawnRequest) { r.Revision = "--all" }, false, false},
		"empty task":         {func(r *SpawnRequest) { r.Task = " \n" }, false, false},
		"long task":          {func(r *SpawnRequest) { r.Task = strings.Repeat("a", MaxTaskBytes+1) }, false, false},
		"escape in task":     {func(r *SpawnRequest) { r.Task = "a\x1b[2J" }, false, false},
		"lines in task":      {func(r *SpawnRequest) { r.Task = "a\r\n\tb" }, true, true},
		"no profile":         {func(r *SpawnRequest) { r.Profile = "" }, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := spawnRequest()
			c.change(&r)
			if err := r.Validate(); (err == nil) != c.tool {
				t.Errorf("Validate = %v", err)
			}
			if err := r.ValidateResolved(); (err == nil) != c.resolved {
				t.Errorf("ValidateResolved = %v", err)
			}
		})
	}
}

func TestSpawnInputHashCoversEveryInput(t *testing.T) {
	t.Parallel()
	seen := map[string]string{spawnRequest().InputHash(): "unchanged"}
	for name, change := range map[string]func(*SpawnRequest){
		"request_id": func(r *SpawnRequest) { r.RequestID = "x" },
		"agent":      func(r *SpawnRequest) { r.Agent = "claude" },
		"repo":       func(r *SpawnRequest) { r.Repo = "x" },
		"revision":   func(r *SpawnRequest) { r.Revision = strings.Repeat("b", 40) },
		"task":       func(r *SpawnRequest) { r.Task = "x" },
		"profile":    func(r *SpawnRequest) { r.Profile = "large" },
	} {
		r := spawnRequest()
		change(&r)
		if other, ok := seen[r.InputHash()]; ok {
			t.Errorf("changing %s gives the hash of %s", name, other)
		}
		seen[r.InputHash()] = name
	}
}

// Each step is reached from exactly one other, so creating and sending happen once.
func TestStepsAreOneWay(t *testing.T) {
	t.Parallel()
	steps := []Step{StepUnclaimed, StepClaimed, StepCreating, StepCreated, StepSending, StepSent}
	allowed := map[[2]Step]bool{
		{StepClaimed, StepCreating}: true, {StepCreating, StepCreated}: true,
		{StepCreated, StepSending}: true, {StepSending, StepSent}: true,
	}
	for i, from := range steps {
		if from.Launched() != (i >= 2) {
			t.Errorf("%q.Launched() = %v", from, from.Launched())
		}
		for _, to := range steps {
			if from.CanAdvance(to) != allowed[[2]Step{from, to}] {
				t.Errorf("CanAdvance(%q, %q) = %v", from, to, from.CanAdvance(to))
			}
		}
	}
}

func TestSpawnRepliesStayWithinTheirLimits(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("<", 5000)
	info := &SpawnInfo{Step: StepCreating, Machine: "linux-laptop", PaneID: "0e2d5c7a-1111-4222-8333-944455556666", PanelID: "1e2d5c7a-1111-4222-8333-944455556666"}
	status := RenderStatus(StatusResponse{testRunID, StateCanceling, long, math.MaxInt64, info})
	result := RenderResult(ResultResponse{RunID: testRunID, State: StatePassed, Reason: long, Spawn: info})
	for what, text := range map[string]string{"status": status, "result": result} {
		if n := ReplySize(text); n > MaxStatusReply {
			t.Errorf("%s: %d bytes", what, n)
		}
		for _, want := range []string{"host: linux-laptop", "pane: " + info.PaneID, "tab: " + info.PanelID, "reason: <<<"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s does not say %q: %q", what, want, text)
			}
		}
	}
	if !strings.Contains(result, "no test result") {
		t.Errorf("result = %q", result)
	}
}

func TestUpdateRequestValidate(t *testing.T) {
	t.Parallel()
	ok := UpdateRequest{Holder: "0a1b"}
	for name, c := range map[string]struct {
		change func(*UpdateRequest)
		ok     bool
	}{
		"note":           {func(r *UpdateRequest) { r.Note = "waiting" }, true},
		"abort":          {func(r *UpdateRequest) { r.Abort, r.Note, r.Step = true, "wrong HEAD", StepCreated }, true},
		"silent abort":   {func(r *UpdateRequest) { r.Abort = true }, false},
		"abort and send": {func(r *UpdateRequest) { r.Abort, r.Note, r.Step = true, "why", StepSending }, false},
		"step":           {func(r *UpdateRequest) { r.Step = StepSending }, true},
		"claimed step":   {func(r *UpdateRequest) { r.Step = StepClaimed }, false},
		"unknown step":   {func(r *UpdateRequest) { r.Step = "done" }, false},
		"end":            {func(r *UpdateRequest) { r.End = EndExited }, true},
		"unknown end":    {func(r *UpdateRequest) { r.End = "lost" }, false},
		"step and end":   {func(r *UpdateRequest) { r.Step, r.End = StepSent, EndDone }, false},
		"bad holder":     {func(r *UpdateRequest) { r.Holder = "me" }, false},
		"bad pane id":    {func(r *UpdateRequest) { r.PaneID = "a b" }, false},
		"long note":      {func(r *UpdateRequest) { r.Note = strings.Repeat("a", MaxReasonBytes+1) }, false},
		"missing holder": {func(r *UpdateRequest) { r.Holder = "" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := ok
			c.change(&r)
			if err := r.Validate(); (err == nil) != c.ok {
				t.Errorf("Validate = %v", err)
			}
		})
	}
}

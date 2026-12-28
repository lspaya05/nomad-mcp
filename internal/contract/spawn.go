package contract

import (
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// ToolSpawn starts one Pane for independent work. Only a lead Session has it,
// and only while the hub has spawn turned on.
const ToolSpawn = "spawn"

// ReserveTemplate is the template of a spawn run's reservation job. It marks the
// run as a spawn run; clients cannot submit it with run.
const ReserveTemplate = "reserve"

const (
	MaxTaskBytes = 16 << 10
	// MaxRepoBytes bounds a saved repository or machine name.
	MaxRepoBytes = 128

	// ClaimWindow is how long a ready reservation waits for its bridge.
	ClaimWindow = 60 * time.Second
	// ClaimLease is how long a claim lives without a heartbeat. After it the run
	// is frozen until a bridge takes it over.
	ClaimLease = 30 * time.Second
	// HeartbeatEvery is how often the holder renews its claim.
	HeartbeatEvery = 10 * time.Second
)

// Step is how far a spawn run's launch has come. It only moves forward, and each
// step is taken once per run whichever bridge holds it: the hub records a step
// before the bridge acts on it, so nothing is created or sent a second time.
type Step string

const (
	StepUnclaimed Step = ""         // no bridge has claimed the run
	StepClaimed   Step = "claimed"  // nothing has been done on the machine
	StepCreating  Step = "creating" // launch intent stored; the Pane may exist
	StepCreated   Step = "created"  // the Pane is known
	StepSending   Step = "sending"  // the task may or may not have been sent
	StepSent      Step = "sent"     // the agent has the task
)

var stepOrder = map[Step]int{
	StepUnclaimed: 0, StepClaimed: 1, StepCreating: 2, StepCreated: 3, StepSending: 4, StepSent: 5,
}

// Launched reports whether a Pane may exist for the run.
func (s Step) Launched() bool { return stepOrder[s] >= stepOrder[StepCreating] }

// CanAdvance reports whether a holder may move a run from s to next. Sending
// follows only created, so a task is sent at most once.
func (s Step) CanAdvance(next Step) bool {
	switch next {
	case StepCreating:
		return s == StepClaimed
	case StepCreated:
		return s == StepCreating
	case StepSending:
		return s == StepCreated
	case StepSent:
		return s == StepSending
	}
	return false
}

// End is how a holder says the worker ended. It sends one only after it saw that
// report, or verified that no terminal runs.
type End string

const (
	EndDone   End = "done"   // the worker reported done
	EndFailed End = "failed" // the worker reported failed
	// EndExited means no terminal of the run runs: it stopped, was closed, or was
	// never created.
	EndExited End = "exited"
)

// CodeClaimRefused means the caller does not hold the claim and may not take it
// now, or that the step it asked for is not the next one.
const CodeClaimRefused Code = "CLAIM_REFUSED"

// SpawnRequest is the spawn tool's arguments.
type SpawnRequest struct {
	RequestID string `json:"request_id" jsonschema:"Your unique ID for this launch. Repeat it to retry safely."`
	Agent     string `json:"agent" jsonschema:"claude or codex"`
	Repo      string `json:"repo" jsonschema:"Saved repository name on the worker machine"`
	Revision  string `json:"revision" jsonschema:"Commit to start from; a branch or HEAD is resolved here"`
	Task      string `json:"task" jsonschema:"What the new agent should do"`
	Profile   string `json:"profile" jsonschema:"Resource profile name"`
}

var (
	fullSHA  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	selector = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	revision = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/~^-]*$`)
)

// ValidateSelector checks a repository or machine name that is put on a command
// line: no spaces and nothing a shell reads.
func ValidateSelector(field, s string) error {
	if len(s) > MaxRepoBytes || !selector.MatchString(s) {
		return invalid("%s must be a name of at most %d letters, digits, '.', '_', '/' and '-'", field, MaxRepoBytes)
	}
	return nil
}

// Validate checks the tool arguments. The messages never echo the task.
func (r SpawnRequest) Validate() error {
	if err := token("request_id", r.RequestID, MaxRequestIDBytes, alnum, alnum+"._-"); err != nil {
		return err
	}
	if r.Agent != "claude" && r.Agent != "codex" {
		return invalid("agent must be claude or codex")
	}
	if err := ValidateSelector("repo", r.Repo); err != nil {
		return err
	}
	if len(r.Revision) > MaxRepoBytes || !revision.MatchString(r.Revision) {
		return invalid("revision is not a commit, branch or HEAD expression")
	}
	if err := name("profile", r.Profile); err != nil {
		return err
	}
	if strings.TrimSpace(r.Task) == "" || len(r.Task) > MaxTaskBytes || !utf8.ValidString(r.Task) {
		return invalid("task must be text of at most %d bytes", MaxTaskBytes)
	}
	for _, c := range r.Task {
		if (c < 0x20 && c != '\n' && c != '\r' && c != '\t') || c == 0x7f {
			return invalid("task must not contain control characters")
		}
	}
	return nil
}

// ValidateResolved checks a request as the hub receives it: the revision is a
// full commit SHA.
func (r SpawnRequest) ValidateResolved() error {
	if err := r.Validate(); err != nil {
		return err
	}
	if !fullSHA.MatchString(r.Revision) {
		return invalid("revision must be a full 40-character commit SHA")
	}
	return nil
}

// InputHash identifies the complete inputs of a spawn run, encoded as
// SubmitRequest.InputHash is. Revision must already be the full SHA.
func (r SpawnRequest) InputHash() string {
	return hashFields("pane-cluster/spawn/v1", r.RequestID, r.Agent, r.Repo, r.Revision, r.Task, r.Profile)
}

// SpawnInfo is what status and result say about a spawn run.
type SpawnInfo struct {
	Step    Step   `json:"step,omitempty"`
	Machine string `json:"machine,omitempty"`
	PaneID  string `json:"pane_id,omitempty"`
	PanelID string `json:"panel_id,omitempty"`
}

// SpawnOffer tells a bridge whether to offer spawn, and which of the caller's
// spawn runs are unfinished and may need a bridge to watch them.
type SpawnOffer struct {
	Enabled bool     `json:"enabled"`
	Runs    []string `json:"runs,omitempty"`
}

// ClaimRequest claims a ready reservation, takes over a lapsed claim, or renews
// the caller's own. Holder is random and unique to one bridge process.
type ClaimRequest struct {
	Holder string `json:"holder"`
}

// Claim is what the holder of a spawn run is told.
type Claim struct {
	RunID string `json:"run_id"`
	State State  `json:"state"`
	SpawnInfo
	Agent    string `json:"agent"`
	Repo     string `json:"repo"`
	Revision string `json:"revision"`
	// Task is present only until the step reaches sending.
	Task string `json:"task,omitempty"`
	// StepAgeMS is how long ago the step was taken, by the hub's clock.
	StepAgeMS int64 `json:"step_age_ms"`
}

// UpdateRequest records what the holder did. Set Step before acting on it, End
// once the worker has ended, or neither to replace the note.
type UpdateRequest struct {
	Holder string `json:"holder"`
	Step   Step   `json:"step,omitempty"`
	// PaneID and PanelID come with created; PanelID may follow later.
	PaneID  string `json:"pane_id,omitempty"`
	PanelID string `json:"panel_id,omitempty"`
	End     End    `json:"end,omitempty"`
	// Abort says that the Pane must not get the task and Note says why. The run
	// is canceling until the terminal's exit is verified, then infra_error.
	Abort bool `json:"abort,omitempty"`
	// Note is shown as the run's reason. It must not contain the task.
	Note string `json:"note,omitempty"`
}

// Validate checks the holder ID.
func (r ClaimRequest) Validate() error {
	return token("holder", r.Holder, MaxNameBytes, hexDigits, hexDigits)
}

// Validate checks the update's parts.
func (r UpdateRequest) Validate() error {
	if err := (ClaimRequest{r.Holder}).Validate(); err != nil {
		return err
	}
	if _, ok := stepOrder[r.Step]; !ok || r.Step == StepClaimed {
		return invalid("step cannot be set")
	}
	if r.End != "" && r.End != EndDone && r.End != EndFailed && r.End != EndExited {
		return invalid("end is unknown")
	}
	if r.Abort && (r.End != "" || r.Note == "" || (r.Step != StepUnclaimed && r.Step != StepCreated)) {
		return invalid("an abort needs a note and takes only the created step")
	}
	if r.Step != StepUnclaimed && r.End != "" {
		return invalid("an update takes a step or ends the run, not both")
	}
	for field, id := range map[string]string{"pane_id": r.PaneID, "panel_id": r.PanelID} {
		if id != "" {
			if err := token(field, id, MaxPaneIDBytes, alnum, alnum+"._-"); err != nil {
				return err
			}
		}
	}
	if len(r.Note) > MaxReasonBytes || !utf8.ValidString(r.Note) {
		return invalid("note must be UTF-8 of at most %d bytes", MaxReasonBytes)
	}
	return nil
}

// Routes of spawn runs. They act for the caller's credential and Scope, and only
// a lead Session may use them. SubmitSpawn takes a SpawnRequest whose revision
// is a full SHA. status and cancel serve spawn runs as they do test runs.
const (
	RouteSpawnOffer  = "GET /v1/spawn"                     // -> SpawnOffer
	RouteSubmitSpawn = "POST /v1/spawns"                   // SpawnRequest -> RunResponse
	RouteClaim       = "POST /v1/spawns/{run_id}/claim"    // ClaimRequest -> Claim
	RouteUpdate      = "POST /v1/spawns/{run_id}/progress" // UpdateRequest -> Claim
)

func SpawnOfferPath() string        { return "/v1/spawn" }
func SubmitSpawnPath() string       { return "/v1/spawns" }
func ClaimPath(runID string) string { return "/v1/spawns/" + runID + "/claim" }

func UpdatePath(runID string) string { return "/v1/spawns/" + runID + "/progress" }

// Lead reports whether the scope is a lead Session's, and its Session ID.
func (s Scope) Lead() (sessionID string, ok bool) {
	return strings.CutPrefix(string(s), scopeSession)
}

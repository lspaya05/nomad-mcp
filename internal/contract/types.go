package contract

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
)

// MCP tool names.
const (
	ToolRun    = "run"
	ToolStatus = "status"
	ToolResult = "result"
	ToolCancel = "cancel"
)

// RunRequest is the run tool's arguments. The jsonschema tags are descriptions
// for the MCP SDK's schema inference.
type RunRequest struct {
	RequestID string `json:"request_id" jsonschema:"Your unique ID for this run. Repeat it to retry safely."`
	Template  string `json:"template" jsonschema:"Test template name"`
	Profile   string `json:"profile" jsonschema:"Resource profile name"`
}

// SubmitRequest is what the bridge sends to the hub after it uploaded the
// snapshot.
type SubmitRequest struct {
	RunRequest
	SnapshotDigest string `json:"snapshot_digest"`
}

// InputHash identifies the complete inputs of a run. The hub stores it with
// (Identity, request_id): an equal hash returns the existing run, a different
// one is REQUEST_CONFLICT. The encoding is a version label and then every field,
// each preceded by its length as a big-endian uint64. Add new inputs at the end
// and change the label.
func (r SubmitRequest) InputHash() string {
	return hashFields("pane-cluster/run/v1", r.RequestID, r.Template, r.Profile, r.SnapshotDigest)
}

func hashFields(fields ...string) string {
	h := sha256.New()
	for _, f := range fields {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(f)))
		h.Write(n[:])
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// RunResponse acknowledges a run.
type RunResponse struct {
	RunID    string `json:"run_id"`
	State    State  `json:"state"`
	Existing bool   `json:"existing,omitempty"` // the request_id was already known
	// Excluded counts files left out of the snapshot. The bridge fills it in;
	// the hub leaves it zero.
	Excluded int `json:"excluded,omitempty"`
	// CertDays is set in the last CertWarnDays before a certificate of the
	// cluster stops working: the days left, 0 or less once it has.
	CertDays *int `json:"cert_days,omitempty"`
}

// StatusRequest asks for a run's state. With WaitMS the hub answers as soon as
// the state differs from the one it saw on arrival, or when the wait ends. A
// terminal run is answered immediately.
type StatusRequest struct {
	RunID  string `json:"run_id" jsonschema:"Run ID"`
	WaitMS int    `json:"wait_ms,omitempty" jsonschema:"Wait up to this long for a change, 0 to 30000"`
}

// StatusResponse describes a run without its test output.
type StatusResponse struct {
	RunID string `json:"run_id"`
	State State  `json:"state"`
	// Reason explains queued (why nothing was placed) and infra_error.
	Reason string `json:"reason,omitempty"`
	// ElapsedMS runs from creation until now, or until the run ended.
	ElapsedMS int64 `json:"elapsed_ms"`
	// Spawn is set for a spawn run only.
	Spawn *SpawnInfo `json:"spawn,omitempty"`
}

// ResultRequest asks for the outcome, or for more text at a cursor.
type ResultRequest struct {
	RunID  string `json:"run_id" jsonschema:"Run ID"`
	Cursor string `json:"cursor,omitempty" jsonschema:"Cursor from an earlier result, for more output"`
}

// ResultResponse describes a finished run. For an unfinished run only RunID and
// State are set.
type ResultResponse struct {
	RunID      string `json:"run_id"`
	State      State  `json:"state"`
	Reason     string `json:"reason,omitempty"`
	Counts     Counts `json:"counts"`
	FailedTest string `json:"failed_test,omitempty"`
	// LogSize and JUnitSize are the stored sizes in bytes, or 0 without an upload.
	LogSize   int `json:"log_size,omitempty"`
	JUnitSize int `json:"junit_size,omitempty"`
	// Page is the text at the requested cursor. Without a cursor it is the start
	// of the first failure's message, or nil when there is no failure.
	Page *Page `json:"page,omitempty"`
	// Spawn is set for a spawn run, which has no test result.
	Spawn *SpawnInfo `json:"spawn,omitempty"`
}

// CancelRequest asks to stop a run. Canceling a terminal run changes nothing.
type CancelRequest struct {
	RunID string `json:"run_id" jsonschema:"Run ID"`
}

// CancelResponse reports the state after the request: canceling until the
// scheduler confirms the exit, or the terminal state the run already had.
type CancelResponse struct {
	RunID string `json:"run_id"`
	State State  `json:"state"`
}

// Counts are test totals.
type Counts struct {
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
}

// Failure is the first failing test. For a build failure, Test is the package.
type Failure struct {
	Test    string `json:"test"`
	Message string `json:"message"`
}

// RunnerResult is the runner's verdict. Uploading it finishes the run, so the
// runner uploads its artifacts first.
//
// A runner that gets a stop signal must not upload a result for the tests it
// interrupted. An uploaded outcome wins, so the canceled run would be recorded as
// failed.
type RunnerResult struct {
	Outcome      Outcome  `json:"outcome"`
	Counts       Counts   `json:"counts"`
	FirstFailure *Failure `json:"first_failure,omitempty"`
	Reason       string   `json:"reason,omitempty"` // required for infra_error
}

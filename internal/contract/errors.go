package contract

import "errors"

// Code is a stable, machine-readable error code.
type Code string

const (
	CodeInvalidArgument  Code = "INVALID_ARGUMENT"
	CodeRequestConflict  Code = "REQUEST_CONFLICT" // request_id reused with different inputs
	CodeNotFound         Code = "NOT_FOUND"        // absent, or owned by someone else
	CodeUnauthorized     Code = "UNAUTHORIZED"
	CodePolicyDenied     Code = "POLICY_DENIED"
	CodeSnapshotMissing  Code = "SNAPSHOT_MISSING" // this client has not uploaded the digest
	CodeSnapshotTooLarge Code = "SNAPSHOT_TOO_LARGE"
	CodeSnapshotMismatch Code = "SNAPSHOT_MISMATCH" // bytes do not hash to the digest
	CodeArtifactTooLarge Code = "ARTIFACT_TOO_LARGE"
	CodeRunFinished      Code = "RUN_FINISHED" // runner upload after the run ended
	CodeHubUnavailable   Code = "HUB_UNAVAILABLE"
	CodeInternal         Code = "INTERNAL"
)

var httpStatus = map[Code]int{
	CodeInvalidArgument:  400,
	CodeUnauthorized:     401,
	CodePolicyDenied:     403,
	CodeNotFound:         404,
	CodeRequestConflict:  409,
	CodeRunFinished:      409,
	CodeClaimRefused:     409,
	CodeSnapshotMissing:  412,
	CodeSnapshotTooLarge: 413,
	CodeArtifactTooLarge: 413,
	CodeSnapshotMismatch: 422,
	CodeInternal:         500,
	CodeHubUnavailable:   503,
}

// HTTPStatus returns the status the hub sends with this code.
func (c Code) HTTPStatus() int {
	if s, ok := httpStatus[c]; ok {
		return s
	}
	return 500
}

// Error is an error that may be shown to a caller. Message must not contain
// secrets or facts about runs the caller does not own.
type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

// ErrorResponse is the JSON body of every non-2xx hub response.
type ErrorResponse struct {
	Error Error `json:"error"`
}

// NewError returns an *Error.
func NewError(code Code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// NotFound is the only way to report a missing run. The text is identical for
// absent runs and runs owned by another identity, so existence never leaks.
func NotFound() *Error { return NewError(CodeNotFound, "run not found") }

// CodeOf returns the code carried by err, CodeInternal for any other error, and
// an empty code for nil.
func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	if e, ok := asError(err); ok {
		return e.Code
	}
	return CodeInternal
}

func asError(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}

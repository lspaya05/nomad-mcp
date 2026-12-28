package contract

import (
	"net/url"
	"strconv"
)

// Headers. Every request carries "Authorization: Bearer <token>": the client's
// credential on client routes, the Nomad workload identity on runner routes.
// Client routes also carry the caller's Scope.
const (
	HeaderAuthorization = "Authorization"
	BearerPrefix        = "Bearer "
	HeaderScope         = "Pane-Cluster-Scope"
	HeaderContentType   = "Content-Type"

	ContentTypeJSON     = "application/json"
	ContentTypeSnapshot = "application/gzip"
	ContentTypeJUnit    = "application/xml"
	ContentTypeLog      = "text/plain; charset=utf-8"
)

// Path wildcards and query parameters.
const (
	ParamRunID    = "run_id"
	ParamDigest   = "digest"
	ParamArtifact = "artifact"
	QueryWaitMS   = "wait_ms"
	QueryCursor   = "cursor"
)

// Artifact names a file uploaded by the runner.
type Artifact string

const (
	ArtifactJUnit Artifact = "junit"
	ArtifactLog   Artifact = "log"
)

// MaxBytes returns the artifact's size limit, or 0 for an unknown artifact.
func (a Artifact) MaxBytes() int64 {
	switch a {
	case ArtifactJUnit:
		return MaxJUnitBytes
	case ArtifactLog:
		return MaxLogBytes
	}
	return 0
}

// Routes, as net/http.ServeMux patterns. JSON routes answer 200, uploads answer
// 204, and errors answer Code.HTTPStatus with an ErrorResponse.
//
// A snapshot is a gzip-compressed tar named by the SHA-256 of its compressed
// bytes. It holds only regular files, sorted by path, that pass
// ValidateSnapshotPath, with mode 0644 or 0755 and no times or owners. Uploading
// the same digest again succeeds.
//
// Runner routes name the run, because the runner can call before the hub has
// recorded its allocation. The hub must check that the token's allocation belongs
// to that run and, for a download, that the digest is the run's own.
const (
	RouteSubmit         = "POST /v1/runs"                                     // SubmitRequest -> RunResponse
	RouteStatus         = "GET /v1/runs/{run_id}"                             // ?wait_ms -> StatusResponse
	RouteResult         = "GET /v1/runs/{run_id}/result"                      // ?cursor -> ResultResponse
	RouteCancel         = "POST /v1/runs/{run_id}/cancel"                     // no body -> CancelResponse
	RouteUploadSnapshot = "PUT /v1/snapshots/{digest}"                        // archive bytes
	RouteRunnerSnapshot = "GET /v1/runner/runs/{run_id}/snapshots/{digest}"   // -> archive bytes
	RouteRunnerArtifact = "PUT /v1/runner/runs/{run_id}/artifacts/{artifact}" // file bytes
	RouteRunnerResult   = "PUT /v1/runner/runs/{run_id}/result"               // RunnerResult
)

// The functions below build request paths. IDs must already be validated.

func SubmitPath() string { return "/v1/runs" }

func StatusPath(r StatusRequest) string {
	p := "/v1/runs/" + r.RunID
	if r.WaitMS != 0 {
		p += "?" + QueryWaitMS + "=" + strconv.Itoa(r.WaitMS)
	}
	return p
}

func ResultPath(r ResultRequest) string {
	p := "/v1/runs/" + r.RunID + "/result"
	if r.Cursor != "" {
		p += "?" + QueryCursor + "=" + url.QueryEscape(r.Cursor)
	}
	return p
}

func CancelPath(r CancelRequest) string { return "/v1/runs/" + r.RunID + "/cancel" }

func UploadSnapshotPath(digest string) string { return "/v1/snapshots/" + digest }

func RunnerSnapshotPath(runID, digest string) string {
	return "/v1/runner/runs/" + runID + "/snapshots/" + digest
}

func RunnerArtifactPath(runID string, a Artifact) string {
	return "/v1/runner/runs/" + runID + "/artifacts/" + string(a)
}

func RunnerResultPath(runID string) string { return "/v1/runner/runs/" + runID + "/result" }

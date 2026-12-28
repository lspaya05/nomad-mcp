package contract

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testRunID = "r-0123456789abcdef0123456789abcdef"

var testDigest = strings.Repeat("ab", 32)

func TestScopeFromEnv(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		env  map[string]string
		want Scope
	}{
		"session wins":           {map[string]string{EnvOrchestrationSessionID: "__s_1-a__", EnvPaneID: "p"}, "session:__s_1-a__"},
		"pane":                   {map[string]string{EnvPaneID: "p-1"}, "pane:p-1"},
		"empty session is unset": {map[string]string{EnvOrchestrationSessionID: "", EnvPaneID: "p"}, "pane:p"},
		"nothing set":            {nil, ""},
		"malformed never falls back": {
			map[string]string{EnvOrchestrationSessionID: "a b", EnvPaneID: "p"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := ScopeFromEnv(func(k string) (string, bool) { v, ok := c.env[k]; return v, ok })
			if got != c.want || (err != nil) != (c.want == "") {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

func TestInputHash(t *testing.T) {
	t.Parallel()
	base := SubmitRequest{RunRequest{"req", "go", "small"}, testDigest}
	// Stored hashes must survive upgrades, so the encoding is pinned.
	const pinned = "667633fc9439f7fc65e8e8b91dde975783337af4d6352722ff1a0e84bf36885f"
	if got := base.InputHash(); got != pinned {
		t.Errorf("encoding changed: %s", got)
	}
	seen := map[string]bool{base.InputHash(): true}
	for _, r := range []SubmitRequest{
		{RunRequest{"req2", "go", "small"}, testDigest},
		{RunRequest{"req", "go2", "small"}, testDigest},
		{RunRequest{"req", "go", "small2"}, testDigest},
		{RunRequest{"req", "go", "small"}, strings.Repeat("cd", 32)},
		{RunRequest{"req", "gos", "mall"}, testDigest},
	} {
		if h := r.InputHash(); seen[h] {
			t.Errorf("collision for %+v", r)
		} else {
			seen[h] = true
		}
	}
}

func TestValidation(t *testing.T) {
	t.Parallel()
	run := RunRequest{"Req_1.a-b", "go", "small-2"}
	long := strings.Repeat("a", MaxRequestIDBytes+1)
	fail := &Failure{Test: "TestX", Message: "boom"}
	for name, c := range map[string]struct {
		err error
		ok  bool
	}{
		"run":                      {run.Validate(), true},
		"run without id":           {RunRequest{"", "go", "small"}.Validate(), false},
		"run id too long":          {RunRequest{long, "go", "small"}.Validate(), false},
		"run id starts with dot":   {RunRequest{"..", "go", "small"}.Validate(), false},
		"run id with slash":        {RunRequest{"a/b", "go", "small"}.Validate(), false},
		"run id with newline":      {RunRequest{"a\n", "go", "small"}.Validate(), false},
		"run id non-ASCII":         {RunRequest{"aé", "go", "small"}.Validate(), false},
		"template uppercase":       {RunRequest{"a", "Go", "small"}.Validate(), false},
		"profile missing":          {RunRequest{"a", "go", ""}.Validate(), false},
		"submit":                   {SubmitRequest{run, testDigest}.Validate(), true},
		"submit uppercase digest":  {SubmitRequest{run, strings.ToUpper(testDigest)}.Validate(), false},
		"submit short digest":      {SubmitRequest{run, "ab"}.Validate(), false},
		"status":                   {StatusRequest{testRunID, MaxWaitMS}.Validate(), true},
		"status negative wait":     {StatusRequest{testRunID, -1}.Validate(), false},
		"status long wait":         {StatusRequest{testRunID, MaxWaitMS + 1}.Validate(), false},
		"status bad id":            {StatusRequest{"r-xyz", 0}.Validate(), false},
		"result":                   {ResultRequest{testRunID, ""}.Validate(), true},
		"result cursor":            {ResultRequest{testRunID, "log:12"}.Validate(), true},
		"result junit cursor":      {ResultRequest{testRunID, "junit:0"}.Validate(), true},
		"result cursor source":     {ResultRequest{testRunID, "env:12"}.Validate(), false},
		"result cursor negative":   {ResultRequest{testRunID, "log:-1"}.Validate(), false},
		"result cursor not exact":  {ResultRequest{testRunID, "log:01"}.Validate(), false},
		"result cursor no offset":  {ResultRequest{testRunID, "log"}.Validate(), false},
		"result cursor too far":    {ResultRequest{testRunID, "log:999999999"}.Validate(), false},
		"cancel":                   {CancelRequest{testRunID}.Validate(), true},
		"cancel traversal":         {CancelRequest{"../x"}.Validate(), false},
		"identity":                 {Identity{"laptop", "pane:a"}.Validate(), true},
		"identity without client":  {Identity{"", "pane:a"}.Validate(), false},
		"identity bad scope":       {Identity{"laptop", "user:a"}.Validate(), false},
		"identity empty scope id":  {Identity{"laptop", "session:"}.Validate(), false},
		"result passed":            {RunnerResult{Outcome: OutcomePassed}.Validate(), true},
		"passed with failure":      {RunnerResult{Outcome: OutcomePassed, FirstFailure: fail}.Validate(), false},
		"passed with failed count": {RunnerResult{Outcome: OutcomePassed, Counts: Counts{Failed: 1}}.Validate(), false},
		"build failure":            {RunnerResult{Outcome: OutcomeFailed, FirstFailure: fail}.Validate(), true},
		"failed without failure":   {RunnerResult{Outcome: OutcomeFailed}.Validate(), false},
		"infra":                    {RunnerResult{Outcome: OutcomeInfraError, Reason: "x"}.Validate(), true},
		"infra without reason":     {RunnerResult{Outcome: OutcomeInfraError}.Validate(), false},
		"negative count":           {RunnerResult{Outcome: OutcomePassed, Counts: Counts{Passed: -1}}.Validate(), false},
		"runner cannot cancel":     {RunnerResult{Outcome: "canceled"}.Validate(), false},
		"long reason": {
			RunnerResult{Outcome: OutcomeInfraError, Reason: strings.Repeat("x", MaxReasonBytes+1)}.Validate(), false},
	} {
		if (c.err == nil) != c.ok {
			t.Errorf("%s: %v", name, c.err)
		}
		if c.err != nil && CodeOf(c.err) != CodeInvalidArgument {
			t.Errorf("%s: code %s", name, CodeOf(c.err))
		}
	}
	if err := ValidateRunID(NewRunID([16]byte{1, 255})); err != nil {
		t.Error(err)
	}
}

func TestValidateSnapshotPath(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"a.go", "dir/ü b.txt", ".github/ci.yml", ".gitignore", "..a/b",
		"git~x", "git~", "digit~1", "null.go", "com.go", "com10", "console/x", "a b/c.d"} {
		if err := ValidateSnapshotPath(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{
		"", ".", "..", "../a", "a/../b", "/a", "a/", "a//b", "./a", `a\b`, "C:/a", "a:b", "a\x00", "a\nb",
		"git~1/config", "GIT~2", "a/Git~1/x", "NUL", "nul.txt", "a/Con", "aux.go", "COM1", "lpt9.x", "COM¹", "nul .txt", "CONIN$",
		"a.", "a ", "a./b", ".. /x", "x?y", "a|b", "a<b", "a>b", `a"b`, "a*b",
		"\xff", ".git/config", "sub/.GIT/x", ".git./x", ".git", strings.Repeat("a", MaxSnapshotPathBytes+1),
	} {
		if ValidateSnapshotPath(p) == nil {
			t.Errorf("%q was accepted", p)
		}
	}
}

func TestErrors(t *testing.T) {
	t.Parallel()
	for _, c := range []Code{
		CodeInvalidArgument, CodeRequestConflict, CodeNotFound, CodeUnauthorized, CodePolicyDenied,
		CodeSnapshotMissing, CodeSnapshotTooLarge, CodeSnapshotMismatch, CodeArtifactTooLarge,
		CodeRunFinished, CodeHubUnavailable, CodeInternal,
	} {
		if _, ok := httpStatus[c]; !ok {
			t.Errorf("%s has no HTTP status", c)
		}
	}
	if got := Code("NEW").HTTPStatus(); got != 500 {
		t.Errorf("unknown code status = %d", got)
	}
	if got := CodeOf(fmt.Errorf("wrapped: %w", NotFound())); got != CodeNotFound {
		t.Errorf("wrapped code = %s", got)
	}
	if CodeOf(errors.New("x")) != CodeInternal || CodeOf(nil) != "" {
		t.Error("plain or nil error has the wrong code")
	}
	b, _ := json.Marshal(ErrorResponse{*NotFound()})
	if string(b) != `{"error":{"code":"NOT_FOUND","message":"run not found"}}` {
		t.Errorf("wire error = %s", b)
	}
}

func TestSubmitRequestWireIsFlat(t *testing.T) {
	t.Parallel()
	b, _ := json.Marshal(SubmitRequest{RunRequest{"a", "go", "small"}, "d"})
	if string(b) != `{"request_id":"a","template":"go","profile":"small","snapshot_digest":"d"}` {
		t.Errorf("wire = %s", b)
	}
}

func TestPathsMatchRoutes(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	for _, r := range []string{
		RouteSubmit, RouteStatus, RouteResult, RouteCancel,
		RouteUploadSnapshot, RouteRunnerSnapshot, RouteRunnerArtifact, RouteRunnerResult,
	} {
		mux.HandleFunc(r, func(http.ResponseWriter, *http.Request) {})
	}
	for route, path := range map[string]string{
		RouteSubmit:         SubmitPath(),
		RouteStatus:         StatusPath(StatusRequest{testRunID, 5}),
		RouteResult:         ResultPath(ResultRequest{testRunID, "log:5"}),
		RouteCancel:         CancelPath(CancelRequest{testRunID}),
		RouteUploadSnapshot: UploadSnapshotPath(testDigest),
		RouteRunnerSnapshot: RunnerSnapshotPath(testRunID, testDigest),
		RouteRunnerArtifact: RunnerArtifactPath(testRunID, ArtifactLog),
		RouteRunnerResult:   RunnerResultPath(testRunID),
	} {
		method, _, _ := strings.Cut(route, " ")
		req := httptest.NewRequest(method, path, nil)
		if _, got := mux.Handler(req); got != route {
			t.Errorf("%s %s matched %q", method, path, got)
		}
		if route == RouteStatus && req.FormValue(QueryWaitMS) != "5" {
			t.Error("wait_ms was not sent")
		}
		if route == RouteResult && req.FormValue(QueryCursor) != "log:5" {
			t.Error("cursor was not sent")
		}
	}
}

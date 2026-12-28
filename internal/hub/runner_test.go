package hub_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

func (e *env) download(id, digest, token string) *httptest.ResponseRecorder {
	return e.do("GET", contract.RunnerSnapshotPath(id, digest), token, "", nil)
}

func (e *env) putArtifact(id, token string, a contract.Artifact, body string) *httptest.ResponseRecorder {
	return e.do("PUT", contract.RunnerArtifactPath(id, a), token, "", []byte(body))
}

func TestRunnerFinishesARun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.submit("req").RunID
	token := e.runnerToken(id)

	got := e.download(id, digestOf(archive), token)
	if got.Code != http.StatusOK || got.Body.String() != archive {
		t.Fatalf("download = %d %q", got.Code, got.Body)
	}
	log := strings.Repeat("a", contract.MaxPageBytes) + "the end"
	wantNoContent(t, e.putArtifact(id, token, contract.ArtifactLog, "first try"))
	wantNoContent(t, e.putArtifact(id, token, contract.ArtifactLog, log))
	wantNoContent(t, e.putArtifact(id, token, contract.ArtifactJUnit, "<testsuites/>"))
	if r := e.result(id, ""); r.State != contract.StateRunning || r.LogSize != 0 {
		t.Fatalf("unfinished result = %+v", r)
	}
	failed := contract.RunnerResult{
		Outcome:      contract.OutcomeFailed,
		Counts:       contract.Counts{Passed: 1, Failed: 2},
		FirstFailure: &contract.Failure{Test: "TestX", Message: "want 1"},
	}
	wantNoContent(t, e.putResult(id, token, failed))
	// The result alone finished the run, before the allocation exited.
	e.wantState(id, contract.StateFailed)

	r := e.result(id, "")
	if r.FailedTest != "TestX" || r.Counts != failed.Counts || r.LogSize != len(log) || r.JUnitSize != 13 ||
		r.Page == nil || r.Page.Text != "want 1" {
		t.Errorf("result = %+v, page %+v", r, r.Page)
	}
	for cursor, want := range map[string]string{
		"log:0": log[:contract.MaxPageBytes], "log:2048": "the end", "log:9999": "",
		"junit:0": "<testsuites/>", "failure:5": "1",
	} {
		if p := e.result(id, cursor).Page; p == nil || p.Text != want {
			t.Errorf("%s = %+v", cursor, p)
		}
	}

	wantCode(t, e.putResult(id, token, passed), contract.CodeRunFinished)
	wantCode(t, e.putArtifact(id, token, contract.ArtifactLog, "late"), contract.CodeRunFinished)
	wantCode(t, e.download(id, digestOf(archive), token), contract.CodeRunFinished)
}

func TestRunnerInfraError(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.submit("req").RunID
	wantNoContent(t, e.putResult(id, e.runnerToken(id), contract.RunnerResult{
		Outcome: contract.OutcomeInfraError, Reason: "download\nfailed",
	}))
	if s := e.wantState(id, contract.StateInfraError); s.Reason != "download failed" {
		t.Errorf("reason = %q", s.Reason)
	}
	if r := e.result(id, ""); r.Page != nil {
		t.Errorf("page = %+v", r.Page)
	}
}

func TestRunnerCallsBeforeTheHubKnowsTheAllocation(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"dispatched", "recorded"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.upload(e.token, archive)
			e.hub.CrashAt(point)
			id := decode[contract.RunResponse](t, e.trySubmit(e.token, scope, "req"), http.StatusOK).RunID
			if _, alloc := e.child(id); alloc != "" {
				t.Fatal("allocation already recorded")
			}
			token := fakes.Token("alloc-child-1")
			if got := e.download(id, digestOf(archive), token); got.Code != http.StatusOK {
				t.Fatalf("download = %d %s", got.Code, got.Body)
			}
			wantNoContent(t, e.putResult(id, token, passed))
			e.wantState(id, contract.StatePassed)
		})
	}
}

// A token exists, so an allocation does too. While the scheduler does not show
// it yet, the runner is told to try again rather than refused.
func TestRunnerIsAskedToRetryWhileTheAllocationIsUnseen(t *testing.T) {
	t.Parallel()
	for name, point := range map[string]string{"child recorded": "recorded", "answer of the dispatch lost": "dispatched"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.upload(e.token, archive)
			e.hub.CrashAt(point)
			id := decode[contract.RunResponse](t, e.trySubmit(e.token, scope, "req"), http.StatusOK).RunID
			token := fakes.Token("alloc-child-1")

			unseen := true
			e.sched.onObserve = func(_ context.Context, _ string, o *hub.Observation) {
				if unseen {
					o.AllocationID, o.State = "", hub.ChildQueued
				}
			}
			if point == "dispatched" { // the job list does not show the child either
				e.sched.FailNext(fakes.MethodFindChild, hub.ErrChildNotFound)
				wantCode(t, e.download(id, digestOf(archive), token), contract.CodeHubUnavailable)
			}
			wantCode(t, e.download(id, digestOf(archive), token), contract.CodeHubUnavailable)
			unseen = false
			if got := e.download(id, digestOf(archive), token); got.Code != http.StatusOK {
				t.Fatalf("download = %d %s", got.Code, got.Body)
			}
		})
	}
}

func TestRunnerIsLimitedToItsRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	mine := e.submit("one").RunID
	other := e.submit("two").RunID
	e.upload(e.token, "other bytes")
	token := e.runnerToken(mine)

	wantCode(t, e.download(mine, digestOf("other bytes"), token), contract.CodeNotFound)
	wantCode(t, e.download(other, digestOf(archive), token), contract.CodeNotFound)
	wantCode(t, e.putArtifact(other, token, contract.ArtifactLog, "x"), contract.CodeNotFound)
	wantCode(t, e.putResult(other, token, passed), contract.CodeNotFound)
	wantCode(t, e.putResult(contract.NewRunID([16]byte{1}), token, passed), contract.CodeNotFound)
	wantCode(t, e.putArtifact(mine, token, "core", "x"), contract.CodeNotFound)
	// A client credential is not a runner identity, and the reverse.
	wantCode(t, e.putResult(mine, e.token, passed), contract.CodeUnauthorized)
	wantCode(t, e.putResult(mine, "", passed), contract.CodeUnauthorized)
	wantCode(t, e.do("GET", contract.StatusPath(contract.StatusRequest{RunID: mine}), token, scope, nil), contract.CodeUnauthorized)
	wantCode(t, e.putResult(mine, token, contract.RunnerResult{Outcome: contract.OutcomeFailed}), contract.CodeInvalidArgument)

	e.wantState(mine, contract.StateRunning)
	e.wantState(other, contract.StateRunning)
}

func TestArtifactLimits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.submit("req").RunID
	for _, declared := range []bool{true, false} {
		r := e.request("PUT", contract.RunnerArtifactPath(id, contract.ArtifactJUnit), e.runnerToken(id), "",
			io.LimitReader(zeros{}, contract.MaxJUnitBytes+1))
		r.ContentLength = -1
		if declared {
			r.ContentLength = contract.MaxJUnitBytes + 1
		}
		wantCode(t, e.serve(r), contract.CodeArtifactTooLarge)
	}
	wantNoContent(t, e.putResult(id, e.runnerToken(id), passed))
	if r := e.result(id, ""); r.JUnitSize != 0 {
		t.Errorf("a refused upload was stored: %d bytes", r.JUnitSize)
	}
}

// hookReader runs a function when the body is first read.
type hookReader struct {
	hook func()
	r    io.Reader
}

func (h *hookReader) Read(p []byte) (int, error) {
	if h.hook != nil {
		h.hook()
		h.hook = nil
	}
	return h.r.Read(p)
}

func TestRunEndsDuringAnArtifactUpload(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.submit("req").RunID
	token := e.runnerToken(id)
	body := &hookReader{r: bytes.NewReader([]byte("log")), hook: func() { wantNoContent(t, e.putResult(id, token, passed)) }}
	wantCode(t, e.serve(e.request("PUT", contract.RunnerArtifactPath(id, contract.ArtifactLog), token, "", body)), contract.CodeRunFinished)
	if r := e.result(id, ""); r.LogSize != 0 {
		t.Errorf("stored after the end: %d bytes", r.LogSize)
	}
}

func TestCleanup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	old := e.submit("old").RunID
	token := e.runnerToken(old)
	wantNoContent(t, e.putArtifact(old, token, contract.ArtifactLog, "log"))
	wantNoContent(t, e.putResult(old, token, passed))

	e.upload(e.token, "live bytes")
	live := decode[contract.RunResponse](t, e.do("POST", contract.SubmitPath(), e.token, scope,
		submitBody("live", "live bytes")), http.StatusOK).RunID
	wantNoContent(t, e.putArtifact(live, e.runnerToken(live), contract.ArtifactLog, "live log"))

	orphan := filepath.Join(e.dir, "snapshots", "alice", digestOf("orphan"))
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	exists := func(parts ...string) bool {
		_, err := os.Stat(filepath.Join(append([]string{e.dir}, parts...)...))
		return err == nil
	}
	cleanup := func() {
		t.Helper()
		if err := e.hub.Cleanup(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	e.clock.Advance(e.policy.Retention - time.Minute)
	cleanup()
	if !exists("snapshots", "alice", digestOf(archive)) || !exists("runs", old, "log") {
		t.Fatal("removed before the retention ended")
	}
	if exists("snapshots", "alice", digestOf("orphan")) {
		t.Error("orphan kept")
	}

	e.clock.Advance(2 * time.Minute)
	cleanup()
	if exists("snapshots", "alice", digestOf(archive)) || exists("runs", old) {
		t.Error("old files kept")
	}
	if !exists("snapshots", "alice", digestOf("live bytes")) || !exists("runs", live, "log") {
		t.Error("removed files of an unfinished run")
	}
	if r := e.result(old, ""); r.State != contract.StatePassed || r.LogSize != 0 {
		t.Errorf("old result = %+v", r)
	}
	// The run is still known by its request, but its snapshot is not.
	if r := decode[contract.RunResponse](t, e.trySubmit(e.token, scope, "old"), http.StatusOK); r.RunID != old {
		t.Errorf("repeat = %+v", r)
	}
	wantCode(t, e.trySubmit(e.token, scope, "new"), contract.CodeSnapshotMissing)
}

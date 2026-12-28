package hub_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

const (
	scope      = "session:lead"
	otherScope = "pane:worker"
	archive    = "snapshot bytes"
	// replacement is a second allocation of the first child.
	replacement = "alloc-replacement"
)

func digestOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// counting records how often the hub dispatched; the fake itself hides repeats.
type counting struct {
	*fakes.Scheduler
	dispatches, stops atomic.Int32
	// The hooks below are set before the calls they affect.
	onDispatch func()
	onObserve  func(ctx context.Context, childID string, o *hub.Observation)
	ignoreStop bool // Stop is accepted and does nothing
}

func (c *counting) Stop(ctx context.Context, childID string) error {
	c.stops.Add(1)
	if c.ignoreStop {
		return nil
	}
	return c.Scheduler.Stop(ctx, childID)
}

func (c *counting) Observe(ctx context.Context, childID string) (hub.Observation, error) {
	o, err := c.Scheduler.Observe(ctx, childID)
	if c.onObserve != nil && err == nil {
		c.onObserve(ctx, childID, &o)
	}
	return o, err
}

// VerifyRunner also accepts the token of a replacement allocation.
func (c *counting) VerifyRunner(ctx context.Context, token string) (string, error) {
	if token == fakes.Token(replacement) {
		return replacement, nil
	}
	return c.Scheduler.VerifyRunner(ctx, token)
}

func (c *counting) Dispatch(ctx context.Context, d hub.Dispatch) (string, error) {
	c.dispatches.Add(1)
	if c.onDispatch != nil {
		c.onDispatch()
	}
	return c.Scheduler.Dispatch(ctx, d)
}

func defaultPolicy() hub.Policy {
	p, err := hub.ParsePolicy([]byte(`{"templates":["go"],"profiles":["small"],"max_concurrent_per_client":50,"max_queued":50}`))
	if err != nil {
		panic(err)
	}
	return p
}

type env struct {
	t       *testing.T
	dir     string
	policy  hub.Policy
	clock   *fakes.Clock
	sched   *counting
	store   *hub.Store
	hub     *hub.Hub
	handler http.Handler
	token   string // of client "alice"
}

func newEnv(t *testing.T, policy ...hub.Policy) *env {
	t.Helper()
	e := &env{t: t, dir: t.TempDir(), policy: defaultPolicy(), clock: fakes.NewClock(),
		sched: &counting{Scheduler: fakes.NewScheduler()}}
	if len(policy) > 0 {
		e.policy = policy[0]
	}
	e.open()
	t.Cleanup(func() { e.store.Close() })
	e.token = e.addClient("alice")
	return e
}

func (e *env) open() {
	e.t.Helper()
	store, err := hub.OpenStore(e.t.Context(), e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	e.store = store
	e.hub = hub.New(store, e.policy, e.sched, e.clock, slog.New(slog.DiscardHandler))
	e.handler = e.hub.Handler()
}

// restart replaces the hub with a new one over the same data and scheduler.
func (e *env) restart() {
	e.t.Helper()
	if err := e.store.Close(); err != nil {
		e.t.Fatal(err)
	}
	e.open()
}

func (e *env) addClient(name string) string {
	e.t.Helper()
	token, err := e.store.AddClient(e.t.Context(), name)
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

func (e *env) request(method, path, token, scope string, body io.Reader) *http.Request {
	r := httptest.NewRequestWithContext(e.t.Context(), method, path, body)
	if token != "" {
		r.Header.Set(contract.HeaderAuthorization, contract.BearerPrefix+token)
	}
	if scope != "" {
		r.Header.Set(contract.HeaderScope, scope)
	}
	return r
}

func (e *env) serve(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, r)
	return w
}

func (e *env) do(method, path, token, scope string, body []byte) *httptest.ResponseRecorder {
	return e.serve(e.request(method, path, token, scope, bytes.NewReader(body)))
}

// decode requires a status and, for 200, decodes the body.
func decode[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	var v T
	if w.Code != status {
		t.Fatalf("status = %d, want %d: %s", w.Code, status, w.Body)
	}
	if status == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatalf("decode %q: %v", w.Body, err)
		}
	}
	return v
}

func wantCode(t *testing.T, w *httptest.ResponseRecorder, code contract.Code) {
	t.Helper()
	var body contract.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("got %d %q, want %s", w.Code, w.Body, code)
	}
	if w.Code != code.HTTPStatus() || body.Error.Code != code {
		t.Fatalf("got %d %s, want %s", w.Code, w.Body, code)
	}
}

func wantNoContent(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", w.Code, w.Body)
	}
}

func (e *env) upload(token, data string) {
	e.t.Helper()
	wantNoContent(e.t, e.do("PUT", contract.UploadSnapshotPath(digestOf(data)), token, scope, []byte(data)))
}

func submitBody(requestID, data string) []byte {
	b, _ := json.Marshal(contract.SubmitRequest{
		RunRequest:     contract.RunRequest{RequestID: requestID, Template: "go", Profile: "small"},
		SnapshotDigest: digestOf(data),
	})
	return b
}

func (e *env) trySubmit(token, scope, requestID string) *httptest.ResponseRecorder {
	return e.do("POST", contract.SubmitPath(), token, scope, submitBody(requestID, archive))
}

// submit uploads the archive and submits it as alice.
func (e *env) submit(requestID string) contract.RunResponse {
	e.t.Helper()
	e.upload(e.token, archive)
	return decode[contract.RunResponse](e.t, e.trySubmit(e.token, scope, requestID), http.StatusOK)
}

func (e *env) status(id string) contract.StatusResponse {
	e.t.Helper()
	w := e.do("GET", contract.StatusPath(contract.StatusRequest{RunID: id}), e.token, scope, nil)
	return decode[contract.StatusResponse](e.t, w, http.StatusOK)
}

// stateOf reads a state without the owner's credential.
func (e *env) stateOf(id string) contract.State {
	e.t.Helper()
	state, err := e.hub.State(e.t.Context(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return state
}

func (e *env) wantState(id string, want contract.State) contract.StatusResponse {
	e.t.Helper()
	s := e.status(id)
	if s.State != want {
		e.t.Fatalf("state = %s (%s), want %s", s.State, s.Reason, want)
	}
	return s
}

func (e *env) cancel(id string) contract.CancelResponse {
	e.t.Helper()
	w := e.do("POST", contract.CancelPath(contract.CancelRequest{RunID: id}), e.token, scope, nil)
	return decode[contract.CancelResponse](e.t, w, http.StatusOK)
}

func (e *env) result(id, cursor string) contract.ResultResponse {
	e.t.Helper()
	w := e.do("GET", contract.ResultPath(contract.ResultRequest{RunID: id, Cursor: cursor}), e.token, scope, nil)
	return decode[contract.ResultResponse](e.t, w, http.StatusOK)
}

func (e *env) child(id string) (childID, allocationID string) {
	e.t.Helper()
	childID, allocationID, err := e.hub.Child(e.t.Context(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return childID, allocationID
}

// runnerToken is the identity of the run's allocation.
func (e *env) runnerToken(id string) string {
	e.t.Helper()
	_, alloc := e.child(id)
	return fakes.Token(alloc)
}

func (e *env) putResult(id, token string, r contract.RunnerResult) *httptest.ResponseRecorder {
	b, _ := json.Marshal(r)
	return e.do("PUT", contract.RunnerResultPath(id), token, "", b)
}

var passed = contract.RunnerResult{Outcome: contract.OutcomePassed, Counts: contract.Counts{Passed: 3}}

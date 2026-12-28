package nomad_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
	"github.com/lspaya05/nomad-mcp/internal/nomad"
)

const (
	runID   = "r-0123456789abcdef0123456789abcdef"
	childID = "go-small/dispatch-1700000000-abcdef12"
)

// fakeNomad answers the parts of the HTTP API the adapter uses.
type fakeNomad struct {
	*httptest.Server

	mu       sync.Mutex
	requests []string
	// reply answers a request by "METHOD path". A missing key is a 404.
	reply map[string]func(w http.ResponseWriter, r *http.Request)
}

func newFake(t *testing.T) *fakeNomad {
	f := &fakeNomad{reply: map[string]func(http.ResponseWriter, *http.Request){}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		f.mu.Lock()
		f.requests = append(f.requests, key)
		h := f.reply[key]
		f.mu.Unlock()
		if r.URL.Path != "/.well-known/jwks.json" {
			if got := r.URL.Query().Get("namespace"); got != "pane-cluster" {
				t.Errorf("%s: namespace %q", key, got)
			}
			if r.Header.Get("X-Nomad-Token") != "hub-token" {
				t.Errorf("%s: no token", key)
			}
		}
		if h == nil {
			http.Error(w, "job not found", http.StatusNotFound)
			return
		}
		// The api client requires these on reads.
		w.Header().Set("X-Nomad-Index", "1")
		w.Header().Set("X-Nomad-LastContact", "0")
		w.Header().Set("X-Nomad-KnownLeader", "true")
		h(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeNomad) on(key string, h func(http.ResponseWriter, *http.Request)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reply[key] = h
}

func (f *fakeNomad) json(key string, v any) {
	f.on(key, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(v) })
}

func (f *fakeNomad) fail(key string, status int, body string) {
	f.on(key, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
}

func (f *fakeNomad) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *fakeNomad) scheduler(t *testing.T, clock *fakes.Clock) *nomad.Scheduler {
	t.Helper()
	s, err := nomad.New(nomad.Config{Address: f.URL, Token: "hub-token", HubURL: "https://hub.example:8444", Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const (
	dispatchKey = "PUT /v1/job/go-small/dispatch"
	listKey     = "GET /v1/jobs"
)

type m = map[string]any

func stub(id, parent, run string, created int) m {
	return m{"ID": id, "ParentID": parent, "CreateIndex": created, "Meta": m{"run_id": run}}
}

var dispatch = hub.Dispatch{RunID: runID, Template: "go", Profile: "small", SnapshotDigest: strings.Repeat("ab", 32)}

func TestDispatch(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	var calls int
	f.on(dispatchKey, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Meta    map[string]string
			Payload []byte
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		want := m{"run_id": runID, "digest": dispatch.SnapshotDigest, "hub_url": "https://hub.example:8444"}
		if len(body.Meta) != len(want) || len(body.Payload) != 0 {
			t.Errorf("sent %v", body)
		}
		for k, v := range want {
			if body.Meta[k] != v {
				t.Errorf("meta %s = %q", k, body.Meta[k])
			}
		}
		if got := r.URL.Query().Get("idempotency_token"); got != runID {
			t.Errorf("idempotency token %q", got)
		}
		// A repeated dispatch names the child and carries no evaluation.
		res := m{"DispatchedJobID": childID, "JobCreateIndex": 42}
		if calls++; calls == 1 {
			res["EvalID"] = "eval-1"
		}
		_ = json.NewEncoder(w).Encode(res)
	})
	f.on("GET /v1/job/"+childID, func(w http.ResponseWriter, r *http.Request) {
		// The read must not be answered from before the dispatch.
		if q := r.URL.Query(); q.Get("index") != "41" || q.Get("wait") == "" || q.Has("stale") {
			t.Errorf("confirming query %v", q)
		}
		_ = json.NewEncoder(w).Encode(m{"ID": childID})
	})
	s := f.scheduler(t, fakes.NewClock())
	for range 2 {
		if got, err := s.Dispatch(t.Context(), dispatch); got != childID || err != nil {
			t.Fatalf("got %q, %v", got, err)
		}
	}
}

// Of two concurrent dispatches Nomad stores one child and names both.
func TestDispatchNamingAChildThatIsNotThere(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"dropped":      {404, "job not found"},
		"unreadable":   {500, "No cluster leader"},
		"read refused": {403, "Permission denied"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			f.json(dispatchKey, m{"DispatchedJobID": childID, "JobCreateIndex": 42})
			f.fail("GET /v1/job/"+childID, c.status, c.body)
			got, err := f.scheduler(t, fakes.NewClock()).Dispatch(t.Context(), dispatch)
			// Unknown: a child may exist under another ID.
			if got != "" || err == nil || errors.Is(err, hub.ErrDispatchRejected) || errors.Is(err, hub.ErrChildNotFound) {
				t.Errorf("got %q, %v", got, err)
			}
		})
	}
}

func TestDispatchLostResponse(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.on(dispatchKey, func(http.ResponseWriter, *http.Request) {
		// The child exists, and the connection drops before the answer.
		f.json(listKey, []m{stub(childID, "go-small", runID, 5)})
		panic(http.ErrAbortHandler)
	})
	s := f.scheduler(t, fakes.NewClock())
	_, err := s.Dispatch(t.Context(), dispatch)
	if err == nil || errors.Is(err, hub.ErrDispatchRejected) {
		t.Fatalf("a lost response must be unknown, got %v", err)
	}
	if got, err := s.FindChild(t.Context(), runID); got != childID || err != nil {
		t.Fatalf("FindChild: %q, %v", got, err)
	}
}

func TestDispatchRefusals(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		status   int
		body     string
		children []m
		listFail bool
		child    string
		rejected bool
	}{
		"no such job":      {500, "parameterized job not found", nil, false, "", true},
		"stopped parent":   {500, `rpc error: Specified job "go-small" is stopped`, nil, false, "", true},
		"missing metadata": {500, "Dispatch did not provide required meta keys: [x]", nil, false, "", true},
		"permission":       {403, "Permission denied", nil, false, "", true},
		"no leader":        {500, "No cluster leader", nil, false, "", false},
		"server error":     {500, "rpc error: leadership lost while committing log", nil, false, "", false},
		"bad gateway":      {502, "parameterized job not found", nil, false, "", false},
		// The parent was stopped after this run was first dispatched.
		"child from before":  {500, `Specified job "go-small" is stopped`, []m{stub(childID, "go-small", runID, 5)}, false, childID, false},
		"cannot look for it": {403, "Permission denied", nil, true, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			f.fail(dispatchKey, c.status, c.body)
			if c.listFail {
				f.fail(listKey, 403, "Permission denied")
			} else {
				f.json(listKey, c.children)
			}
			got, err := f.scheduler(t, fakes.NewClock()).Dispatch(t.Context(), dispatch)
			if got != c.child || (err == nil) != (c.child != "") || errors.Is(err, hub.ErrDispatchRejected) != c.rejected {
				t.Errorf("got %q, %v", got, err)
			}
		})
	}
}

func TestFindChildPaginates(t *testing.T) {
	t.Parallel()
	pages := map[string][]m{
		"": {
			stub("go-small", "", "", 1),
			stub("go-small/dispatch-other", "go-small", runID+"0", 2),
			stub("not-a-child", "", runID, 3),
		},
		"page2": {stub("go-large/dispatch-younger", "go-large", runID, 9)},
		"page3": {stub(childID, "go-small", runID, 4)},
	}
	for name, c := range map[string]struct {
		next map[string]string
		run  string
		want string
		err  error // nil with an empty want means any error
	}{
		"exact match on the last page": {map[string]string{"": "page2", "page2": "page3"}, runID, childID, nil},
		"absent":                       {map[string]string{"": "page2", "page2": "page3"}, "r-" + strings.Repeat("f", 32), "", hub.ErrChildNotFound},
		"a stuck token ends":           {map[string]string{"": "page2", "page2": "page2"}, runID, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			f.on(listKey, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("meta") != "true" || q.Get("per_page") == "" {
					t.Errorf("query %v", q)
				}
				token := q.Get("next_token")
				w.Header().Set("X-Nomad-NextToken", c.next[token])
				_ = json.NewEncoder(w).Encode(pages[token])
			})
			got, err := f.scheduler(t, fakes.NewClock()).FindChild(t.Context(), c.run)
			if got != c.want || (err == nil) != (c.want != "") || (c.err != nil && !errors.Is(err, c.err)) {
				t.Errorf("got %q, %v", got, err)
			}
		})
	}
}

func alloc(id, status string, index int, events ...m) m {
	task := map[string]string{"pending": "pending", "running": "running", "unknown": "running"}[status]
	if task == "" {
		task = "dead"
	}
	return withTask(task, m{"ID": id, "ClientStatus": status, "CreateIndex": index}, events...)
}

func withTask(state string, a m, events ...m) m {
	a["TaskStates"] = m{"runner": m{"State": state, "Events": events}}
	return a
}

func eval(status string, index int, failed m) m {
	return m{"ID": "eval-" + strconv.Itoa(index), "Status": status, "ModifyIndex": index, "FailedTGAllocs": failed}
}

func TestObserve(t *testing.T) {
	t.Parallel()
	live := m{"Status": "running"}
	stopped := m{"Status": "dead", "Stop": true}
	full := m{"test": m{"NodesEvaluated": 2, "DimensionExhausted": m{"memory": 1}, "ConstraintFiltered": m{"missing drivers": 1}}}
	terminated := func(code int, oom string) m {
		return m{"Type": "Terminated", "ExitCode": code, "Details": m{"oom_killed": oom}}
	}
	timedOut := alloc("a", "complete", 1)
	timedOut["ClientDescription"] = "allocation exceeded max_run_duration"

	for name, c := range map[string]struct {
		job    m
		evals  []m
		allocs []m
		state  hub.ChildState
		alloc  string
		reason string
	}{
		"just dispatched": {job: m{"Status": "pending"}, evals: []m{eval("pending", 1, nil)}, state: "queued"},
		"no capacity": {job: live, evals: []m{eval("complete", 2, full), eval("blocked", 3, nil)}, state: "queued",
			reason: "no capacity: memory exhausted on 1 node(s); 1 node(s) filtered by missing drivers"},
		"newest placement failure": {job: live, state: "queued", reason: "no capacity: no eligible node",
			evals: []m{eval("complete", 2, full), eval("blocked", 7, m{"test": m{"NodesEvaluated": 0}})}},
		"placed, not started": {job: live, allocs: []m{alloc("a", "pending", 1)}, state: "queued", alloc: "a"},
		"running":             {job: live, allocs: []m{alloc("a", "running", 1)}, state: "running", alloc: "a"},
		"exited":              {job: live, allocs: []m{alloc("a", "complete", 1, terminated(0, "false"))}, state: "exited", alloc: "a"},
		"exit code": {job: live, allocs: []m{alloc("a", "failed", 1, terminated(1, "false"))}, state: "exited", alloc: "a",
			reason: "the runner exited with code 1"},
		"out of memory": {job: live, allocs: []m{alloc("a", "failed", 1, terminated(137, "true"))}, state: "exited", alloc: "a",
			reason: "the runner was killed: out of memory"},
		"image pull": {job: live, state: "exited", alloc: "a", reason: "image pull failed: Failed to pull `x@sha256:1`: denied",
			allocs: []m{alloc("a", "failed", 1, m{"Type": "Driver Failure", "DisplayMessage": "Failed to pull `x@sha256:1`:\ndenied"})}},
		"driver failure": {job: live, state: "exited", alloc: "a", reason: "driver failed: no daemon",
			allocs: []m{alloc("a", "failed", 1, m{"Type": "Driver Failure", "DriverError": "no daemon"})}},
		"setup failure": {job: live, state: "exited", alloc: "a", reason: "setup failed: no disk",
			allocs: []m{alloc("a", "failed", 1, m{"Type": "Setup Failure", "SetupError": "no disk"})}},
		"run timeout":         {job: live, allocs: []m{timedOut}, state: "exited", alloc: "a", reason: "the run exceeded its time limit"},
		"disconnected":        {job: stopped, allocs: []m{alloc("a", "unknown", 1)}, state: "disconnected", alloc: "a"},
		"lost":                {job: live, allocs: []m{alloc("a", "lost", 1)}, state: "lost", alloc: "a", reason: "the worker was lost"},
		"unrecognized status": {job: live, allocs: []m{alloc("a", "new", 1)}, state: "disconnected", alloc: "a"},
		"a running replacement wins over an exit": {job: live, state: "running", alloc: "b",
			allocs: []m{alloc("a", "complete", 1), alloc("b", "running", 2)}},
		"a pending replacement does not hide a loss": {job: live, state: "lost", alloc: "a", reason: "the worker was lost",
			allocs: []m{alloc("a", "lost", 1), alloc("b", "pending", 2)}},
		"a running replacement does not hide a loss": {job: live, state: "lost", alloc: "a", reason: "the worker was lost",
			allocs: []m{alloc("b", "running", 2), alloc("a", "lost", 1)}},
		"the first of two losses": {job: live, state: "lost", alloc: "a", reason: "the worker was lost",
			allocs: []m{alloc("b", "lost", 2), alloc("a", "lost", 1), alloc("c", "running", 3)}},
		"complete while the task still runs": {job: live, state: "running", alloc: "a",
			allocs: []m{withTask("running", alloc("a", "complete", 1))}},
		"failed while the task is pending": {job: live, state: "running", alloc: "a",
			allocs: []m{withTask("pending", alloc("a", "failed", 1))}},
		"a task still running outweighs a newer exit": {job: live, state: "running", alloc: "a",
			allocs: []m{withTask("running", alloc("a", "complete", 1)), alloc("b", "complete", 2)}},
		"a lost one is not hidden by an exit": {job: live, state: "lost", alloc: "a", reason: "the worker was lost",
			allocs: []m{alloc("a", "lost", 1), alloc("b", "complete", 2)}},
		"newest of equals": {job: live, state: "exited", alloc: "b",
			allocs: []m{alloc("b", "complete", 2), alloc("a", "complete", 1)}},
		"stopped before placement": {job: stopped, evals: []m{eval("complete", 2, full), eval("canceled", 3, nil)},
			state: "exited", reason: "stopped before it started"},
		"stop not yet processed": {job: stopped, evals: []m{eval("pending", 4, nil)}, state: "queued"},
		"dead with nothing left": {job: m{"Status": "dead"}, evals: []m{eval("complete", 2, nil)}, state: "exited",
			reason: "nomad holds no allocation for the job"},
		"dead but blocked": {job: m{"Status": "dead"}, evals: []m{eval("blocked", 2, nil)}, state: "queued"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			f.json("GET /v1/job/"+childID, c.job)
			f.json("GET /v1/job/"+childID+"/evaluations", c.evals)
			f.json("GET /v1/job/"+childID+"/allocations", c.allocs)
			got, err := f.scheduler(t, fakes.NewClock()).Observe(t.Context(), childID)
			want := hub.Observation{ChildJobID: childID, AllocationID: c.alloc, State: c.state, Reason: c.reason}
			if err != nil || got != want {
				t.Errorf("got %+v, %v\nwant %+v", got, err, want)
			}
		})
	}
}

func TestObserveBoundsTheReason(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.json("GET /v1/job/"+childID, m{})
	f.json("GET /v1/job/"+childID+"/evaluations", []m{})
	f.json("GET /v1/job/"+childID+"/allocations", []m{alloc("a", "failed", 1,
		m{"Type": "Driver Failure", "DisplayMessage": strings.Repeat("long\n", 500)})})
	got, err := f.scheduler(t, fakes.NewClock()).Observe(t.Context(), childID)
	if err != nil || len(got.Reason) > contract.MaxReasonBytes || strings.Contains(got.Reason, "\n") {
		t.Errorf("%q, %v", got.Reason, err)
	}
}

func TestMissingChildAndErrors(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	s := f.scheduler(t, fakes.NewClock())
	if _, err := s.Observe(t.Context(), childID); !errors.Is(err, hub.ErrChildNotFound) {
		t.Errorf("Observe: %v", err)
	}
	if err := s.Stop(t.Context(), childID); !errors.Is(err, hub.ErrChildNotFound) {
		t.Errorf("Stop: %v", err)
	}
	f.fail("GET /v1/job/"+childID, 500, "No cluster leader")
	if _, err := s.Observe(t.Context(), childID); err == nil || errors.Is(err, hub.ErrChildNotFound) {
		t.Errorf("an outage must be unknown: %v", err)
	}
	f.json("GET /v1/job/"+childID, m{})
	f.fail("GET /v1/job/"+childID+"/evaluations", 500, "boom")
	if _, err := s.Observe(t.Context(), childID); err == nil {
		t.Error("a failed read must not look like a state")
	}
}

func TestStopDoesNotPurge(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.json("GET /v1/job/"+childID, m{"Stop": true})
	f.on("DELETE /v1/job/"+childID, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("purge"); got != "false" {
			t.Errorf("purge=%q", got)
		}
		_ = json.NewEncoder(w).Encode(m{"EvalID": "e"})
	})
	s := f.scheduler(t, fakes.NewClock())
	for range 2 { // stopping a stopped child succeeds
		if err := s.Stop(t.Context(), childID); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Contains(f.seen(), "DELETE /v1/job/"+childID) {
		t.Errorf("requests %v", f.seen())
	}
}

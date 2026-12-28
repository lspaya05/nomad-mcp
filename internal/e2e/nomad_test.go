package e2e_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/fakes"
)

// fakeNomad is a Nomad server with one namespace that keeps its jobs. The test
// plays the scheduler and the worker: it places and ends allocations. The static
// fake in internal/nomad answers fixed replies, so it cannot serve here.
type fakeNomad struct {
	*httptest.Server
	clock *fakes.Clock
	key   *rsa.PrivateKey

	mu         sync.Mutex
	jobs       []*job // children, oldest first
	dispatches int
	index      int
	// Set before the calls they affect.
	noCapacity   bool
	loseDispatch bool // the child is stored and the answer never arrives
}

type job struct {
	ID, Parent, token string
	Meta              map[string]string
	created           int
	stopped           bool
	allocs            []*allocation
}

type allocation struct {
	id, status string
	created    int
	exitCode   int
}

var signingKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

const nomadToken = "hub-nomad-token"

func newNomad(t *testing.T, clock *fakes.Clock) *fakeNomad {
	f := &fakeNomad{clock: clock, key: signingKey(), index: 10}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

type obj = map[string]any

func (f *fakeNomad) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("X-Nomad-Index", fmt.Sprint(f.index))
	w.Header().Set("X-Nomad-LastContact", "0")
	w.Header().Set("X-Nomad-KnownLeader", "true")
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }

	if r.URL.Path == "/.well-known/jwks.json" {
		enc := base64.RawURLEncoding.EncodeToString
		answer(obj{"keys": []obj{{"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
			"n": enc(f.key.N.Bytes()), "e": enc(big.NewInt(int64(f.key.E)).Bytes())}}})
		return
	}
	if r.Header.Get("X-Nomad-Token") != nomadToken || r.URL.Query().Get("namespace") != "pane-cluster" {
		http.Error(w, "Permission denied", http.StatusForbidden)
		return
	}
	if r.URL.Path == "/v1/jobs" {
		list := []obj{}
		for _, j := range f.jobs {
			list = append(list, obj{"ID": j.ID, "ParentID": j.Parent, "CreateIndex": j.created, "Meta": j.Meta})
		}
		answer(list)
		return
	}
	id, ok := strings.CutPrefix(r.URL.Path, "/v1/job/")
	if parent, dispatch := strings.CutSuffix(id, "/dispatch"); ok && dispatch {
		f.dispatch(w, r, parent)
		return
	}
	id, evaluations := strings.CutSuffix(id, "/evaluations")
	id, allocations := strings.CutSuffix(id, "/allocations")
	n := slices.IndexFunc(f.jobs, func(j *job) bool { return j.ID == id })
	if n < 0 {
		http.Error(w, "job not found", http.StatusNotFound)
		return
	}
	j := f.jobs[n]
	switch {
	case evaluations:
		e := obj{"ID": "eval", "Status": "complete", "ModifyIndex": j.created}
		if f.noCapacity && len(j.allocs) == 0 {
			e["Status"] = "blocked"
			e["FailedTGAllocs"] = obj{"test": obj{"NodesEvaluated": 1, "DimensionExhausted": obj{"memory": 1}}}
		}
		answer([]obj{e})
	case allocations:
		list := []obj{}
		for _, a := range j.allocs {
			task := "dead"
			if a.status == "running" {
				task = "running"
			}
			list = append(list, obj{"ID": a.id, "ClientStatus": a.status, "CreateIndex": a.created,
				"TaskStates": obj{"runner": obj{"State": task, "Events": []obj{{"Type": "Terminated", "ExitCode": a.exitCode}}}}})
		}
		answer(list)
	case r.Method == http.MethodDelete:
		j.stopped = true
		answer(obj{"EvalID": "stop"})
	default:
		status := "running"
		if j.stopped {
			status = "dead"
		}
		answer(obj{"ID": j.ID, "Stop": j.stopped, "Status": status})
	}
}

func (f *fakeNomad) dispatch(w http.ResponseWriter, r *http.Request, parent string) {
	var body struct{ Meta map[string]string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.dispatches++
	token := r.URL.Query().Get("idempotency_token")
	n := slices.IndexFunc(f.jobs, func(j *job) bool { return j.token == token })
	if n < 0 {
		f.index++
		n = len(f.jobs)
		f.jobs = append(f.jobs, &job{ID: fmt.Sprintf("%s/dispatch-%d", parent, n+1), Parent: parent,
			token: token, Meta: maps.Clone(body.Meta), created: f.index})
	}
	if f.loseDispatch {
		f.loseDispatch = false
		panic(http.ErrAbortHandler)
	}
	_ = json.NewEncoder(w).Encode(obj{"DispatchedJobID": f.jobs[n].ID, "JobCreateIndex": f.jobs[n].created})
}

// counts returns how many children exist and how often dispatch was called.
func (f *fakeNomad) counts() (children, dispatches int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.jobs), f.dispatches
}

// child is the only job of a run.
func (f *fakeNomad) child(t *testing.T, runID string) *job {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, j := range f.jobs {
		if j.Meta["run_id"] == runID {
			return j
		}
	}
	t.Fatalf("no job for %s", runID)
	return nil
}

// place starts another allocation of a job.
func (f *fakeNomad) place(j *job) *allocation {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.index++
	a := &allocation{id: fmt.Sprintf("alloc-%d", f.index), status: "running", created: f.index}
	j.allocs = append(j.allocs, a)
	return a
}

func (f *fakeNomad) set(a *allocation, status string, exitCode int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a.status, a.exitCode = status, exitCode
}

func (f *fakeNomad) stopped(j *job) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return j.stopped
}

// identity is the workload token Nomad would write for an allocation.
func (f *fakeNomad) identity(a *allocation) string {
	enc := base64.RawURLEncoding.EncodeToString
	now := f.clock.Now()
	header, _ := json.Marshal(obj{"alg": "RS256", "kid": "k1"})
	claims, _ := json.Marshal(obj{"aud": "pane-cluster-hub", "nomad_namespace": "pane-cluster", "nomad_allocation_id": a.id,
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	signed := enc(header) + "." + enc(claims)
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, digest[:])
	if err != nil {
		panic(err)
	}
	return signed + "." + enc(sig)
}

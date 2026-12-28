// Package e2e_test runs the whole flow in one process on loopback: MCP server,
// HTTP client, hub with SQLite, Nomad adapter, a fake Nomad and the runner.
package e2e_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lspaya05/nomad-mcp/internal/bridge"
	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
	"github.com/lspaya05/nomad-mcp/internal/nomad"
	"github.com/lspaya05/nomad-mcp/internal/runner"
)

// The test binary stands in for the go command when fakeGoEnv is set. The file
// "verdict" of the snapshot it runs in decides what happens.
const (
	fakeGoEnv = "E2E_FAKE_GO"
	holdEnv   = "E2E_FAKE_GO_HOLD" // a URL to wait on first
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeGoEnv) != "" {
		os.Exit(fakeGo())
	}
	os.Exit(m.Run())
}

// failureOutput is far longer than a reply, with characters that grow in JSON.
var failureOutput = strings.Repeat("    a_test.go:5: <got> & \"want\"\n", 400)

func fakeGo() int {
	if url := os.Getenv(holdEnv); url != "" {
		res, err := http.Get(url)
		if err != nil {
			return 90
		}
		res.Body.Close()
	}
	verdict, err := os.ReadFile("verdict")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 91
	}
	ev := func(action, test, output string) {
		b, _ := json.Marshal(obj{"Action": action, "Package": "x/a", "Test": test, "Output": output})
		fmt.Println(string(b))
	}
	switch strings.TrimSpace(string(verdict)) {
	case "pass":
		ev("run", "TestOne", "")
		ev("pass", "TestOne", "")
		ev("pass", "", "")
		return 0
	case "fail":
		name := "TestTwo/" + strings.Repeat("<long>", 60)
		ev("run", name, "")
		ev("output", name, failureOutput)
		ev("fail", name, "")
		ev("fail", "", "")
		return 1
	}
	fmt.Fprintln(os.Stderr, "go: cannot find the toolchain")
	return 2
}

// stack is one hub with its Nomad. The hub's URL survives a restart.
type stack struct {
	t      *testing.T
	ctx    context.Context
	dir    string
	clock  *fakes.Clock
	nomad  *fakeNomad
	server *httptest.Server
	policy hub.Policy

	handler atomic.Pointer[http.Handler]
	store   *hub.Store
	hub     *hub.Hub

	// dropResult handles the next runner result and loses the answer.
	dropResult    atomic.Bool
	resultUploads atomic.Int32
}

func newStack(t *testing.T) *stack {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // only a hang gets there
	t.Cleanup(cancel)
	clock := fakes.NewClock()
	policy, err := hub.ParsePolicy([]byte(`{"templates":["go"],"profiles":["small","large"],"max_concurrent_per_client":4,"max_queued":4}`))
	if err != nil {
		t.Fatal(err)
	}
	s := &stack{t: t, ctx: ctx, dir: t.TempDir(), clock: clock, nomad: newNomad(t, clock), policy: policy}
	serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := *s.handler.Load()
		if strings.HasSuffix(r.URL.Path, "/result") && r.Method == http.MethodPut {
			s.resultUploads.Add(1)
			if s.dropResult.CompareAndSwap(true, false) {
				h.ServeHTTP(httptest.NewRecorder(), r)
				panic(http.ErrAbortHandler)
			}
		}
		h.ServeHTTP(w, r)
	})
	// The server and its timeouts are the ones "hub serve" uses.
	s.server = httptest.NewUnstartedServer(serve)
	s.server.Config = hub.NewServer("", serve)
	s.server.Start()
	s.boot()
	t.Cleanup(func() { s.store.Close() })
	t.Cleanup(s.server.Close) // before the store closes
	return s
}

func (s *stack) boot() {
	s.t.Helper()
	store, err := hub.OpenStore(s.ctx, s.dir)
	if err != nil {
		s.t.Fatal(err)
	}
	sched, err := nomad.New(nomad.Config{Address: s.nomad.URL, Token: nomadToken, HubURL: s.server.URL, Clock: s.clock})
	if err != nil {
		s.t.Fatal(err)
	}
	s.store, s.hub = store, hub.New(store, s.policy, sched, s.clock, slog.New(slog.DiscardHandler))
	h := s.hub.Handler()
	s.handler.Store(&h)
}

// restart replaces the hub with a new one over the same data.
func (s *stack) restart() {
	s.t.Helper()
	if err := s.store.Close(); err != nil {
		s.t.Fatal(err)
	}
	s.boot()
}

// tick is one pass of the hub's run driver.
func (s *stack) tick() { s.hub.Reconcile(s.ctx) }

// agent is an MCP client of one bridge, talking JSON-RPC line by line so that
// replies are measured as they are sent.
type agent struct {
	t    *testing.T
	in   io.Writer
	out  *bufio.Reader
	id   int
	tree string
}

// worktree commits a file that says verdict.
func worktree(t *testing.T, verdict string) string {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, "go.mod", "module x\n")
	write(t, dir, "verdict", verdict)
	write(t, dir, "server.key", "left out of the snapshot")
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "go.mod", "verdict"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-qm", "first"},
	} {
		if out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// client registers a credential with the hub.
func (s *stack) client(name string) string {
	s.t.Helper()
	token, err := s.store.AddClient(s.ctx, name)
	if err != nil {
		s.t.Fatal(err)
	}
	return token
}

// agent starts a bridge for a worktree and initializes an MCP session with it.
func (s *stack) agent(token string, scope contract.Scope, tree string) *agent {
	s.t.Helper()
	client, err := bridge.NewHTTPClient(s.server.URL, token, scope, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	server := &bridge.Server{Hub: client, Snapshots: bridge.NewSnapshotBuilder(tree), Log: slog.New(slog.DiscardHandler)}
	a := connect(s.t, s.ctx, server)
	a.tree = tree
	return a
}

// connect starts a bridge's MCP server and initializes a session with it.
func connect(t *testing.T, parent context.Context, server *bridge.Server) *agent {
	t.Helper()
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.MCP(ctx).Run(ctx, &mcp.IOTransport{Reader: serverIn, Writer: serverOut})
	}()
	t.Cleanup(func() {
		cancel()
		_ = clientOut.Close()
		_ = clientIn.Close()
		<-done
	})
	a := &agent{t: t, in: clientOut, out: bufio.NewReader(clientIn)}
	// The newest version an SDK client would ask for.
	a.request("initialize", obj{"protocolVersion": mcp.SupportedProtocolVersions()[0], "capabilities": obj{},
		"clientInfo": obj{"name": "e2e", "version": "1"}})
	a.send(obj{"method": "notifications/initialized"})
	return a
}

func (a *agent) send(message obj) {
	a.t.Helper()
	message["jsonrpc"] = "2.0"
	b, err := json.Marshal(message)
	if err != nil {
		a.t.Fatal(err)
	}
	if _, err := a.in.Write(append(b, '\n')); err != nil {
		a.t.Fatal(err)
	}
}

// request returns the result exactly as it was on the wire.
func (a *agent) request(method string, params obj) json.RawMessage {
	a.t.Helper()
	a.id++
	a.send(obj{"id": a.id, "method": method, "params": params})
	line, err := a.out.ReadBytes('\n')
	if err != nil {
		a.t.Fatal(err)
	}
	var res struct {
		ID     int
		Result json.RawMessage
		Error  json.RawMessage
	}
	if err := json.Unmarshal(line, &res); err != nil || res.ID != a.id || res.Result == nil {
		a.t.Fatalf("%s: %s", method, line)
	}
	return res.Result
}

// call runs a tool and checks the reply's shape and size.
func (a *agent) call(tool string, args obj) (text string, isError bool) {
	a.t.Helper()
	raw := a.request("tools/call", obj{"name": tool, "arguments": args})
	var res struct {
		Content []struct{ Type, Text string }
		IsError bool
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &res); err != nil || json.Unmarshal(raw, &fields) != nil {
		a.t.Fatalf("%s: %s", tool, raw)
	}
	delete(fields, "content")
	delete(fields, "isError")
	if len(res.Content) != 1 || res.Content[0].Type != "text" || len(fields) != 0 {
		a.t.Fatalf("%s: a reply is one text item and nothing else: %s", tool, raw)
	}
	text = res.Content[0].Text
	limit := contract.MaxStatusReply
	switch {
	case res.IsError:
	case tool == contract.ToolRun || tool == contract.ToolCancel:
		limit = contract.MaxAckReply
	// A passed or canceled run is as short as a status until a page is asked for.
	case tool == contract.ToolResult && (args["cursor"] != nil ||
		!strings.Contains(text, " passed\n") && !strings.Contains(text, " canceled")):
		limit = contract.MaxFailureReply
	}
	if len(raw) > limit {
		a.t.Errorf("%s: %d bytes on the wire, over %d: %s", tool, len(raw), limit, raw)
	}
	return text, res.IsError
}

var runIDs = regexp.MustCompile(`r-[0-9a-f]{32}`)

// run starts a run and returns its ID and the reply.
func (a *agent) run(requestID string) (id, reply string) {
	a.t.Helper()
	reply, isError := a.call(contract.ToolRun, obj{"request_id": requestID, "template": "go", "profile": "small"})
	if isError {
		a.t.Fatalf("run: %s", reply)
	}
	return runIDs.FindString(reply), reply
}

func (a *agent) wantStatus(id string, state contract.State, parts ...string) {
	a.t.Helper()
	text, _ := a.call(contract.ToolStatus, obj{"run_id": id})
	if !strings.HasPrefix(text, "run "+id+" "+string(state)+" ") {
		a.t.Fatalf("status = %q, want %s", text, state)
	}
	for _, p := range parts {
		if !strings.Contains(text, p) {
			a.t.Errorf("status %q does not say %q", text, p)
		}
	}
}

// container is one run of the runner for an allocation.
type container struct {
	stop context.CancelFunc // the stop signal
	done chan error
	held chan struct{} // closed once the tests are waiting
	free func()        // lets them go on
}

// start runs the runner as the Go job would. With hold, the tests wait for free.
func (s *stack) start(j *job, a *allocation, hold bool) *container {
	s.t.Helper()
	return s.launch(j, a, hold, fakes.NewClock())
}

// startWithClock runs a runner whose retry waits the test controls.
func (s *stack) startWithClock(j *job, a *allocation, clock *fakes.Clock) <-chan error {
	s.t.Helper()
	return s.launch(j, a, false, clock).done
}

func (s *stack) launch(j *job, a *allocation, hold bool, clock *fakes.Clock) *container {
	s.t.Helper()
	token := filepath.Join(s.t.TempDir(), "nomad_hub.jwt")
	if err := os.WriteFile(token, []byte(s.nomad.identity(a)), 0o600); err != nil {
		s.t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		s.t.Fatal(err)
	}
	ctx, stop := context.WithCancel(s.ctx)
	c := &container{stop: stop, done: make(chan error, 1), held: make(chan struct{})}
	release := make(chan struct{})
	c.free = sync.OnceFunc(func() { close(release) })
	env := append(os.Environ(), fakeGoEnv+"=1")
	if hold {
		var once sync.Once
		wait := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			once.Do(func() { close(c.held) })
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		s.t.Cleanup(wait.Close)
		s.t.Cleanup(c.free)
		env = append(env, holdEnv+"="+wait.URL)
	}
	cfg := runner.Config{
		HubURL: j.Meta["hub_url"], RunID: j.Meta["run_id"], Digest: j.Meta["digest"],
		TokenFile: token, Timeout: time.Hour, Go: self, Env: env, TempDir: s.t.TempDir(), Clock: clock,
	}
	go func() { c.done <- runner.Run(ctx, cfg) }()
	s.t.Cleanup(stop)
	return c
}

func (s *stack) awaitHeld(c *container) {
	s.t.Helper()
	select {
	case <-c.held:
	case err := <-c.done:
		s.t.Fatalf("the runner ended early: %v", err)
	case <-s.ctx.Done():
		s.t.Fatal("the tests never started")
	}
}

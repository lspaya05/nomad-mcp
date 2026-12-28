package bridge_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lspaya05/nomad-mcp/internal/bridge"
	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
)

// wire speaks raw JSON-RPC to the server, so tests see the bytes a client gets.
type wire struct {
	t   *testing.T
	in  io.Writer
	out *bufio.Reader
	id  int
}

func (w *wire) send(msg map[string]any) {
	w.t.Helper()
	msg["jsonrpc"] = "2.0"
	data, err := json.Marshal(msg)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.in.Write(append(data, '\n')); err != nil {
		w.t.Fatal(err)
	}
}

func (w *wire) call(method string, params any) json.RawMessage {
	w.t.Helper()
	w.id++
	w.send(map[string]any{"id": w.id, "method": method, "params": params})
	line, err := w.out.ReadBytes('\n')
	if err != nil {
		w.t.Fatal(err)
	}
	var resp struct {
		ID     int
		Result json.RawMessage
		Error  json.RawMessage
	}
	if err := json.Unmarshal(line, &resp); err != nil || resp.ID != w.id || resp.Error != nil {
		w.t.Fatalf("%s: %v: %s", method, err, line)
	}
	return resp.Result
}

// reply is a tool result as it is on the wire.
type reply struct {
	text    string
	isError bool
}

// tool calls a tool and checks that the result is one text item and nothing
// else, within limit bytes.
func (w *wire) tool(name string, args any, limit int) reply {
	w.t.Helper()
	raw := w.call("tools/call", map[string]any{"name": name, "arguments": args})
	if len(raw) > limit {
		w.t.Errorf("%s: %d bytes, limit %d: %s", name, len(raw), limit, raw)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		w.t.Fatal(err)
	}
	for k := range fields {
		if k != "content" && k != "isError" {
			w.t.Errorf("%s: result carries %q: %s", name, k, raw)
		}
	}
	var res struct {
		Content []struct{ Type, Text string }
		IsError bool
	}
	if err := json.Unmarshal(raw, &res); err != nil || len(res.Content) != 1 || res.Content[0].Type != "text" {
		w.t.Fatalf("%s: not one text item: %s", name, raw)
	}
	return reply{res.Content[0].Text, res.IsError}
}

// connectRaw starts the server without initializing the session.
func connectRaw(t *testing.T, s *bridge.Server) *wire {
	t.Helper()
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.MCP(ctx).Run(ctx, &mcp.IOTransport{Reader: serverIn, Writer: serverOut})
	}()
	t.Cleanup(func() {
		cancel()
		_ = clientOut.Close()
		_ = clientIn.Close()
		<-done
	})
	return &wire{t: t, in: clientOut, out: bufio.NewReader(clientIn)}
}

func connect(t *testing.T, s *bridge.Server, protocol string) *wire {
	t.Helper()
	w := connectRaw(t, s)
	w.call("initialize", map[string]any{
		"protocolVersion": protocol, "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "test", "version": "1"},
	})
	w.send(map[string]any{"method": "notifications/initialized"})
	return w
}

// worktree is a repository with one file to test and one secret to leave out.
func worktree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.CommandContext(t.Context(), "git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	for _, name := range []string{"main.go", "server.key"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("package main\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newServer(t *testing.T) (*bridge.Server, *fakes.HubClient, *syncBuffer) {
	hub, log := fakes.NewHubClient(), &syncBuffer{}
	return &bridge.Server{
		Hub:       hub,
		Snapshots: bridge.NewSnapshotBuilder(worktree(t)),
		Log:       slog.New(slog.NewTextHandler(log, nil)),
	}, hub, log
}

func TestToolList(t *testing.T) {
	t.Parallel()
	s, _, _ := newServer(t)
	var list struct {
		Tools []struct {
			Name        string
			InputSchema struct {
				Properties map[string]struct{ Description string }
				Required   []string
			}
			OutputSchema json.RawMessage
		}
	}
	if err := json.Unmarshal(connect(t, s, "2025-06-18").call("tools/list", map[string]any{}), &list); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct{ props, required []string }{
		"run":    {[]string{"profile", "request_id", "template"}, []string{"profile", "request_id", "template"}},
		"status": {[]string{"run_id", "wait_ms"}, []string{"run_id"}},
		"result": {[]string{"cursor", "run_id"}, []string{"run_id"}},
		"cancel": {[]string{"run_id"}, []string{"run_id"}},
	}
	if len(list.Tools) != len(want) {
		t.Fatalf("%d tools", len(list.Tools))
	}
	for _, tool := range list.Tools {
		props := slices.Sorted(maps.Keys(tool.InputSchema.Properties))
		required := slices.Sorted(slices.Values(tool.InputSchema.Required))
		if w := want[tool.Name]; !slices.Equal(props, w.props) || !slices.Equal(required, w.required) || tool.OutputSchema != nil {
			t.Errorf("%s: properties %v, required %v, output %s", tool.Name, props, required, tool.OutputSchema)
		}
		for name, p := range tool.InputSchema.Properties {
			if p.Description == "" {
				t.Errorf("%s.%s has no description", tool.Name, name)
			}
		}
	}
}

func TestToolsEndToEnd(t *testing.T) {
	t.Parallel()
	// The newest version adds metadata to results, unless the server declines it.
	for _, protocol := range []string{"2025-06-18", "2026-07-28"} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			s, hub, _ := newServer(t)
			w := connect(t, s, protocol)

			args := map[string]any{"request_id": "one", "template": "go", "profile": "small"}
			ran := w.tool("run", args, contract.MaxAckReply)
			id := strings.Fields(ran.text)[1]
			if ran.isError || contract.ValidateRunID(id) != nil || !strings.HasSuffix(ran.text, "snapshot left out 1 files") {
				t.Fatalf("run = %+v", ran)
			}
			if again := w.tool("run", args, contract.MaxAckReply); !strings.Contains(again.text, "(existing)") {
				t.Errorf("repeat = %+v", again)
			}
			if got := w.tool("status", map[string]any{"run_id": id, "wait_ms": 1}, contract.MaxStatusReply); got.isError || !strings.Contains(got.text, "pending") {
				t.Errorf("status = %+v", got)
			}

			// Characters that JSON escapes to six bytes each.
			noisy := strings.Repeat("<&>\"\\\n", 1000)
			err := hub.Finish(id, contract.RunnerResult{
				Outcome: contract.OutcomeFailed, Counts: contract.Counts{Failed: 1},
				FirstFailure: &contract.Failure{Test: strings.Repeat("<", contract.MaxTestNameBytes), Message: noisy},
				Reason:       strings.Repeat("&", contract.MaxReasonBytes),
			}, noisy, noisy)
			if err != nil {
				t.Fatal(err)
			}
			if got := w.tool("result", map[string]any{"run_id": id}, contract.MaxFailureReply); !strings.Contains(got.text, "first failure") || !strings.Contains(got.text, "more: cursor") {
				t.Errorf("result = %+v", got)
			}
			if got := w.tool("result", map[string]any{"run_id": id, "cursor": "log:0"}, contract.MaxFailureReply); got.isError || !strings.Contains(got.text, "more: cursor log:") {
				t.Errorf("log page = %+v", got)
			}
			if got := w.tool("status", map[string]any{"run_id": id}, contract.MaxStatusReply); got.isError {
				t.Errorf("status = %+v", got)
			}
			if got := w.tool("cancel", map[string]any{"run_id": id}, contract.MaxAckReply); got.text != "run "+id+" failed" {
				t.Errorf("cancel = %+v", got)
			}
		})
	}
}

// A client may name the newer protocol on a call without initializing. The
// server must refuse, or the result would break the reply limits.
func TestNewerProtocolIsRefused(t *testing.T) {
	t.Parallel()
	s, _, _ := newServer(t)
	w := connectRaw(t, s)
	w.send(map[string]any{"id": 1, "method": "tools/call", "params": map[string]any{
		"name": "cancel", "arguments": map[string]any{"run_id": contract.NewRunID([16]byte{1})},
		"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "test", "version": "1"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		},
	}})
	line, err := w.out.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var resp struct{ Error struct{ Code int } }
	if err := json.Unmarshal(line, &resp); err != nil || resp.Error.Code != -32022 {
		t.Errorf("answer = %s", line)
	}
}

func TestRunRemovesItsArchive(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]error{"success": nil, "upload fails": errors.New("no")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, hub, _ := newServer(t)
			temp := t.TempDir()
			builder := bridge.NewSnapshotBuilder(worktree(t))
			builder.SetTempDir(temp)
			s.Snapshots = builder
			hub.FailNext(fail)
			got := connect(t, s, "2025-11-25").tool("run", map[string]any{"request_id": "a", "template": "go", "profile": "small"}, contract.MaxStatusReply)
			if got.isError != (fail != nil) {
				t.Errorf("run = %+v", got)
			}
			if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
				t.Errorf("left %v, %v", left, err)
			}
		})
	}
}

// The hub names the earlier run when a request ID comes back with changed files,
// which is how an agent that lost the first answer finds it.
func TestRequestConflictMessageIsShown(t *testing.T) {
	t.Parallel()
	message := "request_id already used by run " + contract.NewRunID([16]byte{7})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(contract.ErrorResponse{Error: *contract.NewError(contract.CodeRequestConflict, message)})
	}))
	t.Cleanup(srv.Close)
	s, _, _ := newServer(t)
	hub, err := bridge.NewHTTPClient(srv.URL, "t", "pane:p", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Hub = hub
	got := connect(t, s, "2025-11-25").tool("run", map[string]any{"request_id": "a", "template": "go", "profile": "small"}, contract.MaxStatusReply)
	if !got.isError || got.text != "REQUEST_CONFLICT: "+message {
		t.Errorf("run = %+v", got)
	}
}

func TestToolErrors(t *testing.T) {
	t.Parallel()
	missing := contract.NewRunID([16]byte{9})
	long := strings.Repeat("<secret>", 500)
	for name, tc := range map[string]struct {
		tool string
		args any
		fail error
		want string
	}{
		"missing run":     {tool: "status", args: map[string]any{"run_id": missing}, want: "NOT_FOUND: run not found"},
		"bad value":       {tool: "status", args: map[string]any{"run_id": long}, want: "INVALID_ARGUMENT: run_id is malformed"},
		"bad wait":        {tool: "status", args: map[string]any{"run_id": missing, "wait_ms": 30001}, want: "INVALID_ARGUMENT"},
		"wrong type":      {tool: "cancel", args: map[string]any{"run_id": []string{long}}, want: "INVALID_ARGUMENT"},
		"extra property":  {tool: "result", args: map[string]any{"run_id": missing, long: 1}, want: "INVALID_ARGUMENT"},
		"absent property": {tool: "run", args: map[string]any{"template": "go"}, want: "INVALID_ARGUMENT"},
		"internal":        {tool: "cancel", args: map[string]any{"run_id": missing}, fail: errors.New(long), want: "INTERNAL: internal error"},
		"upload fails": {tool: "run", args: map[string]any{"request_id": "a", "template": "go", "profile": "small"},
			fail: contract.NewError(contract.CodeHubUnavailable, long), want: "HUB_UNAVAILABLE"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, hub, log := newServer(t)
			w := connect(t, s, "2025-11-25")
			hub.FailNext(tc.fail)
			got := w.tool(tc.tool, tc.args, contract.MaxStatusReply)
			if !got.isError || !strings.HasPrefix(got.text, tc.want) {
				t.Errorf("got %+v, want %q", got, tc.want)
			}
			// The cause of a withheld error is still in the log.
			if name == "internal" && !strings.Contains(log.String(), "<secret>") {
				t.Errorf("log = %s", log)
			}
		})
	}
}

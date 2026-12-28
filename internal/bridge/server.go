package bridge

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/version"
)

// Snapshotter builds the archive that a run tests.
type Snapshotter interface {
	// Build returns a snapshot that the caller must Close.
	Build(ctx context.Context) (*Snapshot, error)
}

// Server answers the MCP tools.
type Server struct {
	Hub       HubClient
	Snapshots Snapshotter
	Log       *slog.Logger // diagnostics; never stdout, which carries MCP
	// Spawn is set for a lead Session. Call its Start first.
	Spawn *Spawner
}

// MCP returns the server with the run, status, result and cancel tools, and
// spawn while the hub has it turned on.
// Calls in flight are canceled when ctx ends. The SDK does not do that: it keeps
// a shutdown waiting for them, which for an upload can take minutes.
func (s *Server) MCP(ctx context.Context) *mcp.Server {
	m := mcp.NewServer(&mcp.Implementation{Name: "pane-cluster", Version: version.Version}, &mcp.ServerOptions{
		Logger:                    s.Log,
		SupportedProtocolVersions: protocolVersions(),
	})
	addTool(ctx, s, m, contract.ToolRun, "Test this worktree, including uncommitted changes, on the cluster.", s.run)
	addTool(ctx, s, m, contract.ToolStatus, "Get a run's state, optionally waiting for it to change.", s.status)
	addTool(ctx, s, m, contract.ToolResult, "Get a finished run's outcome and output.", s.result)
	addTool(ctx, s, m, contract.ToolCancel, "Stop a run.", s.cancel)
	if s.Spawn != nil && s.Spawn.offered {
		addTool(ctx, s, m, contract.ToolSpawn, "Start one Pane with a new agent on a cluster worker for independent work.", s.spawn)
	}
	m.AddReceivingMiddleware(boundErrors)
	return m
}

// protocolVersions leaves out 2026-07-28 and later, on which the SDK adds the
// server's name and more to every tool result. That would break the contract's
// reply limits.
func protocolVersions() []string {
	return slices.DeleteFunc(mcp.SupportedProtocolVersions(), func(v string) bool { return v >= "2026-07-28" })
}

type validator interface{ Validate() error }

// addTool registers a tool whose reply is one text item and nothing else. The
// output type is any and the output value nil, so the SDK adds no structured
// content.
func addTool[In validator](shutdown context.Context, s *Server, m *mcp.Server, name, description string, h func(context.Context, In) (string, error)) {
	schema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(err) // the contract types are fixed
	}
	mcp.AddTool(m, &mcp.Tool{Name: name, Description: description, InputSchema: schema},
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(shutdown, cancel)()
			err := in.Validate()
			var text string
			if err == nil {
				text, err = h(ctx, in)
			}
			if err != nil {
				s.Log.Warn("tool failed", "tool", name, "error", err)
				return reply(contract.RenderError(err), true), nil, nil
			}
			return reply(text, false), nil, nil
		})
}

func reply(text string, isError bool) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, IsError: isError}
}

// boundErrors replaces the errors the SDK writes itself, for arguments that do
// not match a schema. They quote the arguments and have no size limit.
func boundErrors(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if r, ok := res.(*mcp.CallToolResult); ok && err == nil && r.GetError() != nil {
			e := contract.NewError(contract.CodeInvalidArgument, "arguments do not match the tool's schema")
			return reply(contract.RenderError(e), true), nil
		}
		return res, err
	}
}

func (s *Server) run(ctx context.Context, r contract.RunRequest) (string, error) {
	snap, err := s.Snapshots.Build(ctx)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := snap.Close(); err != nil {
			s.Log.Warn("remove snapshot", "error", err)
		}
	}()
	f, err := snap.Open()
	if err != nil {
		return "", err
	}
	err = s.Hub.UploadSnapshot(ctx, snap.Digest, snap.Size, f)
	if err := errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	resp, err := s.Hub.Submit(ctx, contract.SubmitRequest{RunRequest: r, SnapshotDigest: snap.Digest})
	if err != nil {
		return "", err
	}
	resp.Excluded = snap.Excluded
	return contract.RenderRun(resp), nil
}

func (s *Server) status(ctx context.Context, r contract.StatusRequest) (string, error) {
	resp, err := s.Hub.Status(ctx, r)
	if err != nil {
		return "", err
	}
	return contract.RenderStatus(resp), nil
}

func (s *Server) result(ctx context.Context, r contract.ResultRequest) (string, error) {
	resp, err := s.Hub.Result(ctx, r)
	if err != nil {
		return "", err
	}
	return contract.RenderResult(resp), nil
}

func (s *Server) cancel(ctx context.Context, r contract.CancelRequest) (string, error) {
	resp, err := s.Hub.Cancel(ctx, r)
	if err != nil {
		return "", err
	}
	// A spawn run whose watcher is gone needs one to close its terminal.
	if s.Spawn != nil && !resp.State.Terminal() {
		s.Spawn.Watch(r.RunID)
	}
	return contract.RenderCancel(resp), nil
}

func (s *Server) spawn(ctx context.Context, r contract.SpawnRequest) (string, error) {
	resp, err := s.Spawn.Spawn(ctx, r)
	if err != nil {
		return "", err
	}
	return contract.RenderRun(resp), nil
}

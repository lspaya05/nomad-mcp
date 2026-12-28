// Package bridge serves the MCP tools inside a Pane and talks to the hub.
package bridge

import (
	"context"
	"io"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// HubClient calls the hub as one client credential and one scope, both fixed
// when it is built. Failures the caller can act on are *contract.Error; an
// unreachable hub is HUB_UNAVAILABLE. Every method is safe to repeat.
type HubClient interface {
	// UploadSnapshot stores an archive of size bytes under its digest. It must
	// succeed before Submit names that digest.
	UploadSnapshot(ctx context.Context, digest string, size int64, archive io.Reader) error
	Submit(ctx context.Context, r contract.SubmitRequest) (contract.RunResponse, error)
	Status(ctx context.Context, r contract.StatusRequest) (contract.StatusResponse, error)
	Result(ctx context.Context, r contract.ResultRequest) (contract.ResultResponse, error)
	Cancel(ctx context.Context, r contract.CancelRequest) (contract.CancelResponse, error)
}

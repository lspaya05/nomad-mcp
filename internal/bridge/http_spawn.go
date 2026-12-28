package bridge

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

var _ SpawnHub = (*HTTPClient)(nil)

// SpawnOffer asks whether to offer spawn and which runs may need watching.
func (c *HTTPClient) SpawnOffer(ctx context.Context) (contract.SpawnOffer, error) {
	var out contract.SpawnOffer
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	err := c.do(ctx, contract.RouteSpawnOffer, contract.SpawnOfferPath(), nil, 0, "", &out)
	return out, err
}

// SubmitSpawn submits a spawn run whose revision is already a full SHA.
func (c *HTTPClient) SubmitSpawn(ctx context.Context, r contract.SpawnRequest) (contract.RunResponse, error) {
	var out contract.RunResponse
	if err := r.ValidateResolved(); err != nil {
		return out, err
	}
	err := c.postJSON(ctx, contract.RouteSubmitSpawn, contract.SubmitSpawnPath(), r, &out)
	if err == nil {
		err = checkRun(out.RunID, out.State)
	}
	return out, err
}

// Claim claims, renews or takes over a spawn run.
func (c *HTTPClient) Claim(ctx context.Context, runID string, r contract.ClaimRequest) (contract.Claim, error) {
	return c.spawnCall(ctx, runID, contract.RouteClaim, contract.ClaimPath(runID), r)
}

// Update records the holder's progress.
func (c *HTTPClient) Update(ctx context.Context, runID string, r contract.UpdateRequest) (contract.Claim, error) {
	return c.spawnCall(ctx, runID, contract.RouteUpdate, contract.UpdatePath(runID), r)
}

func (c *HTTPClient) spawnCall(ctx context.Context, runID, route, path string, body interface{ Validate() error }) (contract.Claim, error) {
	var out contract.Claim
	if err := contract.ValidateRunID(runID); err != nil {
		return out, err
	}
	if err := body.Validate(); err != nil {
		return out, err
	}
	err := c.postJSON(ctx, route, path, body, &out)
	if err == nil {
		err = checkRun(out.RunID, out.State)
	}
	return out, err
}

func (c *HTTPClient) postJSON(ctx context.Context, route, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return c.do(ctx, route, path, strings.NewReader(string(body)), int64(len(body)), contract.ContentTypeJSON, out)
}

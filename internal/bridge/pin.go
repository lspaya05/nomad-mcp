package bridge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// Pin asks the hub which release this client is approved to run, and reports the
// installed one. It also shows that the hub accepts the credential.
func (c *HTTPClient) Pin(ctx context.Context, installed string) (contract.PinResponse, error) {
	var out contract.PinResponse
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+contract.PinPath(), nil)
	if err != nil {
		return out, err
	}
	req.Header.Set(contract.HeaderAuthorization, contract.BearerPrefix+c.token)
	req.Header.Set(contract.HeaderProtocol, strconv.Itoa(contract.Protocol))
	if installed != "" {
		req.Header.Set(contract.HeaderVersion, installed)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return out, unavailable(ctx, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, contract.MaxJSONBytes))
	switch {
	case err != nil:
		return out, unavailable(ctx, err)
	case resp.StatusCode == http.StatusNotFound:
		return out, contract.NewError(contract.CodeProtocol, "the hub is older than this version: upgrade the hub first")
	case resp.StatusCode != http.StatusOK:
		return out, responseError(resp.StatusCode, data)
	case json.Unmarshal(data, &out) != nil || out.Protocol == 0:
		return out, contract.NewError(contract.CodeInternal, "the hub sent an unusable response")
	}
	return out, nil
}

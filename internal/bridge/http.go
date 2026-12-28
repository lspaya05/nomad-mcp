package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

const (
	requestTimeout = 30 * time.Second
	uploadTimeout  = 10 * time.Minute
	// longPollMargin is how long past wait_ms the hub may take to answer.
	longPollMargin = 15 * time.Second
)

// HTTPClient is the HubClient that talks to a hub over HTTPS.
type HTTPClient struct {
	base  string
	token string
	scope contract.Scope
	http  *http.Client
}

var _ HubClient = (*HTTPClient)(nil)

// NewHTTPClient returns a client for the hub at hubURL. The URL must be HTTPS;
// plain HTTP is accepted only for a loopback address. transport may be nil.
func NewHTTPClient(hubURL, token string, scope contract.Scope, transport http.RoundTripper) (*HTTPClient, error) {
	u, err := url.Parse(hubURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("hub URL must be like https://host:port")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !isLoopback(u.Hostname())) {
		return nil, errors.New("hub URL must use https")
	}
	return &HTTPClient{
		base:  strings.TrimRight(u.String(), "/"),
		token: token,
		scope: scope,
		http: &http.Client{
			Transport: transport,
			// Following a redirect could hand the credential to another server.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

func (c *HTTPClient) UploadSnapshot(ctx context.Context, digest string, size int64, archive io.Reader) error {
	if err := contract.ValidateDigest(digest); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	// NopCloser: the caller owns the reader, and the transport would close it.
	return c.do(ctx, contract.RouteUploadSnapshot, contract.UploadSnapshotPath(digest),
		io.NopCloser(archive), size, contract.ContentTypeSnapshot, nil)
}

func (c *HTTPClient) Submit(ctx context.Context, r contract.SubmitRequest) (contract.RunResponse, error) {
	var out contract.RunResponse
	if err := r.Validate(); err != nil {
		return out, err
	}
	body, err := json.Marshal(r)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	err = c.do(ctx, contract.RouteSubmit, contract.SubmitPath(),
		strings.NewReader(string(body)), int64(len(body)), contract.ContentTypeJSON, &out)
	if err == nil {
		err = checkRun(out.RunID, out.State)
	}
	return out, err
}

func (c *HTTPClient) Status(ctx context.Context, r contract.StatusRequest) (contract.StatusResponse, error) {
	var out contract.StatusResponse
	if err := r.Validate(); err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(r.WaitMS)*time.Millisecond+longPollMargin)
	defer cancel()
	err := c.do(ctx, contract.RouteStatus, contract.StatusPath(r), nil, 0, "", &out)
	if err == nil {
		err = checkRun(out.RunID, out.State)
	}
	return out, err
}

func (c *HTTPClient) Result(ctx context.Context, r contract.ResultRequest) (contract.ResultResponse, error) {
	var out contract.ResultResponse
	if err := r.Validate(); err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	err := c.do(ctx, contract.RouteResult, contract.ResultPath(r), nil, 0, "", &out)
	if err == nil {
		err = checkRun(out.RunID, out.State)
	}
	return out, err
}

func (c *HTTPClient) Cancel(ctx context.Context, r contract.CancelRequest) (contract.CancelResponse, error) {
	var out contract.CancelResponse
	if err := r.Validate(); err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	err := c.do(ctx, contract.RouteCancel, contract.CancelPath(r), nil, 0, "", &out)
	if err == nil {
		err = checkRun(out.RunID, out.State)
	}
	return out, err
}

func checkRun(id string, state contract.State) error {
	if contract.ValidateRunID(id) != nil || !state.Valid() {
		return contract.NewError(contract.CodeInternal, "the hub sent an unusable response")
	}
	return nil
}

// do sends one request. route is the contract pattern, which gives the method.
// A nil out expects no body.
func (c *HTTPClient) do(ctx context.Context, route, path string, body io.Reader, size int64, contentType string, out any) error {
	method, _, _ := strings.Cut(route, " ")
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set(contract.HeaderAuthorization, contract.BearerPrefix+c.token)
	req.Header.Set(contract.HeaderScope, string(c.scope))
	req.Header.Set(contract.HeaderProtocol, strconv.Itoa(contract.Protocol))
	if contentType != "" {
		req.Header.Set(contract.HeaderContentType, contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return unavailable(ctx, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, contract.MaxJSONBytes+1))
	if err != nil {
		return unavailable(ctx, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return responseError(resp.StatusCode, data)
	}
	if out == nil {
		return nil
	}
	if len(data) > contract.MaxJSONBytes || json.Unmarshal(data, out) != nil {
		return contract.NewError(contract.CodeInternal, "the hub sent an unusable response")
	}
	return nil
}

// unavailable keeps the cause for the log; only the *contract.Error is shown.
func unavailable(ctx context.Context, cause error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %w", contract.NewError(contract.CodeHubUnavailable, "the hub did not answer"), cause)
}

func responseError(status int, body []byte) error {
	var e contract.ErrorResponse
	if json.Unmarshal(body, &e) == nil && e.Error.Code != "" {
		return &e.Error
	}
	switch {
	case status == http.StatusUnauthorized:
		return contract.NewError(contract.CodeUnauthorized, "the hub rejected the credential")
	case status >= 500:
		return contract.NewError(contract.CodeHubUnavailable, fmt.Sprintf("the hub answered HTTP %d", status))
	}
	return contract.NewError(contract.CodeInternal, fmt.Sprintf("the hub answered HTTP %d", status))
}

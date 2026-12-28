package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

const (
	attempts       = 4
	attemptTimeout = 5 * time.Minute
)

var errRunFinished = errors.New("the run already finished")

// do sends one request, retrying network errors and server errors a bounded
// number of times. handle consumes a 2xx body and may run once per attempt.
func (r *run) do(ctx context.Context, method, path, contentType string, body []byte, handle func(io.Reader) error) error {
	var err error
	for i := range attempts {
		if i > 0 {
			select {
			case <-r.Clock.After(time.Second << (i - 1)):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		var retry bool
		if retry, err = r.once(ctx, method, path, contentType, body, handle); !retry {
			break
		}
	}
	return err
}

func (r *run) once(ctx context.Context, method, path, contentType string, body []byte, handle func(io.Reader) error) (retry bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()
	// Nomad renews the token file, so read it for every request.
	token, err := os.ReadFile(r.TokenFile)
	if err != nil {
		return false, fmt.Errorf("read identity token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(r.HubURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set(contract.HeaderAuthorization, contract.BearerPrefix+strings.TrimSpace(string(token)))
	if contentType != "" {
		req.Header.Set(contract.HeaderContentType, contentType)
	}
	res, err := r.client.Do(req)
	if err != nil {
		return true, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 == 2 {
		if handle == nil {
			return false, nil
		}
		if err := handle(res.Body); err != nil {
			return true, err
		}
		return false, nil
	}
	var e contract.ErrorResponse
	_ = json.NewDecoder(io.LimitReader(res.Body, contract.MaxJSONBytes)).Decode(&e)
	if e.Error.Code == contract.CodeRunFinished {
		return false, errRunFinished
	}
	// 401 is retried because the token file may be read while Nomad rewrites it.
	retry = res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests ||
		res.StatusCode == http.StatusUnauthorized
	return retry, fmt.Errorf("hub answered %d %s", res.StatusCode, contract.OneLine(string(e.Error.Code), 64))
}

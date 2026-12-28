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

// phase bounds one part of the exchange with the hub.
type phase struct {
	// waits is how long retries may wait in total, and limit ends the phase
	// however long the requests themselves hang.
	waits, limit time.Duration
}

var (
	downloadPhase = phase{2 * time.Minute, 3 * time.Minute}
	artifactPhase = phase{time.Minute, 2 * time.Minute} // both artifacts together
	resultPhase   = phase{3 * time.Minute, 4 * time.Minute}
)

// TransferBudget is the longest the runner spends talking to the hub. The job's
// maximum run time must cover it besides the test timeout.
var TransferBudget = downloadPhase.limit + artifactPhase.limit + resultPhase.limit

const (
	maxWait        = 30 * time.Second
	attemptTimeout = 2 * time.Minute
	// unauthorizedAttempts is for a download: a token read while Nomad rewrites
	// it passes soon, and any other 401 is a refusal.
	unauthorizedAttempts = 4
)

var errRunFinished = errors.New("the run already finished")

// errResent marks errRunFinished on a repeated request: an earlier attempt whose
// answer was lost is what finished the run.
var errResent = errors.New("sent again")

// answer is a response the hub gave instead of doing what was asked.
type answer struct {
	status int
	code   contract.Code
}

func (a *answer) Error() string {
	return fmt.Sprintf("hub answered %d %s", a.status, contract.OneLine(string(a.code), 64))
}

// refused says that the hub will not serve this runner, as opposed to being
// unreachable or in trouble.
func refused(err error) bool {
	var a *answer
	return errors.Is(err, errRunFinished) ||
		(errors.As(err, &a) && a.status < 500 && a.status != http.StatusTooManyRequests)
}

// do sends one request, retrying network errors and server errors with a capped
// backoff until the phase's waiting time is used up. ctx carries the phase's
// limit. handle consumes a 2xx body and may run once per attempt.
func (r *run) do(ctx context.Context, p phase, method, path, contentType string, body []byte, handle func(io.Reader) error) error {
	wait, waited := time.Second, time.Duration(0)
	for attempt := 1; ; attempt++ {
		retry, err := r.once(ctx, method, path, contentType, body, handle)
		var a *answer
		if method == http.MethodGet && attempt >= unauthorizedAttempts &&
			errors.As(err, &a) && a.status == http.StatusUnauthorized {
			retry = false
		}
		if attempt > 1 && errors.Is(err, errRunFinished) {
			err = fmt.Errorf("%w: %w", errResent, err)
		}
		if !retry || waited+wait > p.waits {
			return err
		}
		select {
		case <-r.Clock.After(wait):
		case <-ctx.Done():
			return err
		}
		waited += wait
		wait = min(2*wait, maxWait)
	}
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
	return retry, &answer{res.StatusCode, e.Error.Code}
}

// Package runner tests one snapshot inside a container: it downloads the
// snapshot from the hub, runs go test and uploads what happened.
package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/clock"
	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// Config is everything one run needs.
type Config struct {
	HubURL    string // https, or http on loopback
	RunID     string
	Digest    string
	TokenFile string        // the workload identity, re-read for each request
	Timeout   time.Duration // for go test
	Go        string        // the go command
	Env       []string      // for go test, before NOMAD_ variables are removed
	TempDir   string        // for the snapshot and its files; empty means the system's
	Clock     clock.Clock
}

func (c Config) validate() error {
	u, err := url.Parse(c.HubURL)
	if err != nil || u.Host == "" {
		return errors.New("hub URL is malformed")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && ip != nil && ip.IsLoopback()) {
		return errors.New("hub URL must use https")
	}
	if err := contract.ValidateRunID(c.RunID); err != nil {
		return err
	}
	if c.TokenFile == "" || c.Timeout <= 0 || c.Go == "" || c.Clock == nil {
		return errors.New("token file, timeout, go command and clock are required")
	}
	return contract.ValidateDigest(c.Digest)
}

type run struct {
	Config
	client *http.Client
	log    *bounded
}

// infra is a problem that leaves the tests without a trustworthy answer.
func infra(format string, args ...any) contract.RunnerResult {
	return contract.RunnerResult{
		Outcome: contract.OutcomeInfraError,
		Reason:  contract.OneLine(fmt.Sprintf(format, args...), contract.MaxReasonBytes),
	}
}

// Run tests the snapshot and reports to the hub. Canceling ctx means a stop
// signal: the tests are killed and nothing is uploaded for them. A refused
// snapshot download ends the run at once, also with nothing uploaded. The error
// says that no verdict reached the hub.
func Run(ctx context.Context, c Config) error {
	if err := c.validate(); err != nil {
		return err
	}
	r := &run{Config: c, log: newBounded(contract.MaxLogBytes), client: &http.Client{
		// The token must not follow a redirect.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}

	result, junit, err := r.test(ctx)
	if ctx.Err() != nil {
		return fmt.Errorf("stopped before a result: %w", context.Cause(ctx))
	}
	if err != nil {
		return err
	}

	// The tests are over, so a stop signal no longer withholds their result.
	return r.upload(context.WithoutCancel(ctx), result, junit)
}

// test returns the verdict to upload, or an error if there is none to give.
func (r *run) test(ctx context.Context) (contract.RunnerResult, []byte, error) {
	work, err := os.MkdirTemp(r.TempDir, "run-")
	if err != nil {
		return infra("no work directory: %v", err), nil, nil
	}
	defer os.RemoveAll(work)

	src := filepath.Join(work, "src")
	if err := r.fetch(ctx, filepath.Join(work, "snapshot"), src); err != nil {
		// The hub refuses a runner whose allocation is not the run's own, for
		// example a replacement. It has no business testing or reporting.
		if refused(err) {
			return contract.RunnerResult{}, nil, err
		}
		return infra("%v", err), nil, nil
	}
	result, junit := r.goTest(ctx, src)
	return result, junit, nil
}

// fetch downloads the snapshot, checks its digest and only then unpacks it.
func (r *run) fetch(ctx context.Context, archive, dir string) error {
	f, err := os.Create(archive)
	if err != nil {
		return err
	}
	defer f.Close()

	hash := sha256.New()
	phaseCtx, cancel := context.WithTimeout(ctx, downloadPhase.limit)
	defer cancel()
	err = r.do(phaseCtx, downloadPhase, http.MethodGet, contract.RunnerSnapshotPath(r.RunID, r.Digest), "", nil, func(body io.Reader) error {
		hash.Reset()
		if err := errors.Join(f.Truncate(0), rewind(f)); err != nil {
			return err
		}
		n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(body, contract.MaxSnapshotBytes+1))
		if n > contract.MaxSnapshotBytes {
			return errors.New("snapshot is too large")
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("download snapshot: %w", err)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != r.Digest {
		return errors.New("snapshot does not match its digest")
	}
	if err := rewind(f); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	return unpack(f, dir, snapshotLimits)
}

func rewind(f *os.File) error {
	_, err := f.Seek(0, io.SeekStart)
	return err
}

var errTimeout = errors.New("test timeout")

func (r *run) goTest(ctx context.Context, dir string) (contract.RunnerResult, []byte) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	expired := r.Clock.After(r.Timeout)
	go func() {
		select {
		case <-expired:
			cancel(errTimeout)
		case <-ctx.Done():
		}
	}()

	rep := newReport()
	stdout := &lines{emit: func(b []byte) { r.log.Write(rep.line(b)) }}
	firstError := ""
	stderr := &lines{emit: func(b []byte) {
		if s := strings.TrimSpace(string(b)); firstError == "" && !strings.HasPrefix(s, "go: downloading ") {
			firstError = s
		}
		r.log.Write(b)
	}}

	// -timeout=0 leaves the runner's own timeout as the only one, so a hang is
	// reported as infra_error and not as a failed test.
	cmd := exec.CommandContext(ctx, r.Go, "test", "-json", "-timeout=0", "./...")
	cmd.Dir = dir
	cmd.Env = testEnv(r.Env)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// A process left behind by a test must not keep the pipes open forever.
	cmd.WaitDelay = 5 * time.Second
	killTree := isolate(cmd)
	err := cmd.Run()
	killTree()
	stdout.flush()
	stderr.flush()

	var exit *exec.ExitError
	result := contract.RunnerResult{Counts: rep.counts}
	switch {
	case context.Cause(ctx) == errTimeout:
		result = infra("tests did not finish within %s", r.Timeout)
		result.Counts = rep.counts
	case cmd.ProcessState == nil:
		result = infra("go did not start: %v", err)
	case err != nil && !errors.As(err, &exit) && !errors.Is(err, exec.ErrWaitDelay):
		result = infra("go test did not finish cleanly: %v", err)
	case cmd.ProcessState.ExitCode() == 0:
		result.Outcome = contract.OutcomePassed
		if rep.failures > 0 {
			result = infra("go test exited 0 but reported failures")
		}
	case rep.oomKilled && !rep.testFailed:
		result = infra("a test or build process was killed, probably out of memory")
		result.Counts = rep.counts
	case rep.first != nil:
		result.Outcome, result.FirstFailure = contract.OutcomeFailed, rep.first
	default:
		result = infra("go test exited %d without a test result: %s", cmd.ProcessState.ExitCode(), firstError)
	}
	return result, rep.junit(contract.MaxJUnitBytes)
}

// testEnv removes what Nomad added, which names the identity token.
func testEnv(env []string) []string {
	out := []string{}
	for _, kv := range env {
		if !strings.HasPrefix(strings.ToUpper(kv), "NOMAD_") {
			out = append(out, kv)
		}
	}
	return out
}

// upload sends the log, the JUnit report and last the result, because the
// result finishes the run. A lost artifact does not withhold the verdict.
func (r *run) upload(ctx context.Context, result contract.RunnerResult, junit []byte) error {
	var lost []error
	artifacts, cancel := context.WithTimeout(ctx, artifactPhase.limit)
	defer cancel()
	for _, a := range []struct {
		name        contract.Artifact
		contentType string
		body        []byte
	}{
		{contract.ArtifactLog, contract.ContentTypeLog, r.log.Bytes()},
		{contract.ArtifactJUnit, contract.ContentTypeJUnit, junit},
	} {
		if len(a.body) == 0 {
			continue
		}
		err := r.do(artifacts, artifactPhase, http.MethodPut, contract.RunnerArtifactPath(r.RunID, a.name), a.contentType, a.body, nil)
		if errors.Is(err, errRunFinished) {
			return err
		}
		if err != nil {
			lost = append(lost, fmt.Errorf("upload %s: %w", a.name, err))
		}
	}
	if err := result.Validate(); err != nil {
		result = infra("runner built an invalid result: %v", err)
	}
	body, err := json.Marshal(result)
	if err != nil {
		return err
	}
	last, cancelLast := context.WithTimeout(ctx, resultPhase.limit)
	defer cancelLast()
	err = r.do(last, resultPhase, http.MethodPut, contract.RunnerResultPath(r.RunID), contract.ContentTypeJSON, body, nil)
	// A result that had to be sent again and finds the run finished was delivered.
	if err != nil && !errors.Is(err, errResent) {
		return errors.Join(append(lost, fmt.Errorf("upload result: %w", err))...)
	}
	for _, err := range lost {
		fmt.Fprintln(os.Stderr, "warning:", err)
	}
	return nil
}

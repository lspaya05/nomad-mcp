// Package nomad implements hub.Scheduler with one Nomad batch job per run,
// dispatched from the parameterized jobs in jobs/.
package nomad

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/nomad/api"

	"github.com/lspaya05/nomad-mcp/internal/clock"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

var _ hub.Scheduler = (*Scheduler)(nil)

const (
	// DefaultNamespace is the one jobs/ uses.
	DefaultNamespace = "pane-cluster"

	// The metadata of a child job. None of it is secret.
	metaRunID  = "run_id"
	metaDigest = "digest"
	metaHubURL = "hub_url"

	listPageSize = 100

	// confirmWait is how long Nomad may take to show a child it just named.
	confirmWait = 2 * time.Second
)

// Config connects to the Nomad servers.
type Config struct {
	Address string // for example https://127.0.0.1:4646
	Token   string // the token with jobs/pane-cluster.policy.hcl
	// Namespace holds the jobs; empty means DefaultNamespace.
	Namespace string
	// TLS holds the files for mTLS. Verification cannot be turned off.
	CACert, ClientCert, ClientKey string
	HubURL                        string // where runners reach the hub
	Clock                         clock.Clock
}

// Scheduler talks to Nomad.
type Scheduler struct {
	client    *api.Client
	namespace string
	hubURL    string
	keys      *keySet
}

// New returns a Scheduler. It does not contact Nomad.
func New(c Config) (*Scheduler, error) {
	if c.Address == "" || c.HubURL == "" || c.Clock == nil {
		return nil, errors.New("nomad: address, hub URL and clock are required")
	}
	if c.Namespace == "" {
		c.Namespace = DefaultNamespace
	}
	cfg := api.DefaultConfig()
	// DefaultConfig reads NOMAD_ variables. Only what the hub was given counts.
	cfg.Address, cfg.SecretID, cfg.Namespace, cfg.Region, cfg.HttpAuth = c.Address, c.Token, c.Namespace, "", nil
	cfg.TLSConfig = &api.TLSConfig{CACert: c.CACert, ClientCert: c.ClientCert, ClientKey: c.ClientKey}
	client, err := api.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("nomad: %w", err)
	}
	return &Scheduler{client: client, namespace: c.Namespace, hubURL: c.HubURL, keys: newKeySet(client, c.Namespace, c.Clock)}, nil
}

// The client carries the namespace, so these only add the context.
func query(ctx context.Context) *api.QueryOptions {
	return (&api.QueryOptions{}).WithContext(ctx)
}

func write(ctx context.Context) *api.WriteOptions {
	return (&api.WriteOptions{}).WithContext(ctx)
}

// Dispatch starts the child job "<template>-<profile>/dispatch-...".
func (s *Scheduler) Dispatch(ctx context.Context, d hub.Dispatch) (string, error) {
	opts := write(ctx)
	// Nomad returns the existing child for a token it still remembers.
	opts.IdempotencyToken = d.RunID
	res, _, err := s.client.Jobs().Dispatch(d.Template+"-"+d.Profile, map[string]string{
		metaRunID:  d.RunID,
		metaDigest: d.SnapshotDigest,
		metaHubURL: s.hubURL,
	}, nil, "", opts)
	switch {
	case err == nil && res.DispatchedJobID != "":
		if err := s.confirm(ctx, res.DispatchedJobID, res.JobCreateIndex); err != nil {
			return "", err
		}
		return res.DispatchedJobID, nil
	case err == nil:
		return "", errors.New("nomad: dispatch answered without a job ID")
	case !refused(err):
		return "", fmt.Errorf("nomad: dispatch: %w", err)
	}
	// Nomad checks the parent job before the idempotency token, so a refusal of
	// a repeated dispatch does not mean that no child exists.
	switch child, findErr := s.FindChild(ctx, d.RunID); {
	case findErr == nil:
		return child, nil
	case errors.Is(findErr, hub.ErrChildNotFound):
		return "", fmt.Errorf("%w: %w", hub.ErrDispatchRejected, err)
	default:
		return "", fmt.Errorf("nomad: dispatch refused (%w), and no way to look for a child: %w", err, findErr)
	}
}

// confirm reads back a child that a dispatch named. Nomad 2.1.1 checks the
// idempotency token before it commits, and drops the second of two concurrent
// jobs without saying so, so the answer can name a child that was never stored.
//
// The read waits for the state to reach the dispatch's index, so that a server
// that lags does not answer with what it had before. A child still missing is an
// unknown outcome: the run may have another child, which FindChild finds.
func (s *Scheduler) confirm(ctx context.Context, id string, index uint64) error {
	q := query(ctx)
	if index > 0 {
		q.WaitIndex, q.WaitTime = index-1, confirmWait
	}
	if _, _, err := s.client.Jobs().Info(id, q); err != nil {
		return fmt.Errorf("nomad: dispatch named a child that could not be read back: %w", err)
	}
	return nil
}

// refusals are the errors Nomad 2.1.1 returns before it writes a child job.
var refusals = []string{
	"parameterized job not found",
	"is not a parameterized job",
	"is stopped",
	"Dispatch request included unpermitted metadata keys",
	"Dispatch did not provide required meta keys",
	"Payload is not provided but required",
	"dispatch job priority must be between",
}

func refused(err error) bool {
	var res api.UnexpectedResponseError
	if !errors.As(err, &res) {
		return false // no answer, or one that cannot be read
	}
	switch res.StatusCode() {
	case http.StatusBadRequest, http.StatusForbidden:
		return true
	case http.StatusInternalServerError:
		for _, r := range refusals {
			if strings.Contains(res.Body(), r) {
				return true
			}
		}
	}
	return false
}

// FindChild looks through every job of the namespace for the run ID.
func (s *Scheduler) FindChild(ctx context.Context, runID string) (string, error) {
	q := query(ctx)
	q.PerPage = listPageSize
	found, created := "", uint64(0)
	for {
		jobs, meta, err := s.client.Jobs().ListOptions(&api.JobListOptions{Fields: &api.JobListFields{Meta: true}}, q)
		if err != nil {
			return "", fmt.Errorf("nomad: list jobs: %w", err)
		}
		for _, j := range jobs {
			// The oldest wins, should there ever be two.
			if j.ParentID != "" && j.Meta[metaRunID] == runID && (found == "" || j.CreateIndex < created) {
				found, created = j.ID, j.CreateIndex
			}
		}
		if meta.NextToken == "" {
			break
		}
		if meta.NextToken == q.NextToken {
			return "", errors.New("nomad: list jobs: the page token did not advance")
		}
		q.NextToken = meta.NextToken
	}
	if found == "" {
		return "", hub.ErrChildNotFound
	}
	return found, nil
}

func (s *Scheduler) job(ctx context.Context, id string) (*api.Job, error) {
	job, _, err := s.client.Jobs().Info(id, query(ctx))
	var res api.UnexpectedResponseError
	if errors.As(err, &res) && res.StatusCode() == http.StatusNotFound {
		return nil, hub.ErrChildNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("nomad: read job: %w", err)
	}
	return job, nil
}

// Stop deregisters the child without purging it, so that its outcome stays
// readable. That lasts only until Nomad collects the dead job (by default after
// some hours), even if its worker is unreachable and the container still runs:
// ErrChildNotFound after ChildDisconnected does not confirm an exit.
func (s *Scheduler) Stop(ctx context.Context, childJobID string) error {
	// Nomad accepts the deregistration of a job it does not have.
	if _, err := s.job(ctx, childJobID); err != nil {
		return err
	}
	if _, _, err := s.client.Jobs().Deregister(childJobID, false, write(ctx)); err != nil {
		return fmt.Errorf("nomad: stop job: %w", err)
	}
	return nil
}

// VerifyRunner checks a workload identity token against Nomad's public keys.
func (s *Scheduler) VerifyRunner(ctx context.Context, token string) (string, error) {
	return s.keys.verify(ctx, token)
}

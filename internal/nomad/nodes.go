package nomad

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/nomad/api"

	"github.com/lspaya05/nomad-mcp/internal/hub"
)

var _ hub.Nodes = (*Nodes)(nil)

// Nodes changes node eligibility. It needs a token with
// jobs/pane-cluster-node.policy.hcl, which is kept apart from the job token
// because Nomad cannot limit node write access to eligibility or to one node.
type Nodes struct{ client *api.Client }

// NewNodes returns node control. c.Token is the node token.
func NewNodes(c Config) (*Nodes, error) {
	s, err := New(c)
	if err != nil {
		return nil, err
	}
	return &Nodes{s.client}, nil
}

// node returns nil for a node that Nomad does not know.
func (n *Nodes) node(ctx context.Context, id string) (*api.Node, error) {
	node, _, err := n.client.Nodes().Info(id, query(ctx))
	var res api.UnexpectedResponseError
	if errors.As(err, &res) && res.StatusCode() == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("nomad: read node: %w", err)
	}
	return node, nil
}

// Eligible reports whether the node takes new placements.
func (n *Nodes) Eligible(ctx context.Context, id string) (bool, error) {
	node, err := n.node(ctx, id)
	if err != nil || node == nil {
		return false, err
	}
	return !node.Drain && node.SchedulingEligibility == api.NodeSchedulingEligible, nil
}

// Exclude stops new placements on the node. Running allocations stay.
func (n *Nodes) Exclude(ctx context.Context, id string) error { return n.toggle(ctx, id, false) }

// Restore makes the node eligible again. A node that drains, or was drained after
// since, stays as the operator left it.
func (n *Nodes) Restore(ctx context.Context, id string, since time.Time) error {
	node, err := n.node(ctx, id)
	if err != nil || node == nil || node.Drain {
		return err
	}
	if d := node.LastDrain; d != nil && d.UpdatedAt.After(since) {
		return nil
	}
	return n.toggle(ctx, id, true)
}

func (n *Nodes) toggle(ctx context.Context, id string, eligible bool) error {
	if _, err := n.client.Nodes().ToggleEligibility(id, eligible, write(ctx)); err != nil {
		return fmt.Errorf("nomad: set node eligibility: %w", err)
	}
	return nil
}

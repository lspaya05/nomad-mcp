package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/clock"
	"github.com/lspaya05/nomad-mcp/internal/hub"
	"github.com/lspaya05/nomad-mcp/internal/nomad"
	"github.com/lspaya05/nomad-mcp/internal/secretfile"
)

// newNodes returns node control, or nil without a node token. A hub with spawn
// turned on must have it: without it a node whose worker lost its reservation
// would go on taking work.
func newNodes(s settings, tokenFile string, policy hub.Policy) (hub.Nodes, error) {
	if tokenFile == "" {
		if policy.Spawn.Enabled {
			return nil, errors.New("the policy turns spawn on, so -nomad-node-token-file must be set")
		}
		return nil, nil
	}
	token, err := secretfile.ReadToken(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("-nomad-node-token-file: %w", err)
	}
	return nomad.NewNodes(nomad.Config{
		Address:    s.address,
		Token:      token,
		Namespace:  s.namespace,
		CACert:     s.caFile,
		ClientCert: s.certFile,
		ClientKey:  s.keyFile,
		HubURL:     s.hubURL,
		Clock:      clock.System{},
	})
}

// release is the operator's way out for a worker that cannot be reached.
func releaseRun(ctx context.Context, args []string, stderr io.Writer) error {
	f := flag.NewFlagSet("spawn release", flag.ContinueOnError)
	dir, err := flags(f, args, stderr)
	if err != nil {
		return err
	}
	if f.NArg() != 1 {
		return errUsage
	}
	store, err := hub.OpenStore(ctx, dir)
	if err != nil {
		return err
	}
	defer store.Close()
	return store.ReleaseSpawn(ctx, f.Arg(0), time.Now())
}

package main

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/hub"
)

// A hub with spawn on must be able to quarantine a node.
func TestSpawnNeedsTheNodeToken(t *testing.T) {
	t.Parallel()
	on := hub.Policy{Spawn: hub.SpawnPolicy{Enabled: true}}
	if _, err := newNodes(settings{}, "", on); err == nil || !strings.Contains(err.Error(), "-nomad-node-token-file") {
		t.Errorf("err = %v", err)
	}
	if nodes, err := newNodes(settings{}, "", hub.Policy{}); err != nil || nodes != nil {
		t.Errorf("off: %v, %v", nodes, err)
	}
}

func TestSpawnPolicy(t *testing.T) {
	t.Parallel()
	const base = `"profiles":["small"],"max_concurrent_per_client":1,"max_queued":1`
	for name, c := range map[string]struct {
		file string
		ok   bool
	}{
		"off":                  {`{"templates":["go"],` + base + `}`, true},
		"off with empty nodes": {`{"templates":["go"],` + base + `,"spawn":{"enabled":false,"nodes":{}}}`, true},
		"on":                   {`{"templates":["go"],` + base + `,"spawn":{"enabled":true,"nodes":{"n":"box"},"max_per_client":1}}`, true},
		"no nodes":             {`{"templates":["go"],` + base + `,"spawn":{"enabled":true,"max_per_client":1}}`, false},
		"no limit":             {`{"templates":["go"],` + base + `,"spawn":{"enabled":true,"nodes":{"n":"box"}}}`, false},
		"machine with a space": {`{"templates":["go"],` + base + `,"spawn":{"enabled":true,"nodes":{"n":"my box"},"max_per_client":1}}`, false},
		"unknown key":          {`{"templates":["go"],` + base + `,"spawn":{"enable":true}}`, false},
		"reserve as template":  {`{"templates":["reserve"],` + base + `}`, false},
	} {
		if _, err := hub.ParsePolicy([]byte(c.file)); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSpawnReleaseRefusesAnUnknownRun(t *testing.T) {
	t.Parallel()
	err := releaseRun(context.Background(), []string{"-data", t.TempDir(), "r-none"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "no run") {
		t.Errorf("err = %v", err)
	}
}

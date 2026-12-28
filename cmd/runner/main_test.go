package main

import (
	"path/filepath"
	"testing"
	"time"
)

// The names are what jobs/go.nomad.hcl and Nomad put in the environment.
func TestConfigFromEnvironment(t *testing.T) {
	t.Parallel()
	environ := []string{
		"NOMAD_META_hub_url=https://hub.example:8444",
		"NOMAD_META_run_id=r-1",
		"NOMAD_META_digest=abc",
		"NOMAD_SECRETS_DIR=/secrets",
		"PANE_CLUSTER_TEST_TIMEOUT=7m",
		"OTHER=a=b",
	}
	c, err := config(environ)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][2]string{
		"hub URL":    {c.HubURL, "https://hub.example:8444"},
		"run ID":     {c.RunID, "r-1"},
		"digest":     {c.Digest, "abc"},
		"token file": {c.TokenFile, filepath.Join("/secrets", "nomad_hub.jwt")},
		"go":         {c.Go, "go"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s = %q, want %q", name, got[0], got[1])
		}
	}
	if c.Timeout != 7*time.Minute || len(c.Env) != len(environ) || c.Clock == nil {
		t.Errorf("timeout %s, %d variables", c.Timeout, len(c.Env))
	}
}

func TestConfigTimeout(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]time.Duration{"": 30 * time.Minute, "90s": 90 * time.Second, "soon": 0} {
		c, err := config([]string{"PANE_CLUSTER_TEST_TIMEOUT=" + value})
		if c.Timeout != want || (err == nil) != (want != 0) {
			t.Errorf("%q: %s, %v", value, c.Timeout, err)
		}
	}
}

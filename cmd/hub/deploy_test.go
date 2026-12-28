package main

import (
	"flag"
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/hub"
)

// The example files must stay usable with this build.
func TestExamplePolicy(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../deploy/policy.json")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := hub.ParsePolicy(data)
	if err != nil {
		t.Fatal(err)
	}
	// jobs/ registers go-small and go-large.
	if !slices.Equal(policy.Templates, []string{"go"}) || !slices.Equal(policy.Profiles, []string{"small", "large"}) {
		t.Errorf("templates %q, profiles %q", policy.Templates, policy.Profiles)
	}
}

func TestExampleServiceFlags(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../deploy/pane-cluster-hub.service")
	if err != nil {
		t.Fatal(err)
	}
	f := flag.NewFlagSet("serve", flag.ContinueOnError)
	var s settings
	s.register(f)
	known := []string{"data", "config", "listen"}
	var used []string
	for _, m := range regexp.MustCompile(`(?m)^\s+-([a-z-]+) `).FindAllStringSubmatch(string(data), -1) {
		used = append(used, m[1])
		if f.Lookup(m[1]) == nil && !slices.Contains(known, m[1]) {
			t.Errorf("serve has no -%s", m[1])
		}
	}
	// Every setting that has no default is given.
	f.VisitAll(func(v *flag.Flag) {
		if !slices.Contains(used, v.Name) {
			t.Errorf("the service does not set -%s", v.Name)
		}
	})
}

// Package jobs holds the Nomad job template and ACL policy. Nomad's jobspec
// parser is not part of its api module, so these tests read the text. The
// settings below are the ones whose loss would change what a run does.
package jobs

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/runner"
)

// squeeze drops comments and alignment, so that formatting does not matter.
func squeeze(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s := regexp.MustCompile(`(?m)^\s*#.*$`).ReplaceAllString(string(b), "")
	return strings.Join(strings.Fields(s), " ")
}

func TestGoTemplate(t *testing.T) {
	t.Parallel()
	job := squeeze(t, "go.nomad.hcl")
	for name, want := range map[string]string{
		"job id matches what the hub dispatches": `id = "go-${var.profile}"`,
		"namespace":                              `namespace = "pane-cluster"`,
		"metadata the hub sends":                 `meta_required = ["run_id", "digest", "hub_url"]`,
		"large profile memory":                   `memory = var.profile == "large" ? 16384 : 4096`,
		"no restart":                             `restart { attempts = 0 mode = "fail" }`,
		"no reschedule":                          `reschedule { attempts = 0 unlimited = false }`,
		"no replacement":                         `disconnect { replace = false lost_after = "720h" }`,
		"run timeout":                            `max_run_duration = "45m"`,
		"runner timeout below it":                `PANE_CLUSTER_TEST_TIMEOUT = "30m"`,
		"kill timeout":                           `kill_timeout = "30s"`,
		"identity the runner reads":              `identity { name = "hub" aud = ["pane-cluster-hub"] ttl = "15m" file = true env = false`,
		"unprivileged":                           `privileged = false cap_drop = ["all"] security_opt = ["no-new-privileges"]`,
		"image by digest":                        `regex_replace(var.image, "@sha256:[0-9a-f]{64}$", "") != var.image`,
	} {
		if !strings.Contains(job, want) {
			t.Errorf("%s: missing %s", name, want)
		}
	}
	for _, banned := range []string{"privileged = true", "volumes", "mount", "cap_add", "network_mode", "raw_exec"} {
		if strings.Contains(job, banned) {
			t.Errorf("the job must not use %s", banned)
		}
	}
}

// The runner must be done before Nomad kills the run, with time to spare for
// the image pull and unpacking.
func TestRunTimeCoversTheRunner(t *testing.T) {
	t.Parallel()
	job := squeeze(t, "go.nomad.hcl")
	find := func(pattern string) time.Duration {
		t.Helper()
		m := regexp.MustCompile(pattern).FindStringSubmatch(job)
		if m == nil {
			t.Fatalf("no %s", pattern)
		}
		d, err := time.ParseDuration(m[1])
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	run := find(`max_run_duration = "([^"]+)"`)
	test := find(`PANE_CLUSTER_TEST_TIMEOUT = "([^"]+)"`)
	if spare := run - test - runner.TransferBudget; spare < 5*time.Minute {
		t.Errorf("%s leaves %s beside the tests and the transfers", run, spare)
	}
}

func TestPolicyGrantsOnlyWhatTheHubNeeds(t *testing.T) {
	t.Parallel()
	got := squeeze(t, "pane-cluster.policy.hcl")
	want := []string{`namespace "pane-cluster" { capabilities = ["dispatch-job", "read-job", "list-jobs", "deregister-job"] }`}
	if !slices.Equal([]string{got}, want) {
		t.Errorf("policy is %s", got)
	}
}

func TestReservation(t *testing.T) {
	t.Parallel()
	job := squeeze(t, "reserve.nomad.hcl")
	for name, want := range map[string]string{
		"job id matches what the hub dispatches": `id = "reserve-${var.profile}"`,
		"namespace":                              `namespace = "pane-cluster"`,
		"metadata the hub sends":                 `meta_required = ["run_id"] meta_optional = ["digest", "hub_url"]`,
		"the go job's memory":                    `memory = var.profile == "large" ? 16384 : 4096`,
		"does nothing":                           `entrypoint = ["sleep"]`,
		"only Pane workers":                      `constraint { attribute = "${meta.pane_worker}" value = "true" }`,
		"no network":                             `network_mode = "none"`,
		"no restart":                             `restart { attempts = 0 mode = "fail" }`,
		"no reschedule":                          `reschedule { attempts = 0 unlimited = false }`,
		"no replacement":                         `disconnect { replace = false lost_after = "720h" }`,
		"unprivileged":                           `privileged = false cap_drop = ["all"] security_opt = ["no-new-privileges"]`,
		"image by digest":                        `regex_replace(var.image, "@sha256:[0-9a-f]{64}$", "") != var.image`,
	} {
		if !strings.Contains(job, want) {
			t.Errorf("%s: missing %s", name, want)
		}
	}
	for _, banned := range []string{"max_run_duration", "privileged = true", "volumes", "mount", "cap_add", "raw_exec", "identity"} {
		if strings.Contains(job, banned) {
			t.Errorf("the job must not use %s", banned)
		}
	}
}

// Node write is its own policy, so a hub without spawn never holds it.
func TestNodePolicyIsSeparate(t *testing.T) {
	t.Parallel()
	got := squeeze(t, "pane-cluster-node.policy.hcl")
	if got != `node { policy = "write" }` {
		t.Errorf("policy is %s", got)
	}
}

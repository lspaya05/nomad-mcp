//go:build linux

package hubsetup

import (
	"slices"
	"strings"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/hub"
)

// Setup leaves spawn off. Turned on by hand as docs/manual-setup.md says, it
// stays on through a rerun and an upgrade.
func TestSpawnTurnedOnByHandStaysOn(t *testing.T) {
	t.Parallel()
	p := newPi(t)
	if err := p.up(true); err != nil {
		t.Fatal(err)
	}
	m := p.setup.M
	data, err := m.Read(dataDir + "/policy.json")
	if err != nil {
		t.Fatal(err)
	}
	if policy, err := hub.ParsePolicy(data); err != nil || policy.Spawn.Enabled {
		t.Fatalf("spawn is on after setup: %v", err)
	}
	unit, _ := m.Read(hubUnit)
	if strings.Contains(string(unit), "\n  -nomad-node-token-file") || m.Exists(configDir+"/nomad-node.token") {
		t.Fatal("setup set up a node token")
	}

	mine := map[string]string{
		dataDir + "/policy.json":        strings.Replace(string(data), `"enabled": false`, `"enabled": true`, 1),
		configDir + "/nomad-node.token": "node-secret\n",
		hubUnit + ".d/override.conf":    "[Service]\nExecStart=\nExecStart=" + hubBinary + " serve -nomad-node-token-file x\n",
	}
	for path, content := range mine {
		if err := m.Write(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, version := range []string{"", "v1.1.0"} {
		if version != "" {
			p.newer(version)
		}
		p.cmds = nil
		if err := p.up(true); err != nil {
			t.Fatal(version, err, p.out.String())
		}
		for path, content := range mine {
			if got, _ := m.Read(path); string(got) != content {
				t.Errorf("%q changed %s to %q", version, path, got)
			}
		}
		if slices.ContainsFunc(p.changes(), func(c string) bool { return strings.Contains(c, "node") }) {
			t.Errorf("%q touched a node token: %q", version, p.changes())
		}
	}
}

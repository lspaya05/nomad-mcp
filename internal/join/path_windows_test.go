package join

import (
	"crypto/rand"
	"os/exec"
	"strings"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/system"
)

// The real scripts, against a registry key of this test's own.
func TestPathKeepsVariables(t *testing.T) {
	t.Parallel()
	const own = `%SystemRoot%\x;C:\kept`
	key := `Software\pane-cluster-test-` + rand.Text()
	reg := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("reg", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("reg %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	reg("add", `HKCU\`+key, "/v", "Path", "/t", "REG_EXPAND_SZ", "/d", own, "/f")
	t.Cleanup(func() { reg("delete", `HKCU\`+key, "/f") })
	value := func() string {
		t.Helper()
		for line := range strings.Lines(reg("query", `HKCU\`+key, "/v", "Path")) {
			if f := strings.Fields(line); len(f) == 3 && f[0] == "Path" {
				return f[1] + " " + f[2]
			}
		}
		t.Fatal("no Path")
		return ""
	}
	c := &Client{M: &system.Machine{Run: system.Exec}, PathKey: key}
	const dir = `C:\new`
	for _, step := range []struct{ script, want, there string }{
		{addScript, "REG_EXPAND_SZ " + own + ";" + dir, "there"},
		{removeScript, "REG_EXPAND_SZ " + own, ""},
	} {
		if _, err := c.path(t.Context(), step.script, dir); err != nil {
			t.Fatal(err)
		}
		if got := value(); got != step.want {
			t.Errorf("Path is %q, want %q", got, step.want)
		}
		if found, err := c.path(t.Context(), checkScript, dir); err != nil || found != step.there {
			t.Errorf("check says %q, %v", found, err)
		}
	}
}

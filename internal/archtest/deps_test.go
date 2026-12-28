// Package archtest enforces the dependency rules in AGENTS.md.
package archtest

import (
	"os/exec"
	"strings"
	"testing"
)

const module = "github.com/lspaya05/nomad-mcp"

func goList(t *testing.T, args ...string) []string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "go", append([]string{"list"}, args...)...).Output()
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			t.Fatalf("go list: %v\n%s", err, e.Stderr)
		}
		t.Fatal(err)
	}
	return strings.Fields(string(out))
}

// under reports whether pkg is root or inside it.
func under(pkg, root string) bool { return pkg == root || strings.HasPrefix(pkg, root+"/") }

func TestForbiddenDependencies(t *testing.T) {
	t.Parallel()
	for pkg, forbidden := range map[string][]string{
		"cmd/pane-cluster": {
			"database/sql", "modernc.org/sqlite", "github.com/mattn/go-sqlite3", "github.com/ncruces/go-sqlite3",
			"github.com/hashicorp/nomad", module + "/internal/nomad", module + "/internal/hub", module + "/internal/fakes",
		},
		"cmd/hub": {module + "/internal/bridge", module + "/internal/fakes"},
	} {
		t.Run(pkg, func(t *testing.T) {
			t.Parallel()
			deps := goList(t, "-deps", module+"/"+pkg)
			if len(deps) == 0 {
				t.Fatal("go list returned nothing")
			}
			for _, d := range deps {
				for _, f := range forbidden {
					if under(d, f) {
						t.Errorf("%s must not depend on %s", pkg, d)
					}
				}
			}
		})
	}
}

func TestContractIsPure(t *testing.T) {
	t.Parallel()
	pkg := module + "/internal/contract"
	for _, d := range goList(t, "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", pkg) {
		if d != pkg {
			t.Errorf("contract must use only the standard library, found %s", d)
		}
	}
	for _, d := range goList(t, "-f", `{{join .Imports "\n"}}`, pkg) {
		for _, f := range []string{"os", "net/http", "database/sql", "syscall"} {
			if under(d, f) || d == "net" {
				t.Errorf("contract must not do I/O, found import %s", d)
				break
			}
		}
	}
}

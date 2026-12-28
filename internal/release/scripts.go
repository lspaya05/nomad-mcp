package release

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lspaya05/nomad-mcp/scripts"
)

// Scripts returns install.sh and install.ps1 for a release, with its version and
// the SHA-256 of every program written into them. The line endings are fixed, so
// that every checkout renders the same bytes.
func Scripts(m Manifest) map[string][]byte {
	pairs := []string{"@VERSION@", m.Version}
	for _, f := range m.Files {
		key := strings.ToUpper(strings.ReplaceAll(f.Program+"_"+f.OS+"_"+f.Arch, "-", "_"))
		pairs = append(pairs, "@SHA_"+key+"@", f.SHA256)
	}
	r := strings.NewReplacer(pairs...)
	render := func(s string) []byte { return []byte(r.Replace(strings.ReplaceAll(s, "\r\n", "\n"))) }
	return map[string][]byte{"install.sh": render(scripts.Shell), "install.ps1": render(scripts.PowerShell)}
}

func writeScripts(m Manifest, dir string) error {
	for name, data := range Scripts(m) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

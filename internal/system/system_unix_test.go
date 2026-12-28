//go:build !windows

package system

import (
	"os"
	"syscall"
	"testing"
)

// Not parallel: the umask is the process's.
func TestWrittenFoldersAreReadableUnderAStrictUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	m := &Machine{Root: t.TempDir()}
	if err := m.Write("/etc/thing/inner/file", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/etc", "/etc/thing", "/etc/thing/inner"} {
		info, err := os.Stat(m.Path(p))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Errorf("%s is %v", p, info.Mode())
		}
	}
}

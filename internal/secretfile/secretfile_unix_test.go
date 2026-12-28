//go:build !windows

package secretfile

import (
	"os"
	"testing"
)

func setAccess(t *testing.T, path string, share bool) {
	t.Helper()
	mode := os.FileMode(0o600)
	if share {
		mode = 0o640
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/secretfile"
)

// The bridge must accept the token file the benchmark writes.
func TestRestrict(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("bench\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restrict(path); err != nil {
		t.Fatal(err)
	}
	if _, err := secretfile.ReadToken(path); err != nil {
		t.Error(err)
	}
}

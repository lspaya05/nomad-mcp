package hub_test

import (
	"bytes"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/hub"
)

func TestCopyDatabaseWhileTheHubRuns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, err := hub.OpenStore(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.AddClient(t.Context(), "c-logged"); err != nil {
		t.Fatal(err)
	}
	// As an older hub left it: the copy must not migrate.
	if err := store.SetSchemaVersion(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	var copied bytes.Buffer
	if err := hub.CopyDatabase(t.Context(), dir, &copied); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "hub.db")
	if err := os.WriteFile(path, copied.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var clients, version int
	if err := db.QueryRow("SELECT count(*) FROM clients WHERE name = 'c-logged'").Scan(&clients); err != nil || clients != 1 {
		t.Errorf("what was only in the log is missing: %d %v", clients, err)
	}
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 1 {
		t.Errorf("version %d %v", version, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "copy-*")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	if err := hub.CopyDatabase(t.Context(), t.TempDir(), io.Discard); err == nil {
		t.Error("copied a database that is not there")
	}
}

package hub_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/hub"
)

// A database of a hub without spawn gains its table and trigger, and keeps what
// it holds.
func TestUpgradeFromBeforeSpawn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	statements := append(append([]string{}, hub.MainMigrations...), "PRAGMA user_version = 4",
		"INSERT INTO clients (name, token_hash) VALUES ('kept', x'00')",
		"INSERT INTO hosts (client_id, pin_version) VALUES ('kept', 'v1.0.0')",
		"INSERT INTO certificates (client_id, expires_at) VALUES ('kept', 1)",
		`INSERT INTO runs (id, client_id, scope, request_id, input_hash, template, profile, digest, state, created_at)
		 VALUES ('r', 'kept', 's', 'q', 'h', 'go', 'small', 'd', 'running', 1)`)
	for _, statement := range statements {
		if _, err := old.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := hub.OpenStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".v4.bak"); err != nil {
		t.Error("no copy of the old database:", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range []string{
		"INSERT INTO spawns (run_id, agent, repo, revision, task) VALUES ('r', 'codex', 'x', 'y', 'the task')",
		"UPDATE runs SET state = 'passed' WHERE id = 'r'",
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	var version, kept int
	var task string
	if err := db.QueryRowContext(ctx, `SELECT (SELECT user_version FROM pragma_user_version),
		(SELECT COUNT(*) FROM runs JOIN hosts USING (client_id) JOIN certificates USING (client_id)),
		(SELECT task FROM spawns)`).Scan(&version, &kept, &task); err != nil {
		t.Fatal(err)
	}
	if version != 5 || kept != 1 || task != "" {
		t.Errorf("version %d, %d runs kept, task %q", version, kept, task)
	}
}

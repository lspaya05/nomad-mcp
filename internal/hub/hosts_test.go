package hub_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"database/sql"
	"log/slog"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

func TestPinsProtocolAndStaleHosts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, err := hub.OpenStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	tokens := map[string]string{}
	for _, name := range []string{"current", "behind", "old", "silent"} {
		if tokens[name], err = store.AddClient(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	digest := strings.Repeat("a", 64)
	for _, name := range []string{"current", "behind"} {
		if err := store.SetPin(ctx, name, "v1.1.0", digest); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range [][3]string{{"nobody", "v1.0.0", digest}, {"old", "1.0.0", digest}, {"old", "v1.0.0", "abc"}, {"old", "v1.0.0", ""}} {
		if err := store.SetPin(ctx, bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("pinned %v", bad)
		}
	}

	clock := fakes.NewClock()
	now := clock.Now()
	h := hub.New(store, hub.Policy{}, fakes.NewScheduler(), clock, slog.New(slog.DiscardHandler)).Handler()
	call := func(client, protocol, installed string) (int, contract.PinResponse, contract.ErrorResponse) {
		r := httptest.NewRequest(http.MethodGet, contract.PinPath(), nil)
		r.Header.Set(contract.HeaderAuthorization, contract.BearerPrefix+tokens[client])
		r.Header.Set(contract.HeaderProtocol, protocol)
		r.Header.Set(contract.HeaderVersion, installed)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var ok contract.PinResponse
		var failed contract.ErrorResponse
		_ = json.Unmarshal(w.Body.Bytes(), &ok)
		_ = json.Unmarshal(w.Body.Bytes(), &failed)
		return w.Code, ok, failed
	}

	code, pin, _ := call("current", "2", "v1.1.0")
	if code != 200 || pin.Version != "v1.1.0" || pin.ManifestDigest != digest || pin.Protocol != 2 || pin.MinProtocol != 1 {
		t.Errorf("pin %d %+v", code, pin)
	}
	call("behind", "2", "v1.0.0")
	// A bridge that sends no protocol is version 1, which is still accepted.
	if code, pin, _ := call("old", "", ""); code != 200 || pin.Version != "" {
		t.Errorf("previous protocol: %d %+v", code, pin)
	}
	for _, protocol := range []string{"0", "3", "x"} {
		code, _, failed := call("silent", protocol, "")
		if code == 200 || failed.Error.Code == "" {
			t.Errorf("protocol %q: %d %+v", protocol, code, failed)
		}
	}

	report := func(at time.Time) (map[string]string, int) {
		var b strings.Builder
		stale, err := store.HostReport(ctx, &b, at)
		if err != nil {
			t.Fatal(err)
		}
		lines := map[string]string{}
		for _, line := range strings.Split(b.String(), "\n") {
			if f := strings.Fields(line); len(f) > 0 {
				lines[f[0]] = line
			}
		}
		return lines, stale
	}
	lines, stale := report(now)
	for client, want := range map[string]string{
		"current": "ok", "behind": "not on the pinned version", "old": "old protocol", "silent": "never seen",
	} {
		if !strings.Contains(lines[client], want) {
			t.Errorf("%s: %q, want %q", client, lines[client], want)
		}
	}
	if stale != 3 {
		t.Errorf("%d stale", stale)
	}
	// An old bridge is forgotten a week after its last call.
	if lines, _ := report(now.Add(8 * 24 * time.Hour)); !strings.Contains(lines["old"], "ok") {
		t.Errorf("old after a week: %q", lines["old"])
	}

	if err := store.SetPin(ctx, "behind", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, pin, _ := call("behind", "2", "v1.0.0"); pin.Version != "" {
		t.Errorf("after clearing the pin: %+v", pin)
	}
}

// A database from the first schema is copied aside before the migration.
func TestBackupBeforeMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fresh := t.TempDir()
	store, err := hub.OpenStore(ctx, fresh)
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	if found, _ := filepath.Glob(filepath.Join(fresh, "*.bak")); len(found) != 0 {
		t.Fatalf("a new database was backed up: %v", found)
	}

	dir := t.TempDir()
	db1, err := sql.Open("sqlite", filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{hub.FirstMigration, "PRAGMA user_version = 1",
		"INSERT INTO clients (name, token_hash) VALUES ('kept', x'00')"} {
		if _, err := db1.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := db1.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = hub.OpenStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	backup := filepath.Join(dir, "hub.db.v1.bak")
	db, err := sql.Open("sqlite", backup)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, clients, hosts int
	for query, into := range map[string]*int{
		"PRAGMA user_version":                                   &version,
		"SELECT COUNT(*) FROM clients":                          &clients,
		"SELECT COUNT(*) FROM sqlite_master WHERE name='hosts'": &hosts,
	} {
		if err := db.QueryRowContext(ctx, query).Scan(into); err != nil {
			t.Fatal(err)
		}
	}
	if version != 1 || clients != 1 || hosts != 0 {
		t.Errorf("backup: version %d, %d clients, %d hosts tables", version, clients, hosts)
	}
}

// A hub that migrates while another process is backing up must not leave that
// process writing the new schema over the old one's copy.
func TestBackupAfterAnotherProcessMigrated(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	store, err := hub.OpenStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	path := filepath.Join(dir, "hub.db")
	good := path + ".v1.bak"
	if err := os.WriteFile(good, []byte("the other process's copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Version 1 was read, and the database is already newer.
	if err := store.CopyAside(ctx, path, 1); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(good); err != nil || string(data) != "the other process's copy" {
		t.Errorf("the backup was replaced: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

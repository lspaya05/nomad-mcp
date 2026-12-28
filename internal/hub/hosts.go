package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// hostsMigration holds what the hub knows about each client's host: the version
// pinned for it, what it reports as installed, and when its bridges last called.
// old_protocol_at is the last call with a protocol older than the hub's own.
const hostsMigration = `CREATE TABLE hosts (
	client_id       TEXT PRIMARY KEY REFERENCES clients(name),
	pin_version     TEXT NOT NULL DEFAULT '',
	pin_digest      TEXT NOT NULL DEFAULT '',
	installed       TEXT NOT NULL DEFAULT '',
	protocol        INTEGER NOT NULL DEFAULT 0,
	seen_at         INTEGER NOT NULL DEFAULT 0,
	old_protocol_at INTEGER NOT NULL DEFAULT 0
);`

// oldBridgeWindow is how long a call with an old protocol keeps a host stale.
const oldBridgeWindow = 7 * 24 * time.Hour

// backup copies an existing database aside before a migration changes it, to
// hub.db.v<old version>.bak.
func (s *Store) backup(ctx context.Context, path string) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == 0 || version >= len(migrations) {
		return nil
	}
	return s.copyAside(ctx, path, version)
}

// copyAside copies the database, which was at version when last read. Another
// process may have migrated it since: that copy is discarded, and the one that
// process made stands.
func (s *Store) copyAside(ctx context.Context, path string, version int) error {
	final := fmt.Sprintf("%s.v%d.bak", path, version)
	// Two processes may open the store at once, so each writes its own copy.
	tmp := fmt.Sprintf("%s.%d.tmp", final, os.Getpid())
	_ = os.Remove(tmp) // left by a crash
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	defer os.Remove(tmp)
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", tmp); err != nil {
		return fmt.Errorf("back up before the migration: %w", err)
	}
	copied, err := userVersion(ctx, tmp)
	if err != nil || copied != version {
		return err
	}
	return os.Rename(tmp, final)
}

func userVersion(ctx context.Context, path string) (version int, err error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	return version, err
}

// SetPin approves a release for a client. An empty version removes the pin.
func (s *Store) SetPin(ctx context.Context, client, version, digest string) error {
	if version != "" || digest != "" {
		if err := contract.ValidateVersion(version); err != nil {
			return err
		}
		if err := contract.ValidateDigest(digest); err != nil {
			return errors.New("the digest is the SHA-256 of manifest.json, as 64 lowercase hex digits")
		}
	}
	err := oneRow(s.db.ExecContext(ctx, `INSERT INTO hosts (client_id, pin_version, pin_digest)
		SELECT name, ?2, ?3 FROM clients WHERE name = ?1 AND revoked = 0
		ON CONFLICT (client_id) DO UPDATE SET pin_version = ?2, pin_digest = ?3`, client, version, digest))
	if errors.Is(err, errStale) {
		return fmt.Errorf("no active client named %q", client)
	}
	return err
}

func (s *Store) pin(ctx context.Context, client string) (version, digest string, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT pin_version, pin_digest FROM hosts WHERE client_id = ?", client).Scan(&version, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return version, digest, err
}

// seen records a call. A repeat within a minute writes nothing.
func (s *Store) seen(ctx context.Context, client string, protocol int, now time.Time) error {
	old := int64(0)
	if protocol < contract.Protocol {
		old = now.UnixMilli()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO hosts (client_id, protocol, seen_at, old_protocol_at) VALUES (?1, ?2, ?3, ?4)
		ON CONFLICT (client_id) DO UPDATE SET protocol = ?2, seen_at = ?3, old_protocol_at = MAX(old_protocol_at, ?4)
		WHERE protocol != ?2 OR seen_at <= ?3 - 60000`, client, protocol, now.UnixMilli(), old)
	return err
}

// clientPin serves contract.RoutePin and records the installed version.
func (h *Hub) clientPin(_ http.ResponseWriter, r *http.Request, clientID string) (any, error) {
	ctx := r.Context()
	if v := r.Header.Get(contract.HeaderVersion); contract.ValidateVersion(v) == nil {
		if _, err := h.store.db.ExecContext(ctx, "UPDATE hosts SET installed = ? WHERE client_id = ? AND installed != ?",
			v, clientID, v); err != nil {
			return nil, err
		}
	}
	version, digest, err := h.store.pin(ctx, clientID)
	if err != nil {
		return nil, err
	}
	return contract.PinResponse{Version: version, ManifestDigest: digest,
		Protocol: contract.Protocol, MinProtocol: contract.MinProtocol, CertDays: h.certDays(ctx)}, nil
}

// HostReport writes one line per active client and returns how many are stale.
func (s *Store) HostReport(ctx context.Context, w io.Writer, now time.Time) (stale int, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.name, COALESCE(h.pin_version, ''), COALESCE(h.installed, ''),
			COALESCE(h.protocol, 0), COALESCE(h.seen_at, 0), COALESCE(h.old_protocol_at, 0)
		FROM clients c LEFT JOIN hosts h ON h.client_id = c.name WHERE c.revoked = 0 ORDER BY c.name`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "CLIENT\tPINNED\tINSTALLED\tPROTOCOL\tLAST SEEN\tSTATUS")
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	for rows.Next() {
		var name, pinned, installed string
		var protocol int
		var seenAt, oldAt int64
		if err := rows.Scan(&name, &pinned, &installed, &protocol, &seenAt, &oldAt); err != nil {
			return 0, err
		}
		status, last, proto := "ok", "never", "-"
		if seenAt != 0 {
			last, proto = time.UnixMilli(seenAt).UTC().Format(time.RFC3339), strconv.Itoa(protocol)
		}
		switch {
		case seenAt == 0:
			status = "stale: never seen"
		case oldAt != 0 && now.Sub(time.UnixMilli(oldAt)) < oldBridgeWindow:
			status = "stale: a bridge with an old protocol called"
		case pinned != "" && installed != pinned:
			status = "stale: not on the pinned version"
		}
		if status != "ok" {
			stale++
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", name, dash(pinned), dash(installed), proto, last, status)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return stale, table.Flush()
}

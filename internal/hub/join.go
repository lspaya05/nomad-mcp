package hub

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// joinMigration holds invites until they are redeemed or expire. The bundle is
// sealed under the code, which the hub never sees.
const joinMigration = `CREATE TABLE invites (
	id         TEXT PRIMARY KEY,
	client_id  TEXT NOT NULL REFERENCES clients(name),
	sealed     BLOB NOT NULL,
	expires_at INTEGER NOT NULL
);`

// Invite is what `invite-store` records. The inviter, which runs as root, makes
// it; the hub service only ever sees the sealed bundle.
type Invite struct {
	Client    string    `json:"client"`
	TokenHash []byte    `json:"token_hash"`
	ID        string    `json:"id"`
	Sealed    []byte    `json:"sealed"`
	Expires   time.Time `json:"expires"`
	// CertExpires is when the certificate in the bundle stops working; zero for
	// a client.
	CertExpires time.Time `json:"cert_expires,omitzero"`
}

// TokenHash is what the hub keeps of a client's credential.
func TokenHash(token string) []byte { return hashToken(token) }

// AddInvite creates the client and its invite. It first revokes the clients of
// invites that expired unused, whose credentials nobody can ever have.
func (s *Store) AddInvite(ctx context.Context, v Invite, now time.Time) error {
	probe := contract.Identity{ClientID: v.Client, Scope: "pane:probe"}
	if probe.Validate() != nil || len(v.TokenHash) != 32 || len(v.ID) != 64 || len(v.Sealed) == 0 {
		return errors.New("the invite is incomplete")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		ms := now.UnixMilli()
		if _, err := tx.ExecContext(ctx, `UPDATE clients SET revoked = 1
			WHERE name IN (SELECT client_id FROM invites WHERE expires_at <= ?)`, ms); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM invites WHERE expires_at <= ?", ms); err != nil {
			return err
		}
		err := oneRow(tx.ExecContext(ctx, "INSERT INTO clients (name, token_hash) VALUES (?, ?) ON CONFLICT (name) DO NOTHING",
			v.Client, v.TokenHash))
		if errors.Is(err, errStale) {
			return errors.New("that client name was already used")
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO invites (id, client_id, sealed, expires_at) VALUES (?, ?, ?, ?)",
			v.ID, v.Client, v.Sealed, v.Expires.UnixMilli())
		if err == nil && !v.CertExpires.IsZero() {
			_, err = tx.ExecContext(ctx, "INSERT INTO certificates (client_id, expires_at) VALUES (?, ?)",
				v.Client, v.CertExpires.UnixMilli())
		}
		return err
	})
}

// redeem takes an invite out of the store. One statement, so of two machines
// that try at once only one gets it.
func (s *Store) redeem(ctx context.Context, id string, now time.Time) ([]byte, error) {
	var sealed []byte
	err := s.db.QueryRowContext(ctx, `DELETE FROM invites WHERE id = ? AND expires_at > ?
		AND client_id IN (SELECT name FROM clients WHERE revoked = 0) RETURNING sealed`, id, now.UnixMilli()).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errInvite
	}
	return sealed, err
}

// workerInstalled names the host of a client's certificate and drops the older
// ones of that host. With no host it drops the client's own: that machine runs
// no worker. A client without a certificate changes nothing.
func (s *Store) workerInstalled(ctx context.Context, client, host string) error {
	if host == "" {
		_, err := s.db.ExecContext(ctx, "DELETE FROM certificates WHERE client_id = ?", client)
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE certificates SET host = ? WHERE client_id = ?", host, client)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM certificates WHERE host = ? AND client_id != ?", host, client)
		return err
	})
}

// workerInstalled serves contract.RouteWorkerInstalled.
func (h *Hub) workerInstalled(w http.ResponseWriter, r *http.Request, clientID string) (any, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	var req contract.WorkerInstalledRequest
	if err := readJSON(r.Body, &req); err != nil {
		return nil, err
	}
	if len(req.Host) > maxHostBytes {
		return nil, contract.NewError(contract.CodeInvalidArgument, "the host name is too long")
	}
	return nil, h.store.workerInstalled(r.Context(), clientID, req.Host)
}

var (
	errInvite  = contract.NewError(contract.CodeInviteInvalid, "the code is not valid: it may be mistyped, used or older than 15 minutes; run invite again")
	errLimited = contract.NewError(contract.CodeRateLimited, "too many failed attempts to join; wait a minute")
)

// A minute may hold this many failed attempts from everyone together. The hub
// sits behind a local proxy, so it cannot tell callers apart.
const (
	joinFailures = 10
	joinWindow   = time.Minute
	maxHostBytes = 253
)

type limiter struct {
	sync.Mutex
	since  time.Time
	failed int
}

// fail counts a failed attempt and returns how many this window holds.
func (l *limiter) fail(now time.Time) int {
	l.Lock()
	defer l.Unlock()
	if now.Sub(l.since) >= joinWindow {
		l.since, l.failed = now, 0
	}
	l.failed++
	return l.failed
}

// join serves contract.RouteJoin.
func (h *Hub) join(w http.ResponseWriter, r *http.Request) (any, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	var req contract.JoinRequest
	if err := readJSON(r.Body, &req); err != nil {
		return nil, err
	}
	now := h.clock.Now()
	// The right code is always looked up: a limit on everyone would let any
	// device on the tailnet keep the owner from joining.
	if id, bad := hex.DecodeString(req.ID); bad == nil && len(id) == 32 {
		sealed, err := h.store.redeem(context.WithoutCancel(r.Context()), req.ID, now)
		if err == nil {
			return contract.JoinResponse{Sealed: sealed}, nil
		}
		if !errors.Is(err, errInvite) {
			return nil, err
		}
	}
	if h.joins.fail(now) > joinFailures {
		return nil, errLimited
	}
	return nil, errInvite
}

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

var (
	errInvite  = contract.NewError(contract.CodeInviteInvalid, "the code is not valid: it may be mistyped, used or older than 15 minutes; run invite again")
	errLimited = contract.NewError(contract.CodeRateLimited, "too many failed attempts to join; wait a minute")
)

// A minute may hold this many failed attempts from everyone together. The hub
// sits behind a local proxy, so it cannot tell callers apart.
const (
	joinFailures = 10
	joinWindow   = time.Minute
)

type limiter struct {
	sync.Mutex
	since  time.Time
	failed int
}

// join serves contract.RouteJoin.
func (h *Hub) join(w http.ResponseWriter, r *http.Request) (any, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	var req contract.JoinRequest
	if err := readJSON(r.Body, &req); err != nil {
		return nil, err
	}
	// Held across the lookup, so that simultaneous guesses are counted too.
	h.joins.Lock()
	defer h.joins.Unlock()
	now := h.clock.Now()
	if now.Sub(h.joins.since) >= joinWindow {
		h.joins.since, h.joins.failed = now, 0
	}
	if h.joins.failed >= joinFailures {
		return nil, errLimited
	}
	if id, err := hex.DecodeString(req.ID); err != nil || len(id) != 32 {
		h.joins.failed++
		return nil, errInvite
	}
	sealed, err := h.store.redeem(context.WithoutCancel(r.Context()), req.ID, now)
	if err != nil {
		if errors.Is(err, errInvite) {
			h.joins.failed++
		}
		return nil, err
	}
	return contract.JoinResponse{Sealed: sealed}, nil
}

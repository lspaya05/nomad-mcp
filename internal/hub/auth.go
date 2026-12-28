package hub

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

var errUnauthorized = contract.NewError(contract.CodeUnauthorized, "credential is not valid")

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// AddClient creates a client and returns its credential, which is not stored and
// cannot be shown again. Adding a revoked name gives it a new credential and the
// runs it had before.
func (s *Store) AddClient(ctx context.Context, name string) (string, error) {
	// The name is also a directory, so it must not be a Windows device either.
	probe := contract.Identity{ClientID: name, Scope: "pane:probe"}
	if probe.Validate() != nil || contract.ValidateSnapshotPath(name) != nil {
		return "", fmt.Errorf("client names are up to %d lowercase letters, digits and '-', starting with a letter, and not a reserved Windows name", contract.MaxNameBytes)
	}
	var random [32]byte
	rand.Read(random[:])
	token := base64.RawURLEncoding.EncodeToString(random[:])
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var revoked bool
		switch err := tx.QueryRowContext(ctx, "SELECT revoked FROM clients WHERE name = ?", name).Scan(&revoked); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case !revoked:
			return fmt.Errorf("client %s already exists; revoke it first to replace its credential", name)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO clients (name, token_hash) VALUES (?, ?)
			ON CONFLICT (name) DO UPDATE SET token_hash = excluded.token_hash, revoked = 0`, name, hashToken(token))
		return err
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// RevokeClient stops a client's credential from working. Its runs stay.
func (s *Store) RevokeClient(ctx context.Context, name string) error {
	err := oneRow(s.db.ExecContext(ctx, "UPDATE clients SET revoked = 1 WHERE name = ? AND revoked = 0", name))
	if errors.Is(err, errStale) {
		return fmt.Errorf("no active client named %q", name)
	}
	return err
}

// authenticate returns the client that a credential belongs to. It compares
// against every active hash in constant time.
func (s *Store) authenticate(ctx context.Context, token string) (string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT name, token_hash FROM clients WHERE revoked = 0")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	want, found := hashToken(token), ""
	for rows.Next() {
		var name string
		var hash []byte
		if err := rows.Scan(&name, &hash); err != nil {
			return "", err
		}
		if subtle.ConstantTimeCompare(hash, want) == 1 {
			found = name
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if found == "" {
		return "", errUnauthorized
	}
	return found, nil
}

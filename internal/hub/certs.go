package hub

import (
	"context"
	"math"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// certsMigration holds when each worker's certificate stops working. host is the
// worker's tailnet name, known once it joined.
const certsMigration = `CREATE TABLE certificates (
	client_id  TEXT PRIMARY KEY REFERENCES clients(name),
	host       TEXT NOT NULL DEFAULT '',
	expires_at INTEGER NOT NULL
);`

// Cert is a certificate that a worker holds.
type Cert struct {
	Client  string    `json:"client"`
	Host    string    `json:"host"`
	Expires time.Time `json:"expires"`
}

// Certificates lists the certificates of workers that joined and were not
// revoked, the soonest to expire first. One that expired long ago is taken to be
// gone.
func (s *Store) Certificates(ctx context.Context, now time.Time) ([]Cert, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.client_id, c.host, c.expires_at FROM certificates c
		JOIN clients cl ON cl.name = c.client_id
		WHERE cl.revoked = 0 AND c.client_id NOT IN (SELECT client_id FROM invites) AND c.expires_at > ?
		ORDER BY c.expires_at`, now.Add(-contract.CertWarnDays*24*time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	certs := []Cert{}
	for rows.Next() {
		var c Cert
		var ms int64
		if err := rows.Scan(&c.Client, &c.Host, &ms); err != nil {
			return nil, err
		}
		c.Expires = time.UnixMilli(ms).UTC()
		certs = append(certs, c)
	}
	return certs, rows.Err()
}

// certDays returns the days left before the first certificate of the cluster
// stops working, or nil while that is more than the warning time away.
func (h *Hub) certDays(ctx context.Context) *int {
	first := h.ServerCertExpiry
	certs, err := h.store.Certificates(ctx, h.clock.Now())
	if err != nil {
		h.log.Warn("certificates not read", "err", err)
	}
	if len(certs) > 0 && (first.IsZero() || certs[0].Expires.Before(first)) {
		first = certs[0].Expires
	}
	if first.IsZero() {
		return nil
	}
	days := int(math.Floor(first.Sub(h.clock.Now()).Hours() / 24))
	if days >= contract.CertWarnDays {
		return nil
	}
	return &days
}

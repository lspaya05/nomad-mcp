package hub

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// Layout of the data directory: snapshots/<client>/<digest> and
// runs/<run id>/<artifact>.
const (
	dirSnapshots = "snapshots"
	dirRuns      = "runs"
	dirTemp      = "tmp"
)

func (s *Store) snapshotPath(clientID, digest string) string {
	return filepath.Join(s.dir, dirSnapshots, clientID, digest)
}

func (s *Store) artifactPath(runID string, a contract.Artifact) string {
	return filepath.Join(s.dir, dirRuns, runID, string(a))
}

// upload is a received body waiting in a temporary file. The caller renames it
// into place or discards it.
type upload struct {
	path, digest string
	size         int
}

func (u upload) discard() { os.Remove(u.path) } // fails harmlessly after a rename

func (u upload) moveTo(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.Rename(u.path, path)
}

// receive streams a request body to a temporary file, refusing more than max
// bytes with the code tooLarge.
func (s *Store) receive(w http.ResponseWriter, r *http.Request, max int64, tooLarge contract.Code) (upload, error) {
	over := contract.NewError(tooLarge, "upload is too large")
	if r.ContentLength > max {
		return upload{}, over
	}
	f, err := os.CreateTemp(filepath.Join(s.dir, dirTemp), "upload-*")
	if err != nil {
		return upload{}, err
	}
	u := upload{path: f.Name()}
	hash := sha256.New()
	body := &readRecorder{r: http.MaxBytesReader(w, r.Body, max)}
	n, err := io.Copy(io.MultiWriter(f, hash), body)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	switch {
	case errors.As(body.err, new(*http.MaxBytesError)):
		err = over
	case body.err != nil || (err == nil && r.ContentLength >= 0 && n != r.ContentLength):
		err = contract.NewError(contract.CodeInvalidArgument, "upload is incomplete")
	}
	if err != nil {
		u.discard()
		return upload{}, err
	}
	u.size, u.digest = int(n), hex.EncodeToString(hash.Sum(nil))
	return u, nil
}

// readRecorder keeps the read error, to tell a bad request from a full disk.
type readRecorder struct {
	r   io.Reader
	err error
}

func (rr *readRecorder) Read(p []byte) (int, error) {
	n, err := rr.r.Read(p)
	if err != nil && err != io.EOF {
		rr.err = err
	}
	return n, err
}

// readAt returns up to max bytes of a file from offset, and the file's size. A
// removed file reads as empty.
func readAt(path string, offset, max int) ([]byte, int, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	buf := make([]byte, max)
	n, err := f.ReadAt(buf, int64(offset))
	if err != nil && err != io.EOF {
		return nil, 0, err
	}
	return buf[:n], int(info.Size()), nil
}

// keepSnapshot stores a verified upload for a client, making room within the
// client's limits first.
func (h *Hub) keepSnapshot(ctx context.Context, clientID string, u upload) error {
	h.files.Lock()
	defer h.files.Unlock()
	path := h.store.snapshotPath(clientID, u.digest)
	var evicted []string
	err := h.store.tx(ctx, func(tx *sql.Tx) error {
		var err error
		if evicted, err = h.makeRoom(ctx, tx, clientID, u); err != nil {
			return err
		}
		// A stored file already has these bytes, and may be being downloaded.
		if _, err := os.Stat(path); err != nil {
			if err := u.moveTo(path); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO snapshots (client_id, digest, size, uploaded_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (client_id, digest) DO UPDATE SET uploaded_at = excluded.uploaded_at`,
			clientID, u.digest, u.size, h.clock.Now().UnixMilli())
		return err
	})
	if err != nil {
		return err
	}
	for _, digest := range evicted {
		if err := os.Remove(h.store.snapshotPath(clientID, digest)); err != nil {
			h.log.Warn("evicted snapshot left for cleanup", "err", err)
		}
	}
	return nil
}

// makeRoom deletes the rows of the client's oldest unused snapshots until the
// upload fits, and returns their digests. If it cannot fit, nothing is deleted.
func (h *Hub) makeRoom(ctx context.Context, tx *sql.Tx, clientID string, u upload) ([]string, error) {
	var count int
	var total int64
	err := tx.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(SUM(size), 0) FROM snapshots WHERE client_id = ? AND digest <> ?",
		clientID, u.digest).Scan(&count, &total)
	if err != nil {
		return nil, err
	}
	fits := func() bool {
		return count < h.policy.MaxSnapshotsPerClient && total+int64(u.size) <= h.policy.MaxSnapshotBytesPerClient
	}
	if fits() {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT digest, size FROM snapshots WHERE client_id = ?1 AND digest <> ?2
		AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.client_id = ?1 AND r.digest = snapshots.digest
			AND r.state NOT IN (?3, ?4, ?5, ?6))
		ORDER BY uploaded_at, digest`, clientID, u.digest,
		contract.StatePassed, contract.StateFailed, contract.StateInfraError, contract.StateCanceled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var digests []string
	for !fits() && rows.Next() {
		var digest string
		var size int64
		if err := rows.Scan(&digest, &size); err != nil {
			return nil, err
		}
		digests, count, total = append(digests, digest), count-1, total-size
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if !fits() {
		return nil, contract.NewError(contract.CodePolicyDenied, "snapshot storage is full; wait for runs to finish")
	}
	for _, digest := range digests {
		if _, err := tx.ExecContext(ctx, "DELETE FROM snapshots WHERE client_id = ? AND digest = ?", clientID, digest); err != nil {
			return nil, err
		}
	}
	return digests, nil
}

// Cleanup removes snapshots uploaded or submitted, and logs and reports of runs
// ended, longer ago than the retention. Files of unfinished runs stay. Run rows
// stay, so a repeated request still finds its run.
func (h *Hub) Cleanup(ctx context.Context) error {
	cutoff := h.clock.Now().Add(-h.policy.Retention)
	return errors.Join(h.cleanupSnapshots(ctx, cutoff), h.cleanupArtifacts(ctx, cutoff))
}

func (h *Hub) cleanupSnapshots(ctx context.Context, cutoff time.Time) error {
	h.files.Lock()
	defer h.files.Unlock()
	_, err := h.store.db.ExecContext(ctx, `DELETE FROM snapshots WHERE uploaded_at < ? AND NOT EXISTS (
		SELECT 1 FROM runs r WHERE r.client_id = snapshots.client_id AND r.digest = snapshots.digest
		AND r.state NOT IN (?, ?, ?, ?))`, cutoff.UnixMilli(),
		contract.StatePassed, contract.StateFailed, contract.StateInfraError, contract.StateCanceled)
	if err != nil {
		return err
	}
	// Removing every file without a row also removes what a crash left behind.
	clients, err := os.ReadDir(filepath.Join(h.store.dir, dirSnapshots))
	if err != nil {
		return err
	}
	for _, c := range clients {
		files, err := os.ReadDir(filepath.Join(h.store.dir, dirSnapshots, c.Name()))
		if err != nil {
			return err
		}
		for _, f := range files {
			var one int
			err := h.store.db.QueryRowContext(ctx, "SELECT 1 FROM snapshots WHERE client_id = ? AND digest = ?", c.Name(), f.Name()).Scan(&one)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				if err := os.Remove(h.store.snapshotPath(c.Name(), f.Name())); err != nil {
					return err
				}
			case err != nil:
				return err
			}
		}
	}
	return nil
}

func (h *Hub) cleanupArtifacts(ctx context.Context, cutoff time.Time) error {
	dirs, err := os.ReadDir(filepath.Join(h.store.dir, dirRuns))
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if err := h.removeArtifacts(ctx, d.Name(), cutoff); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) removeArtifacts(ctx context.Context, runID string, cutoff time.Time) error {
	defer h.lock(runID)()
	r, err := h.store.run(ctx, runID)
	if err != nil {
		return err
	}
	if !r.State.Terminal() || r.FinishedAt >= cutoff.UnixMilli() {
		return nil
	}
	if err := os.RemoveAll(filepath.Join(h.store.dir, dirRuns, runID)); err != nil {
		return err
	}
	_, err = h.store.db.ExecContext(ctx, "UPDATE runs SET log_size = 0, junit_size = 0 WHERE id = ?", runID)
	return err
}

// RemovePartialUploads deletes what interrupted uploads left behind. Call it
// before serving.
func (s *Store) RemovePartialUploads() error {
	dir := filepath.Join(s.dir, dirTemp)
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := os.Remove(filepath.Join(dir, f.Name())); err != nil {
			return err
		}
	}
	return nil
}

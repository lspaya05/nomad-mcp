package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// migrations are applied in order, once each. Never edit a released entry.
var migrations = []string{
	`CREATE TABLE clients (
		name       TEXT PRIMARY KEY,
		token_hash BLOB NOT NULL,
		revoked    INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE snapshots (
		client_id   TEXT NOT NULL REFERENCES clients(name),
		digest      TEXT NOT NULL,
		size        INTEGER NOT NULL,
		uploaded_at INTEGER NOT NULL,
		PRIMARY KEY (client_id, digest)
	);
	CREATE TABLE runs (
		seq              INTEGER PRIMARY KEY AUTOINCREMENT,
		id               TEXT NOT NULL UNIQUE,
		client_id        TEXT NOT NULL REFERENCES clients(name),
		scope            TEXT NOT NULL,
		request_id       TEXT NOT NULL,
		input_hash       TEXT NOT NULL,
		template         TEXT NOT NULL,
		profile          TEXT NOT NULL,
		digest           TEXT NOT NULL,
		state            TEXT NOT NULL,
		reason           TEXT NOT NULL DEFAULT '',
		child_job_id     TEXT NOT NULL DEFAULT '',
		allocation_id    TEXT NOT NULL DEFAULT '',
		stop_sent        INTEGER NOT NULL DEFAULT 0,
		stop_pending     INTEGER NOT NULL DEFAULT 0,
		created_at       INTEGER NOT NULL,
		dispatched_at    INTEGER NOT NULL DEFAULT 0,
		last_dispatch_at INTEGER NOT NULL DEFAULT 0,
		finished_at      INTEGER NOT NULL DEFAULT 0,
		passed           INTEGER NOT NULL DEFAULT 0,
		failed           INTEGER NOT NULL DEFAULT 0,
		skipped          INTEGER NOT NULL DEFAULT 0,
		failed_test      TEXT NOT NULL DEFAULT '',
		failure_message  TEXT NOT NULL DEFAULT '',
		log_size         INTEGER NOT NULL DEFAULT 0,
		junit_size       INTEGER NOT NULL DEFAULT 0,
		UNIQUE (client_id, scope, request_id)
	);
	CREATE INDEX runs_by_client_state ON runs (client_id, state);`,
	hostsMigration,
	joinMigration,
	certsMigration,
	`CREATE TABLE spawns (
		run_id         TEXT PRIMARY KEY REFERENCES runs(id),
		agent          TEXT NOT NULL,
		repo           TEXT NOT NULL,
		revision       TEXT NOT NULL,
		task           TEXT NOT NULL,
		step           TEXT NOT NULL DEFAULT '',
		holder         TEXT NOT NULL DEFAULT '',
		node_id        TEXT NOT NULL DEFAULT '',
		machine        TEXT NOT NULL DEFAULT '',
		pane_id        TEXT NOT NULL DEFAULT '',
		panel_id       TEXT NOT NULL DEFAULT '',
		beat_at        INTEGER NOT NULL DEFAULT 0,
		ready_at       INTEGER NOT NULL DEFAULT 0,
		step_at        INTEGER NOT NULL DEFAULT 0,
		quarantined_at INTEGER NOT NULL DEFAULT 0,
		lost           INTEGER NOT NULL DEFAULT 0,
		quarantine     INTEGER NOT NULL DEFAULT 0,
		abort_reason   TEXT NOT NULL DEFAULT ''
	);
	-- A run that ends loses its task in the same write, however it ends.
	CREATE TRIGGER forget_spawn_task AFTER UPDATE OF state ON runs
	WHEN NEW.state IN ('passed', 'failed', 'infra_error', 'canceled')
	BEGIN
		UPDATE spawns SET task = '' WHERE run_id = NEW.id;
	END;`,
}

// errStale means the run left the expected state before the write.
var errStale = errors.New("run changed state concurrently")

// Store is the hub's data directory: the SQLite database and the files.
type Store struct {
	db  *sql.DB
	dir string
}

// OpenStore opens or creates the data directory and migrates the database. The
// server and the client commands may have it open at the same time.
func OpenStore(ctx context.Context, dir string) (*Store, error) {
	for _, d := range []string{dir, filepath.Join(dir, dirSnapshots), filepath.Join(dir, dirRuns), filepath.Join(dir, dirTemp)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	path := filepath.Join(dir, "hub.db")
	if strings.Contains(path, "?") {
		return nil, errors.New("the data directory path must not contain '?'")
	}
	// Create the file first so that it is private; SQLite would use the umask.
	f, err := os.OpenFile(path, os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_txlock=immediate"+
		"&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(FULL)&_pragma=secure_delete(1)")
	if err != nil {
		return nil, err
	}
	// One connection: the hub's load is small and writers never contend.
	db.SetMaxOpenConns(1)
	s := &Store{db: db, dir: dir}
	err = s.backup(ctx, path)
	if err == nil {
		err = s.migrate(ctx)
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version > len(migrations) {
			return fmt.Errorf("database version %d is newer than this hub", version)
		}
		for _, m := range migrations[version:] {
			if _, err := tx.ExecContext(ctx, m); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", len(migrations)))
		return err
	})
}

func (s *Store) tx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type run struct {
	ID, ClientID, Scope, RequestID, InputHash string
	Template, Profile, Digest                 string
	State                                     contract.State
	Reason, ChildID, AllocationID             string
	// Times are Unix milliseconds, 0 if it has not happened. DispatchedAt is the
	// first dispatch attempt and never changes afterwards.
	CreatedAt, DispatchedAt, LastDispatchAt, FinishedAt int64
	Counts                                              contract.Counts
	FailedTest, FailureMessage                          string
	LogSize, JUnitSize                                  int
	// StopSent means the scheduler accepted a Stop. StopPending means an ended
	// run's child is still to be stopped.
	StopSent, StopPending bool
}

const runColumns = `id, client_id, scope, request_id, input_hash, template, profile, digest, state, reason,
	child_job_id, allocation_id, created_at, dispatched_at, last_dispatch_at, finished_at,
	passed, failed, skipped, failed_test, failure_message, log_size, junit_size,
	stop_sent, stop_pending`

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// queryRun returns the run matching a WHERE clause, or sql.ErrNoRows.
func queryRun(ctx context.Context, q querier, where string, args ...any) (run, error) {
	var r run
	err := q.QueryRowContext(ctx, "SELECT "+runColumns+" FROM runs WHERE "+where, args...).Scan(
		&r.ID, &r.ClientID, &r.Scope, &r.RequestID, &r.InputHash, &r.Template, &r.Profile, &r.Digest, &r.State, &r.Reason,
		&r.ChildID, &r.AllocationID, &r.CreatedAt, &r.DispatchedAt, &r.LastDispatchAt, &r.FinishedAt,
		&r.Counts.Passed, &r.Counts.Failed, &r.Counts.Skipped, &r.FailedTest, &r.FailureMessage, &r.LogSize, &r.JUnitSize,
		&r.StopSent, &r.StopPending)
	return r, err
}

func (s *Store) run(ctx context.Context, id string) (run, error) {
	r, err := queryRun(ctx, s.db, "id = ?", id)
	if errors.Is(err, sql.ErrNoRows) {
		return run{}, contract.NotFound()
	}
	return r, err
}

// ownedRun returns a run only to the identity that owns it.
func (s *Store) ownedRun(ctx context.Context, who contract.Identity, id string) (run, error) {
	r, err := queryRun(ctx, s.db, "id = ? AND client_id = ? AND scope = ?", id, who.ClientID, string(who.Scope))
	if errors.Is(err, sql.ErrNoRows) {
		return run{}, contract.NotFound()
	}
	return r, err
}

// save writes a run's mutable columns if its stored state is still from. A change
// of state must be in the contract's table. Only bind writes the allocation.
func (s *Store) save(ctx context.Context, from contract.State, r run) error {
	if from != r.State && !contract.CanTransition(from, r.State) {
		return fmt.Errorf("run cannot move from %q to %q", from, r.State)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET state = ?, reason = ?, child_job_id = ?, stop_sent = ?, stop_pending = ?,
		dispatched_at = ?, last_dispatch_at = ?, finished_at = ?, passed = ?, failed = ?, skipped = ?,
		failed_test = ?, failure_message = ? WHERE id = ? AND state = ?`,
		r.State, r.Reason, r.ChildID, r.StopSent, r.StopPending, r.DispatchedAt, r.LastDispatchAt, r.FinishedAt,
		r.Counts.Passed, r.Counts.Failed, r.Counts.Skipped, r.FailedTest, r.FailureMessage, r.ID, from)
	return oneRow(res, err)
}

// bind ties a run to its first allocation. A run that has one keeps it.
func (s *Store) bind(ctx context.Context, r *run, allocationID string) error {
	err := oneRow(s.db.ExecContext(ctx, "UPDATE runs SET allocation_id = ? WHERE id = ? AND allocation_id = ''",
		allocationID, r.ID))
	if err != nil {
		return err
	}
	r.AllocationID = allocationID
	return nil
}

func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errStale
	}
	return nil
}

// claim moves a pending run to dispatching if its client has a free slot and no
// older run is waiting. Spawn runs and test runs have their own slots and queue.
// One statement, so two claims cannot take the same slot.
func (s *Store) claim(ctx context.Context, r *run, now time.Time, limit int) (bool, error) {
	ms := now.UnixMilli()
	err := oneRow(s.db.ExecContext(ctx, `UPDATE runs SET state = ?, reason = '', dispatched_at = ?, last_dispatch_at = ?
		WHERE id = ? AND state = ?
		AND (SELECT COUNT(*) FROM runs a WHERE a.client_id = runs.client_id AND a.state IN (?, ?, ?, ?)
			AND (a.template = ?) = (runs.template = ?)) < ?
		AND NOT EXISTS (SELECT 1 FROM runs p WHERE p.client_id = runs.client_id AND p.state = ? AND p.seq < runs.seq
			AND (p.template = ?) = (runs.template = ?))`,
		contract.StateDispatching, ms, ms, r.ID, contract.StatePending,
		contract.StateDispatching, contract.StateQueued, contract.StateRunning, contract.StateCanceling,
		contract.ReserveTemplate, contract.ReserveTemplate, limit,
		contract.StatePending, contract.ReserveTemplate, contract.ReserveTemplate))
	if errors.Is(err, errStale) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	r.State, r.Reason, r.DispatchedAt, r.LastDispatchAt = contract.StateDispatching, "", ms, ms
	return true, nil
}

// work lists the runs to drive, oldest first: those still waiting for a slot, and
// the others that have not ended or whose child is still to be stopped.
func (s *Store) work(ctx context.Context) (pending, active []string, err error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, state FROM runs WHERE state NOT IN (?, ?, ?, ?) OR stop_pending ORDER BY seq",
		contract.StatePassed, contract.StateFailed, contract.StateInfraError, contract.StateCanceled)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var state contract.State
		if err := rows.Scan(&id, &state); err != nil {
			return nil, nil, err
		}
		if state == contract.StatePending {
			pending = append(pending, id)
		} else {
			active = append(active, id)
		}
	}
	return pending, active, rows.Err()
}

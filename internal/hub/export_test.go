package hub

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// CrashAt makes the driver abandon its work once at the named point.
func (h *Hub) CrashAt(point string) {
	var done atomic.Bool
	h.crash = func(p string) bool { return p == point && done.CompareAndSwap(false, true) }
}

// Child returns the child job and allocation recorded for a run.
func (h *Hub) Child(ctx context.Context, runID string) (childID, allocationID string, err error) {
	r, err := h.store.run(ctx, runID)
	return r.ChildID, r.AllocationID, err
}

// State returns a run's state.
func (h *Hub) State(ctx context.Context, runID string) (contract.State, error) {
	r, err := h.store.run(ctx, runID)
	return r.State, err
}

// SetSchemaVersion fakes a database written by another version.
func (s *Store) SetSchemaVersion(ctx context.Context, v int) error {
	_, err := s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", v))
	return err
}

// Bind binds a run to an allocation, as the driver does for the first one.
func (h *Hub) Bind(ctx context.Context, runID, allocationID string) error {
	return h.store.bind(ctx, &run{ID: runID}, allocationID)
}

// FirstMigration makes a database as the first hub did.
var FirstMigration = migrations[0]

// CopyAside backs up a database that was at version when last read.
func (s *Store) CopyAside(ctx context.Context, path string, version int) error {
	return s.copyAside(ctx, path, version)
}

// MainMigrations is the schema of the hub before spawn.
var MainMigrations = migrations[:4]

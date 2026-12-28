package hub

import (
	"context"
	"fmt"
)

// CrashAt makes the driver abandon its work once at the named point.
func (h *Hub) CrashAt(point string) {
	done := false
	h.crash = func(p string) bool {
		if done || p != point {
			return false
		}
		done = true
		return true
	}
}

// Child returns the child job and allocation recorded for a run.
func (h *Hub) Child(ctx context.Context, runID string) (childID, allocationID string, err error) {
	r, err := h.store.run(ctx, runID)
	return r.ChildID, r.AllocationID, err
}

// SetSchemaVersion fakes a database written by another version.
func (s *Store) SetSchemaVersion(ctx context.Context, v int) error {
	_, err := s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", v))
	return err
}

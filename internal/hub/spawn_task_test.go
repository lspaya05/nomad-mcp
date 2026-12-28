package hub

import (
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// The task goes in the same write that ends its run: no crash or error between
// them can leave it behind.
func TestEndingARunAndForgettingItsTaskAreOneWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, err := OpenStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exec := func(query string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddClient(ctx, "pi"); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO runs (id, client_id, scope, request_id, input_hash, template, profile, digest, state, reason, created_at)
		VALUES ('r', 'pi', 'session:lead', 'q', 'h', 'reserve', 'small', '', 'running', '', 1)`)
	exec(`INSERT INTO spawns (run_id, agent, repo, revision, task) VALUES ('r', 'codex', 'app', 'sha', 'secret')`)
	// Nothing can clear the task now.
	exec(`CREATE TRIGGER stuck BEFORE UPDATE ON spawns BEGIN SELECT RAISE(ABORT, 'stuck'); END`)
	r, err := s.run(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	r.State = contract.StateInfraError
	if err := s.save(ctx, contract.StateRunning, r); err == nil {
		t.Fatal("the run ended and kept its task")
	}
	if r, err = s.run(ctx, "r"); err != nil || r.State != contract.StateRunning {
		t.Fatalf("%s %v", r.State, err)
	}
	exec(`DROP TRIGGER stuck`)
	r.State = contract.StateInfraError
	if err := s.save(ctx, contract.StateRunning, r); err != nil {
		t.Fatal(err)
	}
	if sp, err := s.spawn(ctx, "r"); err != nil || sp.Task != "" {
		t.Fatalf("task = %q, %v", sp.Task, err)
	}
}

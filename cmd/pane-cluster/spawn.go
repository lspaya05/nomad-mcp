package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/lspaya05/nomad-mcp/internal/bridge"
	"github.com/lspaya05/nomad-mcp/internal/clock"
)

// spawner starts watching a lead Session's spawn runs. Without runpane there is
// no spawn; the other tools do not need it.
func spawner(ctx context.Context, hub bridge.SpawnHub, sessionID, root string, log *slog.Logger) *bridge.Spawner {
	runpane, err := bridge.FindRunpane(os.LookupEnv)
	if err != nil {
		log.Warn("spawn is not offered", "error", err)
		return nil
	}
	s := bridge.NewSpawner(hub, runpane, clock.System{}, log, sessionID, root)
	s.Start(ctx)
	return s
}

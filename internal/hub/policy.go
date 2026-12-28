package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

const (
	defaultRetention     = 7 * 24 * time.Hour
	defaultMaxSnapshots  = 50
	defaultSnapshotBytes = 1 << 30
)

// Policy says what clients may run. It is read from a JSON file:
//
//	{
//	  "templates": ["go"],
//	  "profiles": ["small", "large"],
//	  "max_concurrent_per_client": 2,
//	  "max_queued": 20,
//	  "retention": "168h",
//	  "max_snapshots_per_client": 50,
//	  "max_snapshot_bytes_per_client": 1073741824,
//	  "spawn": {"enabled": false, "nodes": {"NODE_ID": "MACHINE"}, "max_per_client": 1}
//	}
type Policy struct {
	Templates []string
	Profiles  []string
	// MaxConcurrentPerClient bounds one client's runs that were sent to the
	// scheduler and have not ended. Further runs wait in the hub as pending.
	MaxConcurrentPerClient int
	// MaxQueued bounds the pending runs of all clients together.
	MaxQueued int
	// Retention is how long snapshots, logs and reports are kept.
	Retention time.Duration
	// MaxSnapshotsPerClient and MaxSnapshotBytesPerClient bound what one client
	// keeps stored. An upload over either removes that client's oldest snapshots
	// that no unfinished run uses, and is refused if that is not enough.
	MaxSnapshotsPerClient     int
	MaxSnapshotBytesPerClient int64
	// Spawn is off unless the file turns it on.
	Spawn SpawnPolicy
}

// SpawnPolicy says whether and where agents may be started. Turn it on only
// after "pane-cluster prove" passed on both clients.
type SpawnPolicy struct {
	Enabled bool `json:"enabled"`
	// Nodes maps a Nomad node ID to the Pane machine that it is, as
	// "runpane workspace list" names it. A node that is not listed gets no worker.
	Nodes map[string]string `json:"nodes"`
	// MaxPerClient bounds one client's spawn runs that have not ended.
	MaxPerClient int `json:"max_per_client"`
}

// ParsePolicy reads a policy. Unknown keys are errors. Only retention and the
// two snapshot limits may be left out.
func ParsePolicy(data []byte) (Policy, error) {
	var file struct {
		Templates              []string `json:"templates"`
		Profiles               []string `json:"profiles"`
		MaxConcurrentPerClient int      `json:"max_concurrent_per_client"`
		MaxQueued              *int     `json:"max_queued"`
		Retention              string   `json:"retention"`
		MaxSnapshots           *int     `json:"max_snapshots_per_client"`
		MaxSnapshotBytes       *int64   `json:"max_snapshot_bytes_per_client"`

		Spawn SpawnPolicy `json:"spawn"`
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&file); err != nil {
		return Policy{}, fmt.Errorf("policy: %w", err)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return Policy{}, errors.New("policy: unexpected data after the object")
	}
	p := Policy{
		Templates:              file.Templates,
		Profiles:               file.Profiles,
		MaxConcurrentPerClient: file.MaxConcurrentPerClient,
		Retention:              defaultRetention,
		Spawn:                  file.Spawn,
	}
	if s := p.Spawn; s.Enabled {
		if len(s.Nodes) == 0 || s.MaxPerClient < 1 {
			return Policy{}, errors.New("policy: spawn needs nodes and max_per_client of at least 1")
		}
		for node, machine := range s.Nodes {
			if node == "" || contract.ValidateSelector("machine", machine) != nil {
				return Policy{}, errors.New("policy: spawn.nodes maps node IDs to machine names without spaces")
			}
		}
	} else {
		p.Spawn.MaxPerClient = 0
	}
	switch {
	case slices.Contains(p.Templates, contract.ReserveTemplate):
		return Policy{}, errors.New("policy: the template " + contract.ReserveTemplate + " is for spawn only")
	case len(p.Templates) == 0 || slices.Contains(p.Templates, ""):
		return Policy{}, errors.New("policy: templates must list at least one name")
	case len(p.Profiles) == 0 || slices.Contains(p.Profiles, ""):
		return Policy{}, errors.New("policy: profiles must list at least one name")
	case p.MaxConcurrentPerClient < 1:
		return Policy{}, errors.New("policy: max_concurrent_per_client must be at least 1")
	case file.MaxQueued == nil || *file.MaxQueued < 0:
		return Policy{}, errors.New("policy: max_queued must be 0 or more")
	}
	p.MaxQueued = *file.MaxQueued
	p.MaxSnapshotsPerClient, p.MaxSnapshotBytesPerClient = defaultMaxSnapshots, defaultSnapshotBytes
	if n := file.MaxSnapshots; n != nil {
		p.MaxSnapshotsPerClient = *n
	}
	if n := file.MaxSnapshotBytes; n != nil {
		p.MaxSnapshotBytesPerClient = *n
	}
	if p.MaxSnapshotsPerClient < 1 || p.MaxSnapshotBytesPerClient < 1 {
		return Policy{}, errors.New("policy: the snapshot limits must be at least 1")
	}
	if file.Retention != "" {
		r, err := time.ParseDuration(file.Retention)
		if err != nil || r <= 0 {
			return Policy{}, errors.New("policy: retention must be a positive duration such as 168h")
		}
		p.Retention = r
	}
	return p, nil
}

package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
)

const defaultRetention = 7 * 24 * time.Hour

// Policy says what clients may run. It is read from a JSON file:
//
//	{
//	  "templates": ["go-test"],
//	  "profiles": ["small", "large"],
//	  "max_concurrent_per_client": 2,
//	  "max_queued": 20,
//	  "retention": "168h"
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
}

// ParsePolicy reads a policy. Unknown keys are errors. Only retention may be
// left out.
func ParsePolicy(data []byte) (Policy, error) {
	var file struct {
		Templates              []string `json:"templates"`
		Profiles               []string `json:"profiles"`
		MaxConcurrentPerClient int      `json:"max_concurrent_per_client"`
		MaxQueued              *int     `json:"max_queued"`
		Retention              string   `json:"retention"`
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
	}
	switch {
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
	if file.Retention != "" {
		r, err := time.ParseDuration(file.Retention)
		if err != nil || r <= 0 {
			return Policy{}, errors.New("policy: retention must be a positive duration such as 168h")
		}
		p.Retention = r
	}
	return p, nil
}

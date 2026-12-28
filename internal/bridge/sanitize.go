package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
)

// capture is one runpane call's output, kept for fixtures.
type capture struct {
	step string
	data []byte
}

// call runs a runpane command, keeps its output and decodes it.
func (p *prover) call(ctx context.Context, step string, out any, args ...string) error {
	data, err := runJSON(ctx, p.Runpane, out, args...)
	p.captured = append(p.captured, capture{step, data})
	return err
}

// writeCapture saves each output with everything identifying removed.
func (p *prover) writeCapture() error {
	if len(p.captured) == 0 {
		return nil
	}
	if err := os.MkdirAll(p.OutDir, 0o700); err != nil {
		return err
	}
	known := map[string]string{
		p.SessionID: "<session-id>", p.paneID: "<pane-id>", p.panelID: "<panel-id>",
		p.Machine: "<machine>", p.Revision: "<sha>",
	}
	delete(known, "")
	for i, c := range p.captured {
		data := sanitize(c.data, known, p.paneID)
		name := fmt.Sprintf("%02d-%s.json", i+1, c.step)
		if err := os.WriteFile(filepath.Join(p.OutDir, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// Keys whose string values are fixed words from Pane, not data.
var enumKeys = []string{
	"state", "code", "condition", "source", "status", "type", "agentType", "agent", "agentStatus", "agentState",
	"agentDetection", "strategy", "sequenceName", "enter", "evidence", "verification", "refresh", "activityStatus",
	"kind", "os", "outcome", "ownership",
}

var (
	enumValue = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,40}$`)
	plainKey  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,40}$`)
)

// otherPane reports whether v describes a Pane other than the proof's.
func otherPane(v any, own string) bool {
	m, _ := v.(map[string]any)
	id, ok := m["paneId"].(string)
	return ok && id != own
}

// sanitize keeps the shape of a JSON document and only what is known to be safe:
// numbers, booleans, fixed words and placeholders for the proof's own IDs. Any
// other string, which may hold a host, path, user or tailnet name, is replaced.
// Removing by allowlist cannot miss a field that a newer Pane adds. Entries of
// other Panes are dropped, and so is every "data" value, which is a worker's own
// JSON with its own keys.
func sanitize(data []byte, known map[string]string, ownPane string) []byte {
	var v any
	if json.Unmarshal(data, &v) != nil {
		return []byte("\"<not JSON>\"\n")
	}
	var walk func(key string, v any) any
	walk = func(key string, v any) any {
		switch v := v.(type) {
		case map[string]any:
			out := map[string]any{}
			for k, child := range v {
				name := k
				if !plainKey.MatchString(k) {
					name = "<key>"
				}
				if k == "data" {
					out[name] = "<data>"
					continue
				}
				out[name] = walk(k, child)
			}
			return out
		case []any:
			v = slices.DeleteFunc(v, func(child any) bool { return otherPane(child, ownPane) })
			for i, child := range v {
				v[i] = walk(key, child)
			}
			return v
		case string:
			if placeholder, ok := known[v]; ok {
				return placeholder
			}
			if slices.Contains(enumKeys, key) && enumValue.MatchString(v) {
				return v
			}
			return "<string>"
		}
		return v
	}
	// The values came from JSON, so they marshal.
	out, _ := json.MarshalIndent(walk("", v), "", "  ")
	return append(out, '\n')
}

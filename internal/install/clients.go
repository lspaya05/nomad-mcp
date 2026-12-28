package install

import (
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
)

const (
	serverName = "cluster"
	// oldServerName is what the README used to tell people to register.
	oldServerName = "pane-cluster"

	clientClaude = "claude"
	clientCodex  = "codex"
)

// codexEnvVars are the variables Codex must pass to the bridge, as in
// deploy/codex-config.toml.
var codexEnvVars = []string{
	"PANE_ORCHESTRATION_SESSION_ID",
	"PANE_SESSION_ID",
	"PANE_PANEL_ID",
	"PANE_SESSION_DIR",
	"PANE_WORKSPACE_PATH",
	"PANE_RUNPANE_BIN",
}

// A run uploads the whole snapshot before it answers.
const codexToolTimeout = 660

// servers is the part of a client's config that both formats share.
type servers interface {
	entry(name string) (map[string]any, bool, error)
}

// ours reports whether an entry starts our bridge: the only kind that may be
// replaced or removed.
func ours(entry map[string]any, launcher string) bool {
	command, _ := entry["command"].(string)
	base := path.Base(strings.ReplaceAll(command, `\`, "/"))
	var first string
	switch args := entry["args"].(type) {
	case []any:
		if len(args) > 0 {
			first, _ = args[0].(string)
		}
	case []string:
		if len(args) > 0 {
			first = args[0]
		}
	}
	return first == "bridge" && (command == launcher || base == "pane-cluster" || base == "pane-cluster.exe")
}

// wanted returns the entry to write: the existing one, or the old one being
// migrated, with our command and arguments. Other keys the user added stay.
func (e *Env) wanted(client string, existing map[string]any, hubURL string) map[string]any {
	entry := maps.Clone(existing)
	if entry == nil {
		entry = map[string]any{}
	}
	entry["command"] = e.Launcher()
	entry["args"] = []any{"bridge", "--hub", hubURL, "--credential-file", e.TokenFile()}
	switch client {
	case clientClaude:
		if _, ok := entry["type"]; !ok {
			entry["type"] = "stdio"
		}
	case clientCodex:
		vars, _ := entry["env_vars"].([]any)
		vars = slices.Clone(vars)
		for _, v := range codexEnvVars {
			if !slices.Contains(vars, any(v)) {
				vars = append(vars, v)
			}
		}
		entry["env_vars"] = vars
		if _, ok := entry["tool_timeout_sec"]; !ok {
			entry["tool_timeout_sec"] = int64(codexToolTimeout)
		}
	}
	return entry
}

// installed reports which clients are on this machine.
func (e *Env) installed() []string {
	var out []string
	has := func(program, path string) bool {
		if _, err := e.LookPath(program); err == nil {
			return true
		}
		_, err := os.Stat(path)
		return err == nil
	}
	if has("claude", e.claudeSettings()) {
		out = append(out, clientClaude)
	}
	if has("codex", e.codexHome()) {
		out = append(out, clientCodex)
	}
	return out
}

func (e *Env) clientConfig(client string) string {
	if client == clientClaude {
		return e.claudeSettings()
	}
	return e.codexConfig()
}

// registration is a planned change to one client's config.
type registration struct {
	*edit
	client     string
	addsServer bool // the file had no server list
	migrated   bool
}

// planRegister reads a client's config and works out the change, writing nothing.
func (e *Env) planRegister(client, hubURL string) (*registration, error) {
	ed, err := openEdit(e.clientConfig(client))
	if err != nil {
		return nil, err
	}
	r := &registration{edit: ed, client: client}
	err = r.plan(e, hubURL)
	if err != nil {
		return nil, fmt.Errorf("%s was left as it is: %w", ed.path, err)
	}
	return r, nil
}

func parseClient(client string, data []byte) (servers, error) {
	if client == clientClaude {
		return parseClaude(data)
	}
	return parseCodex(data)
}

// put returns data with one entry set, or removed when entry is nil.
func put(client string, data []byte, name string, entry map[string]any, dropEmpty bool) ([]byte, error) {
	if client == clientClaude {
		c, err := parseClaude(data)
		if err != nil {
			return nil, err
		}
		return c.with(name, entry, dropEmpty)
	}
	c, err := parseCodex(data)
	if err != nil {
		return nil, err
	}
	return c.with(name, entry)
}

func (r *registration) plan(e *Env, hubURL string) error {
	parsed, err := parseClient(r.client, r.before)
	if err != nil {
		return fmt.Errorf("it cannot be parsed: %w", err)
	}
	if c, ok := parsed.(*claudeFile); ok {
		r.addsServer = c.servers == nil
	}
	current, exists, err := parsed.entry(serverName)
	if err != nil {
		return err
	}
	if exists && !ours(current, e.Launcher()) {
		return fmt.Errorf("it has an MCP server %q that is not this one; remove or rename it", serverName)
	}
	old, oldExists, err := parsed.entry(oldServerName)
	if err != nil {
		return err
	}
	r.migrated = oldExists && ours(old, e.Launcher())
	base := current
	if !exists && r.migrated {
		base = old
	}
	entry := e.wanted(r.client, base, hubURL)

	after := r.before
	if r.migrated {
		// The new entry goes in first, so mcpServers is never left empty.
		if after, err = put(r.client, after, serverName, entry, false); err != nil {
			return err
		}
		if after, err = put(r.client, after, oldServerName, nil, false); err != nil {
			return err
		}
	} else if !exists || !sameValue(current, entry) {
		if after, err = put(r.client, after, serverName, entry, false); err != nil {
			return err
		}
	} else {
		return nil
	}
	r.after = after
	return nil
}

// planUnregister removes our entry, if the config still holds it.
func (e *Env) planUnregister(client string, rec registered) (*edit, error) {
	ed, err := openEdit(rec.Path)
	if err != nil || !ed.existed {
		return ed, err
	}
	parsed, err := parseClient(client, ed.before)
	if err == nil {
		var current map[string]any
		var exists bool
		current, exists, err = parsed.entry(serverName)
		if err == nil && exists {
			if command, _ := current["command"].(string); command == e.Launcher() {
				ed.after, err = put(client, ed.before, serverName, nil, rec.AddedServers)
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("%s was left as it is: %w", ed.path, err)
	}
	return ed, nil
}

package install

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/lspaya05/nomad-mcp/internal/release"
)

// Both fixtures hold Pane's own entry and layout that a rewrite would lose.
const (
	claudeBefore = `{
  "numStartups": 12,
  "big": 12345678901234567890,
  "mcpServers": {
    "pane": {"type":"stdio", "command": "C:\\Pane\\Pane.exe",
        "args": [ "cli.js", "mcp" ], "env": {"ELECTRON_RUN_AS_NODE": "1"}}
  },
  "projects": { "/x": { "mcpServers": { "cluster": {"command": "other"} } } }
}
`
	codexBefore = `# my settings
model = "x"

[projects.'c:\users\someone\repo']
trust_level = "trusted"

[mcp_servers.pane]
# Managed by Pane (Settings > AI & Agents). Pane rewrites this table on launch.
command = "C:\\Pane\\Pane.exe"
args = ["cli.js", "mcp"]
env_vars = ["PANE_SESSION_ID"]
tool_timeout_sec = 86400

[notice]
text = """
[mcp_servers.cluster]
"""
`
)

func withClients(m *machine) (claude, codex string) {
	claude, codex = m.env.claudeSettings(), m.env.codexConfig()
	m.write(claude, claudeBefore)
	m.write(codex, codexBefore)
	return claude, codex
}

func parsedServers(t *testing.T, claude, codex string) (map[string]any, map[string]any) {
	t.Helper()
	doc, err := decodeJSON([]byte(claude))
	if err != nil {
		t.Fatalf("claude: %v\n%s", err, claude)
	}
	var tomlDoc map[string]any
	if _, err := toml.Decode(codex, &tomlDoc); err != nil {
		t.Fatalf("codex: %v\n%s", err, codex)
	}
	return doc["mcpServers"].(map[string]any), tomlDoc["mcp_servers"].(map[string]any)
}

func TestInstallTwiceAndUninstall(t *testing.T) {
	t.Parallel()
	for _, goos := range []string{"linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, goos)
			claude, codex := withClients(m)
			p := makeRelease(t, "v1.0.0", goos, nil)
			o := m.options(p)
			o.Schedule = true
			asked := 0
			o.Token = func() (string, error) { asked++; return token, nil }
			if err := m.env.Install(t.Context(), o); err != nil {
				t.Fatalf("%v\n%s", err, m.out)
			}

			// Ours is added, everything else is byte for byte.
			gotClaude, gotCodex := m.read(claude), m.read(codex)
			c, x := parsedServers(t, gotClaude, gotCodex)
			for client, entry := range map[string]any{"claude": c["cluster"], "codex": x["cluster"]} {
				e := entry.(map[string]any)
				args := e["args"].([]any)
				if e["command"] != m.env.Launcher() || len(args) != 5 || args[0] != "bridge" ||
					args[2] != "https://hub.example" || args[4] != m.env.TokenFile() {
					t.Errorf("%s entry %v", client, e)
				}
			}
			codexEntry := x["cluster"].(map[string]any)
			if vars := codexEntry["env_vars"].([]any); len(vars) != 6 || codexEntry["tool_timeout_sec"] != int64(660) {
				t.Errorf("codex entry %v", codexEntry)
			}
			if !strings.HasPrefix(gotCodex, codexBefore) {
				t.Errorf("codex config was rewritten:\n%s", gotCodex)
			}
			head, tail, _ := strings.Cut(claudeBefore, "\n  },\n")
			if !strings.HasPrefix(gotClaude, head+",") || !strings.HasSuffix(gotClaude, "\n  },\n"+tail) {
				t.Errorf("claude config was rewritten:\n%s", gotClaude)
			}
			if m.read(claude+backupSuffix) != claudeBefore || m.read(codex+backupSuffix) != codexBefore {
				t.Error("no backup of the config")
			}
			if m.read(m.env.TokenFile()) != token+"\n" {
				t.Error("token not stored")
			}
			for _, skillPath := range []string{m.env.claudeSkill(), m.env.codexSkill()} {
				if m.read(skillPath) != string(skill) {
					t.Errorf("no skill at %s", skillPath)
				}
			}
			if got := m.launched(); got != "v1.0.0" {
				t.Errorf("launched %s", got)
			}

			before, commands := m.tree(), len(m.commands)
			if err := m.env.Install(t.Context(), o); err != nil {
				t.Fatal(err)
			}
			if after := m.tree(); !maps.Equal(before, after) {
				t.Errorf("the second install changed files:\n%v\n%v", before, after)
			}
			if asked != 1 || len(m.commands) != commands {
				t.Errorf("asked for the token %d times; commands %v", asked, m.commands[commands:])
			}

			if err := m.env.Uninstall(t.Context()); err != nil {
				t.Fatalf("%v\n%s", err, m.out)
			}
			if got := m.read(claude); got != claudeBefore {
				t.Errorf("claude after uninstall:\n%s", got)
			}
			if got := m.read(codex); got != codexBefore {
				t.Errorf("codex after uninstall:\n%q", got)
			}
			left := slices.Sorted(maps.Keys(m.tree()))
			for _, f := range left {
				if !strings.HasSuffix(f, backupSuffix) && f != ".claude.json" && f != ".codex/config.toml" {
					t.Errorf("uninstall left %s (all: %v)", f, left)
				}
			}
			if len(m.tasks) != 0 {
				t.Error("the scheduled task is left")
			}
		})
	}
}

func TestSchedule(t *testing.T) {
	t.Parallel()
	for goos, want := range map[string][]string{
		"linux": {"systemctl --user daemon-reload", "systemctl --user enable --now pane-cluster-update.timer",
			"systemctl --user disable --now pane-cluster-update.timer", "systemctl --user daemon-reload"},
		"windows": {"schtasks /Query", "schtasks /Create /TN pane-cluster-update /SC HOURLY /TR", "schtasks /Query",
			"schtasks /Delete /TN pane-cluster-update /F"},
	} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, goos)
			// Without --schedule nothing is scheduled.
			m.install("v1.0.0")
			if len(m.commands) != 0 {
				t.Fatalf("scheduled without being asked: %v", m.commands)
			}
			o := m.options(makeRelease(t, "v1.0.0", goos, nil))
			o.Schedule = true
			if err := m.env.Install(t.Context(), o); err != nil {
				t.Fatal(err)
			}
			unit := filepath.Join(m.env.Home, ".config", "systemd", "user", service)
			if goos == "linux" && !strings.Contains(m.read(unit), `ExecStart="`+m.env.Launcher()+`" update`) {
				t.Errorf("unit:\n%s", m.read(unit))
			}
			if err := m.env.Uninstall(t.Context()); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range m.commands {
				got = append(got, strings.Join(c, " "))
			}
			if len(got) != len(want) {
				t.Fatalf("commands %q", got)
			}
			for i := range want {
				if !strings.HasPrefix(got[i], want[i]) {
					t.Errorf("command %d is %q, want %q", i, got[i], want[i])
				}
			}
			if _, err := os.Stat(unit); !errors.Is(err, fs.ErrNotExist) {
				t.Error("unit left behind")
			}
		})
	}
}

func TestPaths(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	other := t.TempDir()
	at := func(parts ...string) string { return filepath.Join(append([]string{home}, parts...)...) }
	for name, tc := range map[string]struct {
		goos                                 string
		vars                                 map[string]string
		launcher, claude, codex, claudeSkill string
	}{
		"linux": {"linux", nil, at(".local", "share", "pane-cluster", "bin", "pane-cluster"),
			at(".claude.json"), at(".codex", "config.toml"), at(".claude", "skills", "pane-cluster", "SKILL.md")},
		"windows": {"windows", nil, at("AppData", "Local", "pane-cluster", "bin", "pane-cluster.exe"),
			at(".claude.json"), at(".codex", "config.toml"), at(".claude", "skills", "pane-cluster", "SKILL.md")},
		"moved": {"linux", map[string]string{"XDG_DATA_HOME": other, "CLAUDE_CONFIG_DIR": other, "CODEX_HOME": other},
			filepath.Join(other, "pane-cluster", "bin", "pane-cluster"), filepath.Join(other, ".claude.json"),
			filepath.Join(other, "config.toml"), filepath.Join(other, "skills", "pane-cluster", "SKILL.md")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := &Env{GOOS: tc.goos, Home: home, Getenv: func(k string) string { return tc.vars[k] }}
			for what, got := range map[string][2]string{
				"launcher":    {e.Launcher(), tc.launcher},
				"claude":      {e.claudeSettings(), tc.claude},
				"codex":       {e.codexConfig(), tc.codex},
				"skill":       {e.claudeSkill(), tc.claudeSkill},
				"token":       {e.TokenFile(), at(".config", "pane-cluster", "token")},
				"codex skill": {e.codexSkill(), at(".agents", "skills", "pane-cluster", "SKILL.md")},
			} {
				if got[0] != got[1] {
					t.Errorf("%s is %s, want %s", what, got[0], got[1])
				}
			}
		})
	}
}

// An installed program finds its installation without the variables that placed
// it, as a scheduled update has to.
func TestRootOf(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	moved := t.TempDir()
	m.vars["XDG_DATA_HOME"], m.vars["LOCALAPPDATA"] = moved, moved
	m.install("v1.0.0")
	target, _, err := Target(m.env.Launcher())
	if err != nil {
		t.Fatal(err)
	}
	if root, ok := RootOf(target); !ok || root != filepath.Join(moved, "pane-cluster") {
		t.Errorf("root %q %v", root, ok)
	}
	for _, exe := range []string{m.env.Launcher(), filepath.Join(moved, "versions", "v1.0.0", "x")} {
		if root, ok := RootOf(exe); ok {
			t.Errorf("%s is not an installed version, got %s", exe, root)
		}
	}
	m.env.RootDir, m.vars["XDG_DATA_HOME"], m.vars["LOCALAPPDATA"] = filepath.Join(moved, "pane-cluster"), "", ""
	m.pin("v1.1.0")
	m.update()
	if got := m.launched(); got != "v1.1.0" {
		t.Errorf("launched %s", got)
	}
}

func TestUserEditsSurviveARepeatInstall(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	claude, codex := withClients(m)
	m.install("v1.0.0")
	m.write(m.env.claudeSkill(), "my own words\n")
	m.write(codex, strings.Replace(m.read(codex), "tool_timeout_sec = 660", "tool_timeout_sec = 900\nstartup_timeout_sec = 30", 1))
	m.write(claude, strings.Replace(m.read(claude), `"type": "stdio"`, `"type": "stdio", "timeout": 5`, 1))
	wantClaude, wantCodex := m.read(claude), m.read(codex)

	m.install("v1.0.0")
	if m.read(claude) != wantClaude || m.read(codex) != wantCodex || m.read(m.env.claudeSkill()) != "my own words\n" {
		t.Errorf("a repeat install replaced edits:\n%s\n%s", m.read(claude), m.read(codex))
	}

	// A new hub changes our arguments and keeps the rest.
	o := m.options(makeRelease(t, "v1.0.0", runtime.GOOS, nil))
	o.Hub = "https://other.example"
	if err := m.env.Install(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	c, x := parsedServers(t, m.read(claude), m.read(codex))
	ce, xe := c["cluster"].(map[string]any), x["cluster"].(map[string]any)
	if ce["args"].([]any)[2] != "https://other.example" || xe["args"].([]any)[2] != "https://other.example" ||
		ce["timeout"] == nil || xe["startup_timeout_sec"] == nil || xe["tool_timeout_sec"] != int64(900) {
		t.Errorf("entries %v %v", ce, xe)
	}
	if !strings.HasPrefix(m.read(codex), codexBefore) {
		t.Errorf("codex:\n%s", m.read(codex))
	}

	if err := m.env.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if m.read(m.env.claudeSkill()) != "my own words\n" {
		t.Error("uninstall removed an edited skill")
	}
	if m.read(claude) != claudeBefore || m.read(codex) != codexBefore {
		t.Errorf("after uninstall:\n%s\n%q", m.read(claude), m.read(codex))
	}
}

func TestOldEntry(t *testing.T) {
	t.Parallel()
	const (
		ourJSON    = `{"mcpServers": {"pane-cluster": {"type": "stdio", "command": "/usr/local/bin/pane-cluster", "args": ["bridge", "--hub", "x"], "env": {"A": "1"}}, "pane": {"command": "p"}}}` + "\n"
		theirJSON  = `{"mcpServers": {"pane-cluster": {"command": "/usr/bin/something", "args": ["bridge"]}}}` + "\n"
		ourTOML    = "# from deploy/\n[mcp_servers.pane-cluster]\ncommand = 'C:\\x\\pane-cluster.exe'\nargs = [\n  \"bridge\",\n  \"--hub\",\n  \"x\",\n]\ntool_timeout_sec = 700\n\n[mcp_servers.pane-cluster.env]\nA = \"1\"\n\n# Pane's\n[mcp_servers.pane]\ncommand = \"p\"\n"
		theirTOML  = "[mcp_servers.pane-cluster]\ncommand = \"/usr/local/bin/pane-cluster\"\nargs = [\"serve\"]\n"
		panesBlock = "# Pane's\n[mcp_servers.pane]\ncommand = \"p\"\n"
	)
	for name, tc := range map[string]struct {
		claude, codex string
		migrated      bool
	}{
		"ours":   {ourJSON, ourTOML, true},
		"theirs": {theirJSON, theirTOML, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, runtime.GOOS)
			m.write(m.env.claudeSettings(), tc.claude)
			m.write(m.env.codexConfig(), tc.codex)
			m.install("v1.0.0")
			c, x := parsedServers(t, m.read(m.env.claudeSettings()), m.read(m.env.codexConfig()))
			for client, list := range map[string]map[string]any{"claude": c, "codex": x} {
				_, old := list["pane-cluster"]
				if old == tc.migrated || list["cluster"] == nil {
					t.Errorf("%s servers %v", client, list)
				}
				if tc.migrated && list["cluster"].(map[string]any)["env"].(map[string]any)["A"] != "1" {
					t.Errorf("%s lost the old entry's settings: %v", client, list["cluster"])
				}
			}
			if tc.migrated {
				if x["cluster"].(map[string]any)["tool_timeout_sec"] != int64(700) || c["pane"] == nil {
					t.Errorf("entries %v %v", c, x)
				}
				if !strings.Contains(m.read(m.env.codexConfig()), panesBlock) {
					t.Errorf("Pane's table changed:\n%s", m.read(m.env.codexConfig()))
				}
			} else if !strings.HasPrefix(m.read(m.env.codexConfig()), tc.codex) {
				t.Errorf("another program's entry changed:\n%s", m.read(m.env.codexConfig()))
			}
		})
	}
}

// Anything that cannot be edited safely stops install before it writes a thing.
func TestInstallRefuses(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		claude, codex string
		change        func(m *machine, o *Options, p pack)
		err           string
	}{
		"claude unparseable": {claude: "{ broken", codex: codexBefore, err: "cannot be parsed"},
		"codex unparseable":  {claude: claudeBefore, codex: "a = 'unterminated", err: "cannot be parsed"},
		"claude has another cluster": {claude: `{"mcpServers": {"cluster": {"command": "kubectl-mcp"}}}`, codex: codexBefore,
			err: "is not this one"},
		"codex has another cluster": {claude: claudeBefore, codex: "[mcp_servers.cluster]\nurl = \"https://x\"\n",
			err: "is not this one"},
		"codex entry that cannot be edited": {claude: claudeBefore,
			codex: "mcp_servers = { cluster = { command = \"/x/pane-cluster\", args = [\"bridge\"] } }\n",
			err:   "cannot be edited safely"},
		"tampered package": {claude: claudeBefore, codex: codexBefore, err: "does not match",
			change: func(m *machine, o *Options, p pack) {
				data := append([]byte(nil), p[binaryName]...)
				data[0] ^= 1
				m.write(filepath.Join(o.Package, binaryName), string(data))
			}},
		"tampered manifest": {claude: claudeBefore, codex: codexBefore, err: "signature is not valid",
			change: func(m *machine, o *Options, p pack) {
				m.write(filepath.Join(o.Package, release.ManifestName), string(p[release.ManifestName])+" ")
			}},
		"no release key": {claude: claudeBefore, codex: codexBefore, err: "no release public key",
			change: func(m *machine, _ *Options, _ pack) { m.env.Keys = nil }},
		"wrong token": {claude: claudeBefore, codex: codexBefore, err: "rejected the credential",
			change: func(_ *machine, o *Options, _ pack) {
				o.Token = func() (string, error) { return "nope", nil }
			}},
		"token with a space": {claude: claudeBefore, codex: codexBefore, err: "printable ASCII",
			change: func(_ *machine, o *Options, _ pack) {
				o.Token = func() (string, error) { return "two words", nil }
			}},
		"old hub": {claude: claudeBefore, codex: codexBefore, err: "upgrade the hub first",
			change: func(m *machine, _ *Options, _ pack) { m.hub.min, m.hub.max = 3, 4 }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, runtime.GOOS)
			m.write(m.env.claudeSettings(), tc.claude)
			m.write(m.env.codexConfig(), tc.codex)
			p := makeRelease(t, "v1.0.0", runtime.GOOS, nil)
			o := m.options(p)
			if tc.change != nil {
				tc.change(m, &o, p)
			}
			err := m.env.Install(t.Context(), o)
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("error %v, want %q", err, tc.err)
			}
			if m.read(m.env.claudeSettings()) != tc.claude || m.read(m.env.codexConfig()) != tc.codex {
				t.Error("a config changed")
			}
			for _, path := range []string{m.env.TokenFile(), m.env.Launcher(), m.env.claudeSkill()} {
				if _, err := os.Stat(path); err == nil {
					t.Errorf("%s was written", path)
				}
			}
		})
	}
}

func TestInstallWithOneOrNoClient(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	m.env.LookPath = func(name string) (string, error) {
		if name == "claude" {
			return name, nil
		}
		return "", fs.ErrNotExist
	}
	m.install("v1.0.0")
	c, err := decodeJSON([]byte(m.read(m.env.claudeSettings())))
	if err != nil || c["mcpServers"].(map[string]any)["cluster"] == nil {
		t.Fatalf("claude: %v %v", c, err)
	}
	for _, path := range []string{m.env.codexConfig(), m.env.codexSkill()} {
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s written for a client that is not installed", path)
		}
	}
	if err := m.env.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.env.claudeSettings()); err == nil {
		t.Error("the config that install created is left")
	}
}

func TestInstallKeepsVersionAndToken(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	// A token stored by hand, as the README described before.
	m.write(m.env.TokenFile(), token+"\n")
	if runtime.GOOS == "windows" {
		if err := os.Remove(m.env.TokenFile()); err != nil {
			t.Fatal(err)
		}
		if err := writePrivate(m.env.TokenFile(), token); err != nil {
			t.Fatal(err)
		}
	}
	m.install("v1.1.0")
	err := m.env.Install(t.Context(), m.options(makeRelease(t, "v1.0.0", runtime.GOOS, nil)))
	if err == nil || !strings.Contains(err.Error(), "older") || m.launched() != "v1.1.0" {
		t.Errorf("an older package: %v, launched %s", err, m.launched())
	}
	// The same version with other content never replaces the installed one.
	other := makeRelease(t, "v1.1.0", runtime.GOOS, func(mf *release.Manifest) { mf.Go = "other" })
	err = m.env.Install(t.Context(), m.options(other))
	if err == nil || !strings.Contains(err.Error(), "other content") || m.launched() != "v1.1.0" {
		t.Errorf("changed content: %v, launched %s", err, m.launched())
	}
	m.install("v1.2.0")
	if p := m.pointer(); p.Current != "v1.2.0" || p.Previous != "v1.1.0" {
		t.Errorf("pointer %+v", p)
	}
	if err := m.env.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.env.TokenFile()); err != nil {
		t.Error("uninstall removed a token it did not create")
	}
}

func TestUninstallKeepsARunningVersion(t *testing.T) {
	t.Parallel()
	m := newMachine(t, runtime.GOOS)
	m.install("v1.0.0")
	b := m.startBridge()
	b.expect("running v1.0.0")
	if err := m.env.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := m.versions(); got != "v1.0.0" {
		t.Errorf("versions %q", got)
	}
	b.stop()
	if err := m.env.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.env.Root()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("root left: %v", err)
	}
	if err := m.env.Update(t.Context()); !errors.Is(err, errNotInstalled) {
		t.Errorf("update after uninstall: %v", err)
	}
}

// Package install places verified releases of the bridge on a host, side by side
// by version behind a stable launcher, and registers it with the agent clients.
//
// Everything it touches is derived from an Env, so tests use a temporary home.
package install

import (
	"context"
	"io"
	"net/http"
	"path/filepath"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/release"
)

// Hub is what install and update ask the hub.
type Hub interface {
	// Pin returns the approved release and reports the installed version. It
	// fails when the hub rejects the credential.
	Pin(ctx context.Context, installed string) (contract.PinResponse, error)
}

// DefaultReleases is where update downloads a pinned release from.
const DefaultReleases = "https://github.com/lspaya05/nomad-mcp/releases/download"

// Env is the machine an installation is on.
type Env struct {
	GOOS, GOARCH string
	Home         string
	// RootDir overrides where the installation is: an installed program knows,
	// also when a scheduled run lacks the variables that chose the place.
	RootDir string
	Getenv  func(string) string
	// LookPath finds a program, as exec.LookPath does.
	LookPath func(string) (string, error)
	// Command runs a system tool and returns its combined output.
	Command func(ctx context.Context, name string, args ...string) ([]byte, error)
	// NewHub connects to the hub at url with the token.
	NewHub    func(url, token string) (Hub, error)
	Keys      release.Keys
	Releases  string // base URL of release downloads
	Transport http.RoundTripper
	Out       io.Writer

	// crash lets tests abandon an operation where a real crash would.
	crash func(step string) error
}

func (e *Env) step(name string) error {
	if e.crash == nil {
		return nil
	}
	return e.crash(name)
}

func (e *Env) windows() bool { return e.GOOS == "windows" }

// dir returns the directory named by a variable, or the fallback under Home.
func (e *Env) dir(variable string, fallback ...string) string {
	if d := e.Getenv(variable); filepath.IsAbs(d) {
		return d
	}
	return filepath.Join(append([]string{e.Home}, fallback...)...)
}

// Root holds the launcher, the versions and the install record.
func (e *Env) Root() string {
	if e.RootDir != "" {
		return e.RootDir
	}
	if e.windows() {
		return filepath.Join(e.dir("LOCALAPPDATA", "AppData", "Local"), "pane-cluster")
	}
	return filepath.Join(e.dir("XDG_DATA_HOME", ".local", "share"), "pane-cluster")
}

func (e *Env) exe() string {
	if e.windows() {
		return release.Bridge + ".exe"
	}
	return release.Bridge
}

// Launcher is the path that clients and schedules start.
func (e *Env) Launcher() string { return filepath.Join(e.Root(), dirBin, e.exe()) }

// TokenFile is where the device token is kept.
func (e *Env) TokenFile() string { return filepath.Join(e.Home, ".config", "pane-cluster", "token") }

func (e *Env) claudeSettings() string {
	if d := e.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return filepath.Join(d, ".claude.json")
	}
	return filepath.Join(e.Home, ".claude.json")
}

func (e *Env) claudeSkill() string {
	return filepath.Join(e.dir("CLAUDE_CONFIG_DIR", ".claude"), "skills", "pane-cluster", "SKILL.md")
}

func (e *Env) codexHome() string { return e.dir("CODEX_HOME", ".codex") }

func (e *Env) codexConfig() string { return filepath.Join(e.codexHome(), "config.toml") }

func (e *Env) codexSkill() string {
	return filepath.Join(e.Home, ".agents", "skills", "pane-cluster", "SKILL.md")
}

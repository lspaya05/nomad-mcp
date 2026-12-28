package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	_ "embed"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/release"
	"github.com/lspaya05/nomad-mcp/internal/secretfile"
)

//go:embed skill/SKILL.md
var skill []byte

// record is what install created, so that update knows the hub and uninstall
// removes nothing else.
type record struct {
	Hub          string                `json:"hub"`
	TokenCreated bool                  `json:"token_created,omitempty"`
	Clients      map[string]registered `json:"clients,omitempty"`
	// Skills maps each skill file to the SHA-256 of what was written there.
	Skills map[string]string `json:"skills,omitempty"`
	// Schedule means the schedule is ours to remove, and is set before anything
	// of it is written. Scheduled means setting it up finished.
	Schedule  bool `json:"schedule,omitempty"`
	Scheduled bool `json:"scheduled,omitempty"`
}

type registered struct {
	Path         string `json:"path"`
	CreatedFile  bool   `json:"created_file,omitempty"`
	AddedServers bool   `json:"added_servers,omitempty"`
}

func (e *Env) readRecord() (record, error) {
	var r record
	data, exists, err := readOptional(filepath.Join(e.Root(), recordName))
	if err == nil && exists {
		if err = json.Unmarshal(data, &r); err != nil {
			err = fmt.Errorf("%s is damaged: %w", filepath.Join(e.Root(), recordName), err)
		}
	}
	if r.Clients == nil {
		r.Clients = map[string]registered{}
	}
	if r.Skills == nil {
		r.Skills = map[string]string{}
	}
	return r, err
}

func (e *Env) writeRecord(r record) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return e.writeIfChanged(filepath.Join(e.Root(), recordName), append(data, '\n'))
}

func (e *Env) writeIfChanged(path string, data []byte) error {
	old, exists, err := readOptional(path)
	if err != nil || exists && string(old) == string(data) {
		return err
	}
	return writeAtomic(path, data, 0o600)
}

func (e *Env) writePointer(p pointer) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return e.writeIfChanged(filepath.Join(e.Root(), dirBin, pointerName), append(data, '\n'))
}

// Options are what the person chooses at install.
type Options struct {
	Hub      string
	Package  string // directory holding the release files
	Schedule bool
	// Token asks for the device token. It is called only if none is stored.
	Token func() (string, error)
}

// Install places the release in Options.Package and registers it. Running it
// again changes nothing.
func (e *Env) Install(ctx context.Context, o Options) error {
	// Everything that can refuse is checked before anything is written.
	src, v, err := e.openPackage(ctx, o.Package)
	if err == nil {
		err = verifyFile(ctx, src, v.file)
	}
	if err != nil {
		return fmt.Errorf("package in %s: %w", o.Package, err)
	}
	hub, token, stored, err := e.device(o)
	if err != nil {
		return err
	}
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	defer unlock()
	rec, err := e.readRecord()
	if err != nil {
		return err
	}
	p, err := readPointer(filepath.Join(e.Root(), dirBin))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if p.Current != "" && contract.CompareVersions(v.Version, p.Current) < 0 {
		return fmt.Errorf("version %s is installed and the package is the older %s; only update or rollback go back", p.Current, v.Version)
	}
	pin, err := hub.Pin(ctx, p.Current)
	if err != nil {
		return fmt.Errorf("check the token with the hub: %w", err)
	}
	if err := compatible(v, pin); err != nil {
		return err
	}
	clients := e.installed()
	var plans []*registration
	for _, c := range clients {
		r, err := e.planRegister(c, o.Hub)
		if err != nil {
			return err
		}
		plans = append(plans, r)
	}

	rec.Hub = o.Hub
	if !stored {
		if err := secretfile.Write(e.TokenFile(), []byte(token+"\n")); err != nil {
			return fmt.Errorf("store the token: %w", err)
		}
		rec.TokenCreated = true
	}
	if err := e.writeRecord(rec); err != nil {
		return err
	}
	e.removeStaging()
	if err := e.stage(ctx, src, v); err != nil {
		return err
	}
	// The launcher is a copy of the first version installed, and stays: it only
	// reads the pointer, and a running program cannot be replaced on Windows.
	if err := os.MkdirAll(filepath.Join(e.Root(), dirBin), 0o700); err != nil {
		return err
	}
	if _, err := os.Stat(e.Launcher()); errors.Is(err, fs.ErrNotExist) {
		if err := e.copyProgram(v.Version, e.Launcher()); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if p.Current != v.Version {
		if err := e.writePointer(pointer{Current: v.Version, Previous: p.Current}); err != nil {
			return err
		}
	}
	for _, r := range plans {
		// Record first, so that uninstall also finds a half-done install.
		old, known := rec.Clients[r.client]
		if !known || old.Path != r.path {
			rec.Clients[r.client] = registered{Path: r.path, CreatedFile: r.createsFile, AddedServers: r.addsServer}
			if err := e.writeRecord(rec); err != nil {
				return err
			}
		}
		if err := r.apply(); err != nil {
			return err
		}
		if r.migrated {
			fmt.Fprintf(e.Out, "replaced the %q entry in %s with %q\n", oldServerName, r.path, serverName)
		}
		path := e.claudeSkill()
		if r.client == clientCodex {
			path = e.codexSkill()
		}
		if err := e.installSkill(&rec, path); err != nil {
			return err
		}
	}
	if len(clients) == 0 {
		fmt.Fprintln(e.Out, "found neither Claude Code nor Codex; run install again once one is installed")
	}
	if o.Schedule {
		if err := e.schedule(ctx, &rec); err != nil {
			return err
		}
	}
	// The hub's report on stale hosts wants the installed version.
	if _, err := hub.Pin(ctx, v.Version); err != nil {
		fmt.Fprintln(e.Out, "could not report the installed version:", err)
	}
	fmt.Fprintf(e.Out, "installed %s %s for %v\nlauncher: %s\n", release.Bridge, v.Version, clients, e.Launcher())
	return nil
}

// device connects to the hub with the stored token, or with one read from the
// person, which is stored later.
func (e *Env) device(o Options) (hub Hub, token string, stored bool, err error) {
	switch _, statErr := os.Stat(e.TokenFile()); {
	case statErr == nil:
		stored = true
		token, err = secretfile.ReadToken(e.TokenFile())
	case errors.Is(statErr, fs.ErrNotExist):
		token, err = o.Token()
		if err == nil && (token == "" || slices.ContainsFunc([]rune(token), func(r rune) bool { return r <= ' ' || r > '~' })) {
			err = errors.New("the token must be printable ASCII without spaces")
		}
	default:
		err = statErr
	}
	if err != nil {
		return nil, "", false, err
	}
	hub, err = e.NewHub(o.Hub, token)
	return hub, token, stored, err
}

func (e *Env) copyProgram(version, to string) error {
	f, err := os.Open(filepath.Join(e.versionDir(version), e.exe()))
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	return writeAtomic(to, data, 0o700)
}

// installSkill writes our skill unless the person changed the file.
func (e *Env) installSkill(rec *record, path string) error {
	old, exists, err := readOptional(path)
	if err != nil {
		return err
	}
	digest := release.Digest(skill)
	if exists && (release.Digest(old) == digest || rec.Skills[path] != release.Digest(old)) {
		return nil // up to date, or not ours to change
	}
	rec.Skills[path] = digest
	if err := e.writeRecord(*rec); err != nil {
		return err
	}
	return writeAtomic(path, skill, 0o644)
}

package install

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lspaya05/nomad-mcp/internal/release"
)

// Uninstall removes what install created: the schedule, our entry in each client,
// skill files nobody changed, a token that install stored, and the programs.
// Config backups stay. A version that a bridge still runs stays too, and so does
// the record, so that running this again finishes.
func (e *Env) Uninstall(ctx context.Context) error {
	if _, err := os.Stat(e.Root()); err != nil {
		return errNotInstalled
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
	// Plan the config edits first, so that one unreadable file stops everything.
	var edits []*edit
	var created []registered
	for client, r := range rec.Clients {
		ed, err := e.planUnregister(client, r)
		if err != nil {
			return err
		}
		edits = append(edits, ed)
		if r.CreatedFile {
			created = append(created, r)
		}
	}
	if rec.Schedule {
		// Without a completed schedule there may be nothing to stop, and no user
		// bus to ask.
		if err := e.unschedule(ctx, rec.Scheduled); err != nil {
			return err
		}
		// Recorded at once, so a later install schedules again.
		rec.Schedule, rec.Scheduled = false, false
		if err := e.writeRecord(rec); err != nil {
			return err
		}
	}
	for _, ed := range edits {
		if err := ed.apply(); err != nil {
			return err
		}
	}
	// A config that install created goes only if nothing else is in it now.
	for _, r := range created {
		data, exists, err := readOptional(r.Path)
		if err != nil {
			return err
		}
		if s := string(data); exists && (s == "" || s == "{}\n") {
			if err := os.Remove(r.Path); err != nil {
				return err
			}
		}
	}
	for path, digest := range rec.Skills {
		data, exists, err := readOptional(path)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		if release.Digest(data) != digest {
			fmt.Fprintln(e.Out, "kept, because it was changed:", path)
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		_ = os.Remove(filepath.Dir(path)) // only if empty
	}
	if rec.TokenCreated {
		if err := os.Remove(e.TokenFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		_ = os.Remove(filepath.Dir(e.TokenFile()))
	}

	e.removeStaging()
	busy := false
	entries, err := os.ReadDir(filepath.Join(e.Root(), dirVersions))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, d := range entries {
		if dir := e.versionDir(d.Name()); inUse(dir) {
			fmt.Fprintln(e.Out, "kept, because a tab runs it:", dir)
			busy = true
		}
	}
	// While anything stays, so does the version the launcher starts, which is how
	// the person runs uninstall again.
	current := ""
	if busy {
		p, err := readPointer(filepath.Join(e.Root(), dirBin))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		current = p.Current
	}
	for _, d := range entries {
		dir := e.versionDir(d.Name())
		if d.Name() == current || inUse(dir) {
			continue
		}
		if err := removeProgram(filepath.Join(dir, e.exe())); err != nil {
			return err
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	if busy {
		fmt.Fprintln(e.Out, "close those tabs and run uninstall again")
		return nil
	}
	if err := removeProgram(e.Launcher()); err != nil {
		return err
	}
	for _, name := range []string{filepath.Join(dirBin, pointerName), recordName} {
		if err := os.Remove(filepath.Join(e.Root(), name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	unlock()
	for _, name := range []string{updateLock, dirBin, dirVersions, ""} {
		_ = os.Remove(filepath.Join(e.Root(), name)) // directories only if empty
	}
	fmt.Fprintln(e.Out, "uninstalled")
	return nil
}

// removeProgram removes an executable. Windows refuses to delete a running one,
// such as this uninstall and its launcher, but lets it be moved away.
func removeProgram(path string) error {
	err := os.Remove(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	aside, tempErr := os.CreateTemp("", "pane-cluster-removed-*")
	if tempErr != nil {
		return err
	}
	aside.Close()
	if renameErr := os.Rename(path, aside.Name()); renameErr != nil {
		os.Remove(aside.Name())
		return err
	}
	return nil
}

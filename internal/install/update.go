package install

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/release"
	"github.com/lspaya05/nomad-mcp/internal/secretfile"
)

var errNotInstalled = errors.New("not installed; run pane-cluster install")

func (e *Env) state() (record, pointer, error) {
	rec, err := e.readRecord()
	if err != nil {
		return rec, pointer{}, err
	}
	p, err := readPointer(filepath.Join(e.Root(), dirBin))
	if errors.Is(err, fs.ErrNotExist) {
		err = errNotInstalled
	}
	return rec, p, err
}

// Update switches new launches to the version the hub pinned for this client.
// Until the switch, which is one rename, the old version stays in place.
func (e *Env) Update(ctx context.Context) error {
	if _, err := os.Stat(e.Root()); err != nil {
		return errNotInstalled
	}
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	defer unlock()
	rec, p, err := e.state()
	if err != nil {
		return err
	}
	token, err := secretfile.ReadToken(e.TokenFile())
	if err != nil {
		return err
	}
	hub, err := e.NewHub(rec.Hub, token)
	if err != nil {
		return err
	}
	pin, err := hub.Pin(ctx, p.Current)
	if err != nil {
		return err
	}
	if pin.Version == "" {
		fmt.Fprintln(e.Out, "the hub has no version pinned for this client; staying on", p.Current)
		return nil
	}
	// The pin is used in a path and a URL.
	if contract.ValidateVersion(pin.Version) != nil || contract.ValidateDigest(pin.ManifestDigest) != nil {
		return errors.New("the hub sent an unusable pin")
	}
	if pin.Version == p.Current {
		have, err := e.intact(p.Current)
		if err != nil {
			return fmt.Errorf("installed %s: %w", p.Current, err)
		}
		if release.Digest(have.manifest) != pin.ManifestDigest {
			return fmt.Errorf("the pin's digest differs from the installed %s; refusing", p.Current)
		}
		// A pin that names the current version ends the hold after a rollback.
		if p.Held != "" {
			p.Held = ""
			if err := e.writePointer(p); err != nil {
				return err
			}
		}
		fmt.Fprintln(e.Out, "up to date at", p.Current)
		return nil
	}
	if pin.Version == p.Held {
		fmt.Fprintf(e.Out, "staying on %s: %s was rolled back here; pin another version\n", p.Current, p.Held)
		return nil
	}
	e.removeStaging()

	// An installed copy of the pinned release, usually the previous one, needs no
	// download.
	v, err := e.intact(pin.Version)
	if err != nil || release.Digest(v.manifest) != pin.ManifestDigest {
		src := e.urlSource(pin.Version)
		if v, err = e.open(ctx, src, pin.ManifestDigest); err != nil {
			return fmt.Errorf("release %s: %w", pin.Version, err)
		}
		if v.Version != pin.Version {
			return fmt.Errorf("the pinned release holds %s, not %s", v.Version, pin.Version)
		}
		if err := compatible(v, pin); err != nil {
			return err
		}
		if err := e.stage(ctx, src, v); err != nil {
			return fmt.Errorf("release %s: %w", pin.Version, err)
		}
	} else if err := compatible(v, pin); err != nil {
		return err
	} else if err := e.smoke(ctx, filepath.Join(e.versionDir(v.Version), e.exe()), v.Version); err != nil {
		return err
	}
	if err := e.step("staged"); err != nil {
		return err
	}
	if err := e.writePointer(pointer{Current: v.Version, Previous: p.Current}); err != nil {
		return err
	}
	if err := e.step("switched"); err != nil {
		return err
	}
	e.prune(v.Version, p.Current)
	fmt.Fprintf(e.Out, "updated from %s to %s; running tabs keep their version\n", p.Current, v.Version)
	if _, err := hub.Pin(ctx, v.Version); err != nil {
		fmt.Fprintln(e.Out, "could not report the installed version:", err)
	}
	return nil
}

// Rollback switches new launches back to the previous version, and keeps update
// from returning to the one left until the pin names another.
func (e *Env) Rollback(ctx context.Context) error {
	if _, err := os.Stat(e.Root()); err != nil {
		return errNotInstalled
	}
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	defer unlock()
	_, p, err := e.state()
	if err != nil {
		return err
	}
	if p.Previous == "" {
		return errors.New("there is no previous version")
	}
	if _, err := e.intact(p.Previous); err != nil {
		return fmt.Errorf("previous %s: %w", p.Previous, err)
	}
	if err := e.smoke(ctx, filepath.Join(e.versionDir(p.Previous), e.exe()), p.Previous); err != nil {
		return err
	}
	if err := e.writePointer(pointer{Current: p.Previous, Previous: p.Current, Held: p.Current}); err != nil {
		return err
	}
	fmt.Fprintf(e.Out, "rolled back from %s to %s\n", p.Current, p.Previous)
	return nil
}

// removeStaging clears what a crashed update left. The caller holds the lock.
func (e *Env) removeStaging() {
	entries, err := os.ReadDir(filepath.Join(e.Root(), dirVersions))
	if err != nil {
		return
	}
	for _, d := range entries {
		if strings.HasPrefix(d.Name(), stagingPrefix) {
			_ = os.RemoveAll(filepath.Join(e.Root(), dirVersions, d.Name()))
		}
	}
}

// prune removes versions other than those to keep, except ones a bridge runs.
func (e *Env) prune(keep ...string) {
	entries, err := os.ReadDir(filepath.Join(e.Root(), dirVersions))
	if err != nil {
		return
	}
next:
	for _, d := range entries {
		for _, k := range keep {
			if d.Name() == k {
				continue next
			}
		}
		dir := e.versionDir(d.Name())
		if contract.ValidateVersion(d.Name()) == nil && !inUse(dir) {
			_ = os.RemoveAll(dir) // what is left is tried again next time
		}
	}
}

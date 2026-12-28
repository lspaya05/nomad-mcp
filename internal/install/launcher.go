package install

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// The layout under Env.Root. A launcher from any version must keep reading it.
const (
	dirBin      = "bin"
	dirVersions = "versions"
	// pointerName sits beside the launcher and names the version it starts.
	pointerName = "pane-cluster.version"
	inUseName   = ".inuse"
	updateLock  = "update.lock"
	recordName  = "install.json"
)

// pointer is what the launcher reads. Replacing the file switches versions for
// new launches only.
type pointer struct {
	Current  string `json:"current"`
	Previous string `json:"previous,omitempty"`
	// Held is the version that was rolled back from, which update leaves alone.
	Held string `json:"held,omitempty"`
}

func readPointer(dir string) (pointer, error) {
	var p pointer
	var data []byte
	err := persist(func() (err error) {
		data, err = os.ReadFile(filepath.Join(dir, pointerName))
		return err
	})
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(data, &p); err != nil || contract.ValidateVersion(p.Current) != nil {
		return p, fmt.Errorf("%s is damaged", filepath.Join(dir, pointerName))
	}
	return p, nil
}

// Target returns the program that the launcher at exe should start, and false if
// exe is not a launcher.
func Target(exe string) (string, bool, error) {
	p, err := readPointer(filepath.Dir(exe))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", true, err
	}
	return filepath.Join(filepath.Dir(filepath.Dir(exe)), dirVersions, p.Current, filepath.Base(exe)), true, nil
}

// RootOf returns the install root that holds exe, and false if exe is not an
// installed version.
func RootOf(exe string) (string, bool) {
	dir := filepath.Dir(exe)
	versions := filepath.Dir(dir)
	if filepath.Base(versions) != dirVersions || contract.ValidateVersion(filepath.Base(dir)) != nil {
		return "", false
	}
	root := filepath.Dir(versions)
	if _, err := os.Stat(filepath.Join(root, dirBin, pointerName)); err != nil {
		return "", false
	}
	return root, true
}

// Hold marks the version that holds exe as in use until release is called, so
// that no update removes it. It does nothing for a program that was not installed.
func Hold(exe string) (release func(), err error) {
	if _, installed := RootOf(exe); !installed {
		return func() {}, nil
	}
	f, err := os.OpenFile(filepath.Join(filepath.Dir(exe), inUseName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f, true, true); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// inUse reports whether a process holds the version in dir.
func inUse(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, inUseName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	defer f.Close()
	return lockFile(f, false, false) != nil
}

// lock lets one install, update, rollback or uninstall change the root at a time.
func (e *Env) lock() (unlock func(), err error) {
	if err := os.MkdirAll(e.Root(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(e.Root(), updateLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if lockFile(f, false, false) != nil {
		fmt.Fprintln(e.Out, "waiting for another pane-cluster command to finish")
		if err := lockFile(f, false, true); err != nil {
			f.Close()
			return nil, err
		}
	}
	return func() { f.Close() }, nil
}

package install

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const backupSuffix = ".pane-cluster.bak"

// readOptional reads a file that need not exist.
func readOptional(path string) (data []byte, exists bool, err error) {
	data, err = os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return data, err == nil, err
}

// writeAtomic replaces path with data, so a reader sees the old or the new file
// and nothing between. A new file gets mode; an existing one keeps its own.
func writeAtomic(path string, data []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		// Not f.Chmod, which Windows lacks.
		err = os.Chmod(f.Name(), mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// edit is a planned change to a file that the user also owns.
type edit struct {
	path        string // symlinks resolved, so a linked config stays linked
	before      []byte
	existed     bool
	after       []byte // nil: nothing to change
	createsFile bool
}

func openEdit(path string) (*edit, error) {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	data, existed, err := readOptional(path)
	if err != nil {
		return nil, err
	}
	return &edit{path: path, before: data, existed: existed, createsFile: !existed}, nil
}

// apply writes the change, keeping a copy of the previous content beside the
// file. It refuses if the file changed since it was read.
func (e *edit) apply() error {
	if e.after == nil || e.existed && bytes.Equal(e.before, e.after) {
		return nil
	}
	now, exists, err := readOptional(e.path)
	if err != nil {
		return err
	}
	if exists != e.existed || !bytes.Equal(now, e.before) {
		return fmt.Errorf("%s changed while it was being edited; close the program that writes it and run this again", e.path)
	}
	if e.existed {
		if err := writeAtomic(e.path+backupSuffix, e.before, 0o600); err != nil {
			return fmt.Errorf("back up %s: %w", e.path, err)
		}
	}
	return writeAtomic(e.path, e.after, 0o600)
}

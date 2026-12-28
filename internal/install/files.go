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
// check, if given, runs before every attempt to replace and can refuse it.
func writeAtomic(path string, data []byte, mode fs.FileMode, check ...func() error) error {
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
	return renameChecked(persist, func() error { return os.Rename(f.Name(), path) }, check...)
}

// renameChecked renames under retry, running the checks before every attempt:
// another program can write the file while an attempt is refused. A check's own
// error ends the attempts.
func renameChecked(retry func(func() error) error, rename func() error, check ...func() error) error {
	var refused error
	err := retry(func() error {
		for _, c := range check {
			if refused = c(); refused != nil {
				return nil
			}
		}
		return rename()
	})
	if refused != nil {
		return refused
	}
	return err
}

// edit is a planned change to a file that the user also owns.
type edit struct {
	path        string // symlinks resolved, so a linked config stays linked
	before      []byte
	existed     bool
	after       []byte // nil: nothing to change
	createsFile bool
	// backedUp lets tests write the file as another program would during apply.
	backedUp func()
}

func openEdit(path string) (*edit, error) {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	} else if info, statErr := os.Lstat(path); statErr == nil && info.Mode()&fs.ModeSymlink != 0 {
		// Writing would replace the link itself.
		return nil, fmt.Errorf("%s is a link that cannot be followed: %w", path, err)
	}
	data, existed, err := readOptional(path)
	if err != nil {
		return nil, err
	}
	return &edit{path: path, before: data, existed: existed, createsFile: !existed}, nil
}

// apply writes the change, keeping a copy of the previous content beside the
// file. It refuses if the file changed since it was read, checking as late as it
// can: a write between that check and the rename is still lost.
func (e *edit) apply() error {
	if e.after == nil || e.existed && bytes.Equal(e.before, e.after) {
		return nil
	}
	if e.existed {
		if err := writeAtomic(e.path+backupSuffix, e.before, 0o600); err != nil {
			return fmt.Errorf("back up %s: %w", e.path, err)
		}
	}
	if e.backedUp != nil {
		e.backedUp()
	}
	return writeAtomic(e.path, e.after, 0o600, func() error {
		now, exists, err := readOptional(e.path)
		if err != nil {
			return err
		}
		if exists != e.existed || !bytes.Equal(now, e.before) {
			return fmt.Errorf("%s changed while it was being edited; close the program that writes it and run this again", e.path)
		}
		return nil
	})
}

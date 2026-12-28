package hub

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// CopyDatabase writes to w one file holding the database in dir as it is now,
// with what is still in its write-ahead log. The hub may be running. It migrates
// nothing.
func CopyDatabase(ctx context.Context, dir string, w io.Writer) error {
	path := filepath.Join(dir, "hub.db")
	if strings.Contains(path, "?") {
		return errors.New("the data directory path must not contain '?'")
	}
	// SQLite would create a missing one.
	if _, err := os.Stat(path); err != nil {
		return err
	}
	// A copy that was killed left its folder behind.
	old, err := filepath.Glob(filepath.Join(dir, "copy-*"))
	if err != nil {
		return err
	}
	for _, o := range old {
		if err := os.RemoveAll(o); err != nil {
			return err
		}
	}
	tmp, err := os.MkdirTemp(dir, "copy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	copied := filepath.Join(tmp, "hub.db")
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", copied); err != nil {
		return err
	}
	f, err := os.Open(copied)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

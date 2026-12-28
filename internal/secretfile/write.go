package secretfile

import (
	"os"
	"path/filepath"
)

// Write creates path, readable only by the current user. It fails if the file
// exists, so it never replaces a secret.
func Write(path string, data []byte) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if closed := f.Close(); err == nil {
			err = closed
		}
		if err != nil {
			os.Remove(path)
		}
	}()
	// Restrict the empty file before the secret is in it.
	if err := restrict(path); err != nil {
		return err
	}
	_, err = f.Write(data)
	return err
}

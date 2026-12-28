// Package secretfile reads secrets from files that only their user can read.
package secretfile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

const maxTokenBytes = 4096

// windowsRemedy is what to run for a file others can read on Windows. It is
// written for PowerShell, which does not expand %USERNAME%.
const windowsRemedy = `run this in PowerShell: icacls <file> /inheritance:r /grant:r "$($env:USERNAME):F"`

// Check rejects a path that is not a regular file that only its user can read.
// Errors name the file and never its content.
func Check(path string) error {
	f, _, err := open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

func open(path string) (*os.File, fs.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	switch {
	case err != nil:
	case !info.Mode().IsRegular():
		err = fmt.Errorf("%s is not a regular file", path)
	default:
		if perm := checkPrivate(path, info); perm != nil {
			err = fmt.Errorf("%s: %w", path, perm)
		}
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// ReadToken reads one token from a private file.
func ReadToken(path string) (string, error) {
	f, _, err := open(path)
	if err != nil {
		return "", fmt.Errorf("token file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxTokenBytes+2))
	if err != nil {
		return "", fmt.Errorf("token file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" || len(token) > maxTokenBytes || strings.IndexFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) >= 0 {
		return "", errors.New("token file must hold one token of printable ASCII")
	}
	return token, nil
}

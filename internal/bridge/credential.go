package bridge

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const maxTokenBytes = 4096

// ReadCredential reads the hub token from a file that only its user can read.
// Errors name the file and never its content.
func ReadCredential(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("credential file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("credential file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("credential file is not a regular file")
	}
	if err := checkPrivate(path, info); err != nil {
		return "", fmt.Errorf("credential file %s: %w", path, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxTokenBytes+2))
	if err != nil {
		return "", fmt.Errorf("credential file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" || len(token) > maxTokenBytes || strings.IndexFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) >= 0 {
		return "", errors.New("credential file must hold one token of printable ASCII")
	}
	return token, nil
}

//go:build !windows

package main

import (
	"io"
	"syscall"
	"testing"
)

// The entry points that run as root undo a strict umask that sudo kept. Not
// parallel: the umask is the process's.
func TestRootEntryPointOpensTheUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	if err := manage(t.Context(), "setup", []string{"--bogus"}, io.Discard); err == nil {
		t.Fatal("bad arguments were accepted")
	}
	if now := syscall.Umask(0o077); now != 0o022 {
		t.Errorf("umask %o", now)
	}
}

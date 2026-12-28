package main

import (
	"os/exec"
	"os/user"
	"testing"
)

func icacls(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), "icacls", args...).CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v\n%s", err, out)
	}
}

// A temporary directory may let others read, so the access is set outright.
func makePrivate(t *testing.T, paths ...string) {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		icacls(t, path, "/inheritance:r", "/grant:r", "*"+me.Uid+":F")
	}
}

func makeShared(t *testing.T, path string) {
	t.Helper()
	icacls(t, path, "/grant", "*S-1-1-0:R") // Everyone
}

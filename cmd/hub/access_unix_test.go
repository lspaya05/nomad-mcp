//go:build !windows

package main

import (
	"os"
	"testing"
)

func makePrivate(*testing.T, ...string) {} // written with mode 0600

func makeShared(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
}

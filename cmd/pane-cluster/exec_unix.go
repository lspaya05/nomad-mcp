//go:build !windows

package main

import (
	"os"
	"syscall"
)

// execute replaces this process with the target, so the client's process is the
// bridge itself.
func execute(target string, args []string) (int, error) {
	return 0, syscall.Exec(target, append([]string{target}, args...), os.Environ())
}

//go:build !windows

package main

import "syscall"

// openUmask lets what root creates be read by the services that need it: sudo
// keeps a stricter umask of the person's.
func openUmask() { syscall.Umask(0o022) }

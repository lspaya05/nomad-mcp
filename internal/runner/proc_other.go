//go:build !unix

package runner

import "os/exec"

// isolate does nothing here: the runner runs only in a Linux container. Other
// systems build it so that its tests run there too.
func isolate(*exec.Cmd) (killTree func()) { return func() {} }

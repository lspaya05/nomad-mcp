//go:build unix

package runner

import (
	"os/exec"
	"syscall"
)

// isolate gives cmd its own process group, so that canceling it also kills the
// test binaries it started. The returned function kills what is left.
func isolate(cmd *exec.Cmd) (killTree func()) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	kill := func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Cancel = kill
	return func() {
		if cmd.Process != nil {
			_ = kill() // fails when nothing is left
		}
	}
}

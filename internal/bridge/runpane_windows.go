package bridge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func command(ctx context.Context, bin string, args []string) (*exec.Cmd, error) {
	if !isBatchFile(bin) {
		return exec.CommandContext(ctx, bin, args...), nil
	}
	cmdExe := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	line, err := batchLine(cmdExe, bin, args)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, cmdExe)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
	return cmd, nil
}

//go:build !windows

package secretfile

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

func checkPrivate(_ string, info fs.FileInfo) error {
	if info.Mode().Perm()&0o077 != 0 {
		return errors.New("others can access it; run chmod 600 on it")
	}
	if s, ok := info.Sys().(*syscall.Stat_t); ok && int(s.Uid) != os.Getuid() {
		return errors.New("it belongs to another user")
	}
	return nil
}

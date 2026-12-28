//go:build !windows

package secretfile

import "os"

// restrict removes anything a umask or a default ACL mask left open.
func restrict(path string) error { return os.Chmod(path, 0o600) }

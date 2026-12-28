package install

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// A launch and a switch can meet on the pointer. Not parallel: it replaces pause,
// and Go runs such a test before the parallel ones.
func TestPointerCollisions(t *testing.T) {
	old := pause
	t.Cleanup(func() { pause = old })
	for name, tc := range map[string]struct {
		share uint32
		op    func(dir string) error
	}{
		"read while it is held": {0, func(dir string) error {
			_, err := readPointer(dir)
			return err
		}},
		"replace while it is read": {windows.FILE_SHARE_READ, func(dir string) error {
			return writeAtomic(filepath.Join(dir, pointerName), []byte(`{"current":"v1.1.0"}`), 0o600)
		}},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, pointerName)
		if err := os.WriteFile(path, []byte(`{"current":"v1.0.0"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		name16, err := windows.UTF16PtrFromString(path)
		if err != nil {
			t.Fatal(err)
		}
		handle, err := windows.CreateFile(name16, windows.GENERIC_READ, tc.share, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		held := true
		// The other side is done after the first failed attempt.
		pause = func() {
			if held {
				held = false
				windows.CloseHandle(handle)
			}
		}
		_, probe := os.ReadFile(path)
		t.Logf("%s: share %d, a plain read while held: %v, path %s", name, tc.share, probe, path)
		if err := tc.op(dir); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if held {
			t.Errorf("%s: nothing collided", name)
			windows.CloseHandle(handle)
		}
	}
}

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

	// Each case makes the other side's hold on the file, and returns how it ends.
	for name, tc := range map[string]struct {
		hold func(t *testing.T, path string) (release func())
		op   func(dir string) error
	}{
		// A file being replaced refuses to open. Share modes would not do here: CI's
		// account reads through them.
		"read while it is being removed": {
			func(t *testing.T, path string) func() {
				h := open(t, path, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE)
				pending := func(on byte) {
					if err := windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &on, 1); err != nil {
						t.Fatal(err)
					}
				}
				pending(1)
				return func() { pending(0); windows.CloseHandle(h) }
			},
			func(dir string) error {
				_, err := readPointer(dir)
				return err
			},
		},
		"replace while it is read": {
			func(t *testing.T, path string) func() {
				h := open(t, path, windows.GENERIC_READ, windows.FILE_SHARE_READ)
				return func() { windows.CloseHandle(h) }
			},
			func(dir string) error {
				return writeAtomic(filepath.Join(dir, pointerName), []byte(`{"current":"v1.1.0"}`), 0o600)
			},
		},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, pointerName)
		if err := os.WriteFile(path, []byte(`{"current":"v1.0.0"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		release := tc.hold(t, path)
		held := true
		// The other side is done after the first failed attempt.
		pause = func() {
			if held {
				held = false
				release()
			}
		}
		if err := tc.op(dir); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if held {
			t.Errorf("%s: nothing collided", name)
			release()
		}
	}
}

func open(t *testing.T, path string, access, share uint32) windows.Handle {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, access, share, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

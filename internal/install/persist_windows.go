package install

import (
	"errors"
	"time"

	"golang.org/x/sys/windows"
)

// pause is a variable so that a test can end the collision it made.
var pause = func() { time.Sleep(10 * time.Millisecond) }

// persist repeats op for a moment while another process has the file: a launch
// reading the pointer while an update renames it fails either of them.
func persist(op func() error) error {
	var err error
	for range 50 {
		err = op()
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			break
		}
		pause()
	}
	return err
}

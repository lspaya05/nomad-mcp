package secretfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWrite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "new", "token")
	if err := Write(path, []byte("secret\n")); err != nil {
		t.Fatal(err)
	}
	// ReadToken refuses a file that others can read.
	if got, err := ReadToken(path); err != nil || got != "secret" {
		t.Errorf("read %q, %v", got, err)
	}
	if err := Write(path, []byte("other")); err == nil {
		t.Error("replaced a secret")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "secret\n" {
		t.Errorf("content %q, %v", data, err)
	}
}

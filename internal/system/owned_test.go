package system

import (
	"io"
	"testing"
)

func TestOwnedFiles(t *testing.T) {
	t.Parallel()
	m := &Machine{Root: t.TempDir(), Out: io.Discard}
	o, saved := Owned{}, 0
	save := func() error { saved++; return nil }
	content := func() string {
		data, _ := m.Read("/etc/thing")
		return string(data)
	}
	claim := func(s string) error { return m.Claim(o, save, "/etc/thing", []byte(s), 0o644) }

	// A file of ours is written, recorded first, and written again.
	for i, s := range []string{"one", "two"} {
		if err := claim(s); err != nil || content() != s || saved != i+1 {
			t.Fatalf("%s: %v, %q, saved %d", s, err, content(), saved)
		}
	}
	// Once someone changes it, it is theirs.
	if err := m.Write("/etc/thing", []byte("theirs"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := claim("three"); err == nil || content() != "theirs" {
		t.Fatalf("claim: %v, %q", err, content())
	}
	if err := m.Release(o, "/etc/thing"); err != nil || content() != "theirs" {
		t.Fatalf("release: %v, %q", err, content())
	}
}

package bridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadCredential(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		content, want string
		share         bool
	}{
		"token":           {content: "abc.DEF-123\r\n", want: "abc.DEF-123"},
		"readable by all": {content: "abc", share: true},
		"empty":           {content: "\n"},
		"two lines":       {content: "abc\ndef\n"},
		"not ASCII":       {content: "ab\u00e9"},
		"too long":        {content: strings.Repeat("a", maxTokenBytes+1)},
		"longest":         {content: strings.Repeat("a", maxTokenBytes), want: strings.Repeat("a", maxTokenBytes)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			setAccess(t, path, tc.share)
			got, err := ReadCredential(path)
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Errorf("got %d bytes, err %v", len(got), err)
			}
			if err != nil && strings.Contains(err.Error(), "abc") {
				t.Errorf("the error shows the content: %v", err)
			}
		})
	}
	for name, path := range map[string]string{"missing": filepath.Join(t.TempDir(), "none"), "folder": t.TempDir(), "unset": ""} {
		if _, err := ReadCredential(path); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

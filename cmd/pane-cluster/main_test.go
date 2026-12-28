package main

import (
	"bytes"
	"strings"
	"testing"
)

// Stdout belongs to MCP, so failures must write only to stderr.
func TestRun(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		args   []string
		code   int
		stdout string
		stderr string
	}{
		"version":        {[]string{"version"}, 0, "pane-cluster ", ""},
		"no command":     {nil, 2, "", "usage:"},
		"unknown":        {[]string{"spawn"}, 2, "", "usage:"},
		"token argument": {[]string{"bridge", "--token", "x"}, 1, "", "flag provided but not defined"},
		"extra argument": {[]string{"bridge", "x"}, 1, "", "unexpected argument"},
		"prove flag":     {[]string{"prove", "--nope"}, 1, "", "flag provided but not defined"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := run(t.Context(), tc.args, &stdout, &stderr)
			if code != tc.code || !strings.HasPrefix(stdout.String(), tc.stdout) || (tc.stdout == "" && stdout.Len() != 0) ||
				!strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("code %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
			}
		})
	}
}

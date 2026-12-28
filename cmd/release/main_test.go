package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/release"
)

func TestSignAndVerify(t *testing.T) {
	t.Parallel()
	dir, key := t.TempDir(), filepath.Join(t.TempDir(), "signing.key")
	release1 := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), args, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	code, public, errOut := release1("keygen", "-key", key)
	if code != 0 {
		t.Fatal(errOut)
	}
	public = strings.TrimSpace(public)
	if code, _, _ := release1("keygen", "-key", key); code == 0 {
		t.Error("keygen replaced a key")
	}

	program := filepath.Join(dir, "pane-cluster_linux_arm64")
	if err := os.WriteFile(program, []byte("program"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := release.Describe(release.Targets[0], program)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := release.Manifest{Version: "v1.0.0", Protocol: 2, Files: []release.File{file}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, release.ManifestName), manifest, 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := release1("sign", "-key", key, "-dir", dir)
	if code != 0 || !strings.Contains(out, "v1.0.0 "+release.Digest(manifest)) {
		t.Fatal(code, out, errOut)
	}
	if code, out, errOut := release1("verify", "-dir", dir, "-public-key", public); code != 0 || !strings.Contains(out, "verified v1.0.0") || !strings.Contains(out, "checked pane-cluster_linux_arm64") {
		t.Fatal(code, out, errOut)
	}
	if !strings.Contains(out, "checked pane-cluster_linux_arm64\n") {
		t.Errorf("sign did not name what it checked: %q", out)
	}
	// A second download under another name is not passed over.
	extra := filepath.Join(dir, "pane-cluster_linux_arm64 (1)")
	if err := os.WriteFile(extra, []byte("unchecked"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := release1("verify", "-dir", dir, "-public-key", public); code != 1 || !strings.Contains(errOut, "(1)") {
		t.Error("verified a folder with an unlisted program", code, out, errOut)
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	// A program that does not match is neither verified nor signed.
	if err := os.WriteFile(program, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"verify", "-dir", dir, "-public-key", public}, {"sign", "-key", key, "-dir", dir}} {
		if code, _, _ := release1(args...); code != 1 {
			t.Errorf("%s accepted a changed program", args[0])
		}
	}
}

// The workflow runs with a token that can write releases, so every action is
// pinned, nothing starts it but a person, and it only drafts.
func TestReleaseWorkflow(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	uses := regexp.MustCompile(`uses: (\S+)`).FindAllStringSubmatch(text, -1)
	pinned := regexp.MustCompile(`@[0-9a-f]{40}$`)
	for _, u := range uses {
		if !pinned.MatchString(u[1]) {
			t.Errorf("%s is not pinned to a commit", u[1])
		}
	}
	if len(uses) == 0 {
		t.Error("found no actions")
	}
	for _, want := range []string{"on:\n  workflow_dispatch:", "\npermissions: {}\n", "--draft"} {
		if !strings.Contains(text, want) {
			t.Errorf("workflow lacks %q", want)
		}
	}
	for _, unwanted := range []string{"push:", "pull_request", "schedule:", "secrets."} {
		if strings.Contains(text, unwanted) {
			t.Errorf("workflow has %q", unwanted)
		}
	}
}

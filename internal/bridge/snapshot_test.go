package bridge

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func repo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q")
	// The developer's global excludes must not change what a test sees.
	gitRun(t, dir, "config", "core.excludesFile", filepath.Join(dir, ".git", "none"))
	return dir
}

func builder(t *testing.T, dir string) *SnapshotBuilder {
	b := NewSnapshotBuilder(dir)
	b.tempDir = t.TempDir()
	return b
}

type entry struct {
	content string
	mode    int64
}

// unpack checks the archive against its digest and returns its files.
func unpack(t *testing.T, s *Snapshot) (map[string]entry, []string) {
	t.Helper()
	f, err := s.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != s.Digest || int64(len(data)) != s.Size {
		t.Fatal("digest or size does not match the archive")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	files, order := map[string]entry{}, []string{}
	for tr := tar.NewReader(zr); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return files, order
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag != tar.TypeReg || h.ModTime.Unix() != 0 || h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "" {
			t.Errorf("%s: header carries more than a regular file: %+v", h.Name, h)
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[h.Name] = entry{string(content), h.Mode}
		order = append(order, h.Name)
	}
}

func build(t *testing.T, b *SnapshotBuilder) *Snapshot {
	t.Helper()
	s, err := b.Build(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSnapshotContents(t *testing.T) {
	t.Parallel()
	dir := repo(t)
	for name, content := range map[string]string{
		".gitignore": "ignored.txt\n", "a.go": "committed", "dir/b.go": "b", "gone.go": "x", "run.sh": "#!/bin/sh\n",
		"linked": "target", ".env.example": "A=", "kept.env.txt": "ok",
	} {
		write(t, dir, name, content)
	}
	gitRun(t, dir, "add", ".")
	if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "update-index", "--chmod=+x", "run.sh")
	// A symlink stored by Git, a submodule and a name Windows cannot hold.
	blob := "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
	gitRun(t, dir, "update-index", "--cacheinfo", "120000,"+blob+",linked")
	gitRun(t, dir, "update-index", "--add", "--cacheinfo", "160000,1111111111111111111111111111111111111111,sub")
	// Git on Windows refuses to add such a name unless told otherwise.
	gitRun(t, dir, "config", "core.protectNTFS", "false")
	gitRun(t, dir, "update-index", "--add", "--cacheinfo", "100644,"+blob+",aux.go")

	write(t, dir, "a.go", "edited, not staged")
	write(t, dir, "new.go", "untracked")
	write(t, dir, "ignored.txt", "no")
	if err := os.Remove(filepath.Join(dir, "gone.go")); err != nil {
		t.Fatal(err)
	}
	secrets := []string{".env", "conf/.env.local", "server.PEM", "tls.key", "id_ed25519", ".netrc", ".npmrc", ".aws/config", "credentials.json"}
	for _, s := range secrets {
		write(t, dir, s, "secret")
	}
	nested := filepath.Join(dir, "nested")
	write(t, dir, "nested/inner.go", "another repository")
	gitRun(t, nested, "init", "-q")

	b := builder(t, dir)
	s := build(t, b)
	files, order := unpack(t, s)

	want := map[string]entry{
		".gitignore":   {"ignored.txt\n", 0o644},
		".env.example": {"A=", 0o644},
		"a.go":         {"edited, not staged", 0o644},
		"dir/b.go":     {"b", 0o644},
		"kept.env.txt": {"ok", 0o644},
		"new.go":       {"untracked", 0o644},
		"run.sh":       {"#!/bin/sh\n", 0o755},
	}
	if !maps.Equal(files, want) {
		t.Errorf("files = %v, want %v", files, want)
	}
	if !slices.IsSorted(order) {
		t.Errorf("not sorted: %v", order)
	}
	// The secrets, linked, sub, aux.go and nested. Not gone.go or ignored.txt.
	if want := len(secrets) + 4; s.Excluded != want {
		t.Errorf("excluded = %d, want %d", s.Excluded, want)
	}

	again := build(t, b)
	if again.Digest != s.Digest {
		t.Error("the same files gave another digest")
	}
	for _, snap := range []*Snapshot{s, again} {
		if err := snap.Close(); err != nil {
			t.Fatal(err)
		}
	}
	assertEmpty(t, b.tempDir)
}

func assertEmpty(t *testing.T, dir string) {
	t.Helper()
	left, err := os.ReadDir(dir)
	if err != nil || len(left) != 0 {
		t.Errorf("temporary files left: %v, %v", left, err)
	}
}

func TestSnapshotExcludesLinks(t *testing.T) {
	t.Parallel()
	dir, outside := repo(t), t.TempDir()
	write(t, outside, "secret.txt", "outside the worktree")
	write(t, dir, "real/f.go", "f")
	write(t, dir, "moved/f.go", "tracked, then its folder became a link")
	gitRun(t, dir, "add", ".")
	if err := os.RemoveAll(filepath.Join(dir, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "moved")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	write(t, outside, "f.go", "outside the worktree")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "file-link")); err != nil {
		t.Fatal(err)
	}
	s := build(t, builder(t, dir))
	files, _ := unpack(t, s)
	if got := slices.Collect(maps.Keys(files)); !slices.Equal(got, []string{"real/f.go"}) {
		t.Errorf("files = %v", got)
	}
	// moved/f.go, moved and file-link.
	if s.Excluded != 3 {
		t.Errorf("excluded = %d, want 3", s.Excluded)
	}
}

func TestSnapshotChangingAndLimits(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("0123456789", 1000)
	for _, tc := range []struct {
		name    string
		change  func(t *testing.T, dir string)
		limits  func(*snapshotLimits)
		code    contract.Code
		content string
	}{
		{name: "grew", content: big, change: func(t *testing.T, dir string) { write(t, dir, "f", big+"more") }},
		{name: "shrank", code: contract.CodeInvalidArgument, change: func(t *testing.T, dir string) { write(t, dir, "f", "short") }},
		{name: "files", code: contract.CodeSnapshotTooLarge, limits: func(l *snapshotLimits) { l.files = 0 }},
		{name: "unpacked", code: contract.CodeSnapshotTooLarge, limits: func(l *snapshotLimits) { l.unpacked = int64(len(big)) - 1 }},
		{name: "packed", code: contract.CodeSnapshotTooLarge, limits: func(l *snapshotLimits) { l.packed = 20 }},
		{name: "at the limits", content: big, limits: func(l *snapshotLimits) { l.files, l.unpacked = 1, int64(len(big)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := repo(t)
			write(t, dir, "f", big)
			b := builder(t, dir)
			if tc.limits != nil {
				tc.limits(&b.limits)
			}
			if tc.change != nil {
				b.afterStat = func(string) { tc.change(t, dir) }
			}
			s, err := b.Build(t.Context())
			if contract.CodeOf(err) != tc.code {
				t.Fatalf("err = %v, want code %q", err, tc.code)
			}
			if err != nil {
				assertEmpty(t, b.tempDir)
				return
			}
			if files, _ := unpack(t, s); files["f"].content != tc.content {
				t.Errorf("archived %d bytes, want %d", len(files["f"].content), len(tc.content))
			}
		})
	}
}

func TestSnapshotNeedsWorktreeRoot(t *testing.T) {
	t.Parallel()
	dir := repo(t)
	write(t, dir, "sub/f", "f")
	for name, root := range map[string]string{"subdirectory": filepath.Join(dir, "sub"), "not a repository": t.TempDir()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := builder(t, root).Build(t.Context()); contract.CodeOf(err) != contract.CodeInvalidArgument {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestWorktreeRoot(t *testing.T) {
	t.Parallel()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for env, want := range map[string]string{"": cwd, "/work": "/work"} {
		got, err := WorktreeRoot(func(name string) (string, bool) { return env, name == EnvWorkspacePath })
		if err != nil || got != want {
			t.Errorf("WorktreeRoot with %q = %q, %v", env, got, err)
		}
	}
}

// One row for each pattern, so that dropping any of them fails.
func TestIsSecret(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		".env": true, "a/.ENVRC": true, ".netrc": true, "_netrc": true, ".npmrc": true, ".pypirc": true,
		".git-credentials": true, ".htpasswd": true, "credentials.json": true, "id_rsa": true, "id_dsa": true,
		"id_ecdsa": true, "id_ed25519": true, ".pgpass": true, "kubeconfig": true, "d/service-account.json": true,
		"a.pem": true, "a.key": true, "a.p12": true, "a.pfx": true, "a.jks": true, "a.keystore": true,
		"a.kdbx": true, "a.ppk": true, "prod.env": true, "deploy/secrets.env": true, "terraform.tfvars": true, "prod.auto.tfvars.json": true,
		"terraform.tfstate": true, "terraform.tfstate.backup": true, ".env.local": true, "Prod.ENV": true,
		".ssh/config": true, "home/.aws/x": true, ".gnupg/pubring": true,
		".docker/config.json": true, "ci/.docker/config.json": true, ".kube/config": true, "x/.Kube/Config": true,

		".env.example": false, ".env.sample": false, ".env.template": false, "example.env": false,
		"sample.env": false, "template.env": false, "id_rsa.pub": false, "config.json": false,
		"docker/config.json": false, "my.docker/config.json": false, "kube/config": false,
		"environment.go": false, "keys/main.go": false,
	} {
		if got := isSecret(path); got != want {
			t.Errorf("isSecret(%q) = %v", path, got)
		}
	}
}

func TestSnapshotIgnoresInheritedGitEnv(t *testing.T) {
	t.Parallel()
	dir, other := repo(t), repo(t)
	write(t, dir, ".gitignore", "hidden\n")
	write(t, dir, "hidden", "h")
	write(t, dir, "mine", "m")
	// The other repository's index tracks a file this one ignores, and it ignores
	// a file this one has, so that using either of its parts shows.
	write(t, other, "hidden", "t")
	gitRun(t, other, "add", ".")
	write(t, other, ".git/info/exclude", "mine\n")
	for name, value := range map[string]string{
		"GIT_DIR":        filepath.Join(other, ".git"),
		"GIT_WORK_TREE":  other,
		"GIT_INDEX_FILE": filepath.Join(other, ".git", "index"),
		"GIT_COMMON_DIR": filepath.Join(other, ".git"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := builder(t, dir)
			b.environ = append(os.Environ(), name+"="+value)
			files, _ := unpack(t, build(t, b))
			if got := slices.Sorted(maps.Keys(files)); !slices.Equal(got, []string{".gitignore", "mine"}) {
				t.Errorf("files = %v", got)
			}
		})
	}
}

func TestSnapshotRejectsSwappedFile(t *testing.T) {
	t.Parallel()
	dir := repo(t)
	write(t, dir, "f", "first")
	b := builder(t, dir)
	// Another file of the same size takes the name after it was checked.
	b.afterStat = func(string) {
		write(t, dir, ".git/swap", "other")
		if err := os.Rename(filepath.Join(dir, ".git", "swap"), filepath.Join(dir, "f")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Build(t.Context()); contract.CodeOf(err) != contract.CodeInvalidArgument {
		t.Errorf("err = %v", err)
	}
	assertEmpty(t, b.tempDir)
}

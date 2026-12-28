package bridge

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// EnvWorkspacePath is the worktree Pane started the agent in.
const EnvWorkspacePath = "PANE_WORKSPACE_PATH"

// Snapshot is a built archive in a temporary file.
type Snapshot struct {
	Digest   string
	Size     int64
	Excluded int
	path     string
}

// Open returns the archive's bytes. The caller closes them before Close.
func (s *Snapshot) Open() (*os.File, error) { return os.Open(s.path) }

// Close removes the temporary file.
func (s *Snapshot) Close() error { return os.Remove(s.path) }

type snapshotLimits struct {
	files            int
	unpacked, packed int64
}

// SnapshotBuilder archives a Git worktree as contract's routes describe.
type SnapshotBuilder struct {
	root      string
	tempDir   string   // empty for the system's
	environ   []string // nil for the process's
	limits    snapshotLimits
	afterStat func(path string) // tests change files here
}

// NewSnapshotBuilder archives the worktree rooted at root.
func NewSnapshotBuilder(root string) *SnapshotBuilder {
	return &SnapshotBuilder{root: root, limits: snapshotLimits{
		files:    contract.MaxSnapshotFiles,
		unpacked: contract.MaxSnapshotUnpackedBytes,
		packed:   contract.MaxSnapshotBytes,
	}}
}

// WorktreeRoot picks the directory to snapshot: PANE_WORKSPACE_PATH, or else the
// current directory.
func WorktreeRoot(lookup func(string) (string, bool)) (string, error) {
	if p, ok := lookup(EnvWorkspacePath); ok && p != "" {
		return p, nil
	}
	return os.Getwd()
}

// Git's file modes.
const (
	gitExecutable = "100755"
	gitSymlink    = "120000"
	gitSubmodule  = "160000"
)

func (b *SnapshotBuilder) git(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", b.root}, args...)...)
	// An inherited GIT_DIR or index would list another repository's files.
	environ := b.environ
	if environ == nil {
		environ = os.Environ()
	}
	cmd.Env = slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR":
			return true
		}
		return false
	})
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

func (b *SnapshotBuilder) checkRoot(ctx context.Context) error {
	notRoot := contract.NewError(contract.CodeInvalidArgument, "the workspace is not the root of a Git worktree")
	out, err := b.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("%w: %w", notRoot, err)
	}
	top, err1 := os.Stat(filepath.FromSlash(strings.TrimRight(string(out), "\r\n")))
	root, err2 := os.Stat(b.root)
	if err1 != nil || err2 != nil || !os.SameFile(top, root) {
		return notRoot
	}
	return nil
}

// list returns every tracked and untracked-not-ignored path with its Git mode,
// which is empty for untracked files.
func (b *SnapshotBuilder) list(ctx context.Context) (map[string]string, error) {
	files := map[string]string{}
	tracked, err := b.git(ctx, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, err
	}
	for entry := range strings.SplitSeq(string(tracked), "\x00") {
		if meta, p, ok := strings.Cut(entry, "\t"); ok {
			files[p], _, _ = strings.Cut(meta, " ")
		}
	}
	untracked, err := b.git(ctx, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	for p := range strings.SplitSeq(string(untracked), "\x00") {
		if p == "" {
			continue
		}
		// A trailing slash marks a repository inside the worktree.
		if dir, nested := strings.CutSuffix(p, "/"); nested {
			files[dir] = gitSubmodule
			continue
		}
		files[p] = ""
	}
	return files, nil
}

// Build writes the archive. The digest is taken from the bytes written, so it
// matches the upload even if a file changes meanwhile.
func (b *SnapshotBuilder) Build(ctx context.Context) (_ *Snapshot, err error) {
	if err := b.checkRoot(ctx); err != nil {
		return nil, err
	}
	files, err := b.list(ctx)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(b.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	tmp, err := os.CreateTemp(b.tempDir, "pane-cluster-snapshot-*")
	if err != nil {
		return nil, err
	}
	snap := &Snapshot{path: tmp.Name()}
	defer func() {
		if err != nil {
			_ = tmp.Close() // already closed when Close itself failed
			err = errors.Join(err, snap.Close())
		}
	}()

	hash := sha256.New()
	packed := &limitedWriter{w: io.MultiWriter(tmp, hash), left: b.limits.packed}
	zw := gzip.NewWriter(packed)
	tw := tar.NewWriter(zw)

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	dirs := map[string]bool{".": true}
	var count int
	var unpacked int64
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mode := files[p]
		if mode == gitSubmodule || mode == gitSymlink || contract.ValidateSnapshotPath(p) != nil || isSecret(p) {
			snap.Excluded++
			continue
		}
		info, err := lstat(root, dirs, p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue // deleted, not left out
		case errors.Is(err, errNotPlain):
			snap.Excluded++
			continue
		case err != nil:
			return nil, err
		}
		if count++; count > b.limits.files {
			return nil, tooLarge("has too many files")
		}
		if unpacked += info.Size(); unpacked > b.limits.unpacked {
			return nil, tooLarge("is too large unpacked")
		}
		if b.afterStat != nil {
			b.afterStat(p)
		}
		if err := add(tw, root, p, info, executable(mode, info)); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(tw.Close(), zw.Close(), tmp.Close()); err != nil {
		return nil, err
	}
	snap.Size = b.limits.packed - packed.left
	snap.Digest = hex.EncodeToString(hash.Sum(nil))
	return snap, nil
}

var errNotPlain = errors.New("not a regular file in real directories")

// lstat describes p if it is a regular file whose parents are all real
// directories, not links. dirs caches the answer for each parent.
func lstat(root *os.Root, dirs map[string]bool, p string) (fs.FileInfo, error) {
	var parents []string
	for d := path.Dir(p); d != "."; d = path.Dir(d) {
		parents = append(parents, d)
	}
	for _, d := range slices.Backward(parents) {
		real, seen := dirs[d]
		if !seen {
			info, err := root.Lstat(filepath.FromSlash(d))
			if err != nil {
				return nil, err
			}
			// A link or a Windows junction is not IsDir here.
			real = info.IsDir()
			dirs[d] = real
		}
		if !real {
			return nil, errNotPlain
		}
	}
	info, err := root.Lstat(filepath.FromSlash(p))
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errNotPlain
	}
	return info, nil
}

// executable prefers the file's own bit, which includes an uncommitted chmod.
// Windows has none, so there Git's index decides.
func executable(gitMode string, info fs.FileInfo) bool {
	if runtime.GOOS == "windows" {
		return gitMode == gitExecutable
	}
	return info.Mode()&0o111 != 0
}

func add(tw *tar.Writer, root *os.Root, p string, seen fs.FileInfo, exec bool) error {
	f, err := root.Open(filepath.FromSlash(p))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	changed := contract.NewError(contract.CodeInvalidArgument, "a file changed while the snapshot was read; try again")
	// The path may have become a link to another file since Lstat.
	if !os.SameFile(seen, info) {
		return changed
	}
	mode := int64(0o644)
	if exec {
		mode = 0o755
	}
	size := seen.Size()
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: p, Size: size, Mode: mode, ModTime: time.Unix(0, 0)}); err != nil {
		return err
	}
	// A file that grew is cut at the size seen; one that shrank cannot be sent.
	if _, err := io.CopyN(tw, f, size); errors.Is(err, io.EOF) {
		return changed
	} else if err != nil {
		return err
	}
	return nil
}

func tooLarge(what string) error {
	return contract.NewError(contract.CodeSnapshotTooLarge, "the snapshot "+what)
}

type limitedWriter struct {
	w    io.Writer
	left int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		return 0, tooLarge("is too large compressed")
	}
	n, err := l.w.Write(p)
	l.left -= int64(n)
	return n, err
}

// Names that usually hold credentials, compared in lower case.
var (
	secretNames = []string{
		".env", ".envrc", ".netrc", "_netrc", ".npmrc", ".pypirc", ".git-credentials", ".htpasswd",
		"credentials.json", "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", ".pgpass", "kubeconfig",
		"service-account.json",
	}
	secretSuffixes = []string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".kdbx", ".ppk", ".env", ".tfvars", ".tfvars.json", ".tfstate", ".tfstate.backup"}
	secretDirs     = []string{".ssh", ".aws", ".gnupg"}
	// secretFiles are names that are secret only in one folder, at any depth.
	secretFiles = []string{".docker/config.json", ".kube/config"}
	envExamples = []string{".env.example", ".env.sample", ".env.template", "example.env", "sample.env", "template.env"}
)

func isSecret(p string) bool {
	parts := strings.Split(strings.ToLower(p), "/")
	base := parts[len(parts)-1]
	if slices.ContainsFunc(parts[:len(parts)-1], func(d string) bool { return slices.Contains(secretDirs, d) }) {
		return true
	}
	if slices.Contains(envExamples, base) {
		return false
	}
	lower := "/" + strings.Join(parts, "/")
	if strings.HasPrefix(base, ".env.") ||
		slices.ContainsFunc(secretFiles, func(f string) bool { return strings.HasSuffix(lower, "/"+f) }) {
		return true
	}
	return slices.Contains(secretNames, base) ||
		slices.ContainsFunc(secretSuffixes, func(s string) bool { return strings.HasSuffix(base, s) })
}

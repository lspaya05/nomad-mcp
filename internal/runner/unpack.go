package runner

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

type limits struct {
	files    int
	unpacked int64
}

var snapshotLimits = limits{contract.MaxSnapshotFiles, contract.MaxSnapshotUnpackedBytes}

// tarOverhead bounds the headers and padding of one tar entry.
const tarOverhead = 4 << 10

// unpack extracts a snapshot into dir. The archive is untrusted even though its
// digest matched: only new regular files with safe paths are written, and
// os.Root keeps every write inside dir.
func unpack(src io.Reader, dir string, lim limits) error {
	gz, err := gzip.NewReader(src)
	if err != nil {
		return fmt.Errorf("snapshot is not gzip: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	// Bound the whole stream, so padding and headers cannot be a bomb either.
	stream := &io.LimitedReader{R: gz, N: lim.unpacked + int64(lim.files+1)*tarOverhead}
	tr := tar.NewReader(stream)
	files, total := 0, int64(0)
	for {
		h, err := tr.Next()
		if stream.N <= 0 {
			return errors.New("snapshot unpacks to too much data")
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("snapshot is not a valid tar: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			return errors.New("snapshot holds something other than a regular file")
		}
		if err := contract.ValidateSnapshotPath(h.Name); err != nil {
			return err
		}
		if files++; files > lim.files {
			return errors.New("snapshot holds too many files")
		}
		if h.Size < 0 || h.Size > lim.unpacked-total {
			return errors.New("snapshot unpacks to too much data")
		}
		total += h.Size
		if err := writeFile(root, h.Name, h.FileInfo().Mode(), tr); err != nil {
			return fmt.Errorf("unpack snapshot: %w", err)
		}
	}
}

func writeFile(root *os.Root, name string, mode fs.FileMode, content io.Reader) error {
	if d := path.Dir(name); d != "." {
		if err := root.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	perm := fs.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	// O_EXCL refuses a second entry for the same path.
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, content)
	return errors.Join(err, f.Close())
}

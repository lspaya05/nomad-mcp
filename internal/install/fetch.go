package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lspaya05/nomad-mcp/internal/release"
)

// Release is one published release whose signature has been checked.
type Release struct {
	env *Env
	v   *verified
}

// Fetch reads and verifies the manifest of a version. The first program of an
// installation arrives from a script that trusts GitHub over HTTPS; everything
// after it is checked against the keys built into that program.
func (e *Env) Fetch(ctx context.Context, version string) (*Release, error) {
	if len(e.Keys) == 0 {
		return nil, release.ErrNoKey
	}
	v, err := e.open(ctx, e.urlSource(version), "")
	if err != nil {
		return nil, fmt.Errorf("release %s: %w", version, err)
	}
	if v.Version != version {
		return nil, fmt.Errorf("the download of %s holds %s", version, v.Version)
	}
	return &Release{env: e, v: v}, nil
}

// RunnerImage is the image that jobs run, by digest; empty if the release has none.
func (r *Release) RunnerImage() string { return r.v.RunnerImage }

// Check reports whether the file at path is the release's build of program for
// this machine.
func (r *Release) Check(program, path string) error {
	file, err := r.v.Find(program, r.env.GOOS, r.env.GOARCH)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := file.Copy(io.Discard, f); err != nil {
		return fmt.Errorf("this program is not the signed %s: %w", r.v.Version, err)
	}
	return nil
}

// Package writes into dir what `install --package` reads, and returns the path of
// the bridge in it.
func (r *Release) Package(ctx context.Context, dir string) (string, error) {
	program := filepath.Join(dir, r.v.file.Name)
	err := download(ctx, r.env.urlSource(r.v.Version), r.v.file, program)
	for name, data := range map[string][]byte{release.ManifestName: r.v.manifest, release.SignatureName: r.v.signature} {
		err = errors.Join(err, os.WriteFile(filepath.Join(dir, name), data, 0o644))
	}
	if err == nil {
		err = os.Chmod(program, 0o755)
	}
	return program, err
}

// OwnsToken reports whether install stored the device token that is there.
func (e *Env) OwnsToken() (bool, error) {
	r, err := e.readRecord()
	return r.TokenCreated, err
}

// Status describes the installation: its version, its hub and the clients it
// registered the bridge with.
func (e *Env) Status() (version, hubURL string, clients []string, err error) {
	rec, p, err := e.state()
	if err != nil {
		return "", "", nil, err
	}
	if _, err := e.intact(p.Current); err != nil {
		return p.Current, rec.Hub, nil, err
	}
	for _, c := range []string{clientClaude, clientCodex} {
		if _, ok := rec.Clients[c]; ok {
			clients = append(clients, c)
		}
	}
	return p.Current, rec.Hub, clients, nil
}

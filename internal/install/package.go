package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/release"
)

// source opens the files of one release.
type source func(ctx context.Context, name string) (io.ReadCloser, error)

func dirSource(dir string) source {
	return func(_ context.Context, name string) (io.ReadCloser, error) {
		return os.Open(filepath.Join(dir, name))
	}
}

const downloadTimeout = 10 * time.Minute

// urlSource downloads from the release of one version. Redirects are followed,
// since no credential is sent, but never away from HTTPS.
func (e *Env) urlSource(version string) source {
	base := strings.TrimRight(e.Releases, "/") + "/" + version + "/"
	secure := func(u *url.URL) error {
		ip := net.ParseIP(u.Hostname())
		if u.Scheme == "https" || u.Scheme == "http" && ip != nil && ip.IsLoopback() {
			return nil
		}
		return errors.New("releases are downloaded over https only")
	}
	client := &http.Client{
		Transport: e.Transport,
		Timeout:   downloadTimeout,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			return secure(r.URL)
		},
	}
	return func(ctx context.Context, name string) (io.ReadCloser, error) {
		u, err := url.Parse(base + name)
		if err != nil {
			return nil, err
		}
		if err := secure(u); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("download %s: HTTP %d", name, resp.StatusCode)
		}
		return resp.Body, nil
	}
}

func readSmall(ctx context.Context, src source, name string, max int64) ([]byte, error) {
	r, err := src(ctx, name)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err == nil && int64(len(data)) > max {
		err = fmt.Errorf("%s is too large", name)
	}
	return data, err
}

// verified is a release whose signature has been checked.
type verified struct {
	release.Manifest
	manifest, signature []byte
	file                release.File // the bridge for this machine
}

// open reads and checks a release's manifest. digest, when set, is the pinned
// one, and is checked before anything in the manifest is trusted.
func (e *Env) open(ctx context.Context, src source, digest string) (*verified, error) {
	if len(e.Keys) == 0 {
		return nil, release.ErrNoKey
	}
	manifest, err := readSmall(ctx, src, release.ManifestName, release.MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	signature, err := readSmall(ctx, src, release.SignatureName, release.MaxSignatureBytes)
	if err != nil {
		return nil, err
	}
	return e.check(manifest, signature, digest)
}

func (e *Env) check(manifest, signature []byte, digest string) (*verified, error) {
	if digest != "" && release.Digest(manifest) != digest {
		return nil, errors.New("the manifest is not the pinned one: its digest differs")
	}
	m, err := e.Keys.Open(manifest, signature)
	if err != nil {
		return nil, err
	}
	file, err := m.Find(release.Bridge, e.GOOS, e.GOARCH)
	if err != nil {
		return nil, err
	}
	return &verified{Manifest: m, manifest: manifest, signature: signature, file: file}, nil
}

// verifyFile reads a release file only to check it.
func verifyFile(ctx context.Context, src source, file release.File) error {
	r, err := src(ctx, file.Name)
	if err != nil {
		return err
	}
	defer r.Close()
	return file.Copy(io.Discard, r)
}

// openPackage reads and checks the release in dir. That is a folder of release
// files, or an installed version, whose program is stored under another name: so
// that install can be run again through the launcher.
func (e *Env) openPackage(ctx context.Context, dir string) (source, *verified, error) {
	version := filepath.Base(dir)
	if contract.ValidateVersion(version) == nil && sameDir(dir, e.versionDir(version)) {
		v, err := e.intact(version)
		if err != nil {
			return nil, nil, err
		}
		installed := dirSource(dir)
		return func(ctx context.Context, name string) (io.ReadCloser, error) {
			if name == v.file.Name {
				name = e.exe()
			}
			return installed(ctx, name)
		}, v, nil
	}
	src := dirSource(dir)
	v, err := e.open(ctx, src, "")
	return src, v, err
}

func sameDir(a, b string) bool {
	x, errX := os.Stat(a)
	y, errY := os.Stat(b)
	return errX == nil && errY == nil && os.SameFile(x, y)
}

// compatible checks that the hub speaks the release's protocol.
func compatible(v *verified, pin contract.PinResponse) error {
	if v.Protocol < pin.MinProtocol || v.Protocol > pin.Protocol {
		return fmt.Errorf("release %s speaks protocol %d and the hub %d to %d; upgrade the hub first",
			v.Version, v.Protocol, pin.MinProtocol, pin.Protocol)
	}
	return nil
}

func (e *Env) versionDir(version string) string { return filepath.Join(e.Root(), dirVersions, version) }

// intact checks that an installed version is still exactly what was signed, and
// returns its release.
func (e *Env) intact(version string) (*verified, error) {
	dir := e.versionDir(version)
	manifest, err := os.ReadFile(filepath.Join(dir, release.ManifestName))
	if err != nil {
		return nil, err
	}
	signature, err := os.ReadFile(filepath.Join(dir, release.SignatureName))
	if err != nil {
		return nil, err
	}
	// A key being rotated out must stay compiled in while a version it signed can
	// still be rolled back to.
	v, err := e.check(manifest, signature, "")
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, e.exe()))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := v.file.Copy(io.Discard, f); err != nil {
		return nil, err
	}
	if v.Version != version {
		return nil, fmt.Errorf("%s holds release %s", dir, v.Version)
	}
	return v, nil
}

const stagingPrefix = ".staging-"

// stage places a release under versions/ without switching to it. The version
// directory appears complete or not at all.
func (e *Env) stage(ctx context.Context, src source, v *verified) error {
	dir := e.versionDir(v.Version)
	have, err := e.intact(v.Version)
	if err == nil {
		if release.Digest(have.manifest) == release.Digest(v.manifest) {
			return nil
		}
		// Replacing a working version in place could leave none, and a published
		// version never changes.
		return fmt.Errorf("%s is installed with other content; release a new version", v.Version)
	}
	if _, err := os.Stat(dir); err == nil && inUse(dir) {
		return fmt.Errorf("%s differs from the release and is in use; close its tabs and try again", dir)
	}
	versions := filepath.Join(e.Root(), dirVersions)
	if err := os.MkdirAll(versions, 0o700); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(versions, stagingPrefix)
	if err != nil {
		return err
	}
	// Once renamed there is nothing left under this name.
	defer os.RemoveAll(staging)

	if err := e.step("staging"); err != nil {
		return err
	}
	program := filepath.Join(staging, e.exe())
	if err := download(ctx, src, v.file, program); err != nil {
		return err
	}
	for name, data := range map[string][]byte{release.ManifestName: v.manifest, release.SignatureName: v.signature} {
		if err := writeAtomic(filepath.Join(staging, name), data, 0o600); err != nil {
			return err
		}
	}
	if err := e.step("downloaded"); err != nil {
		return err
	}
	if err := e.smoke(ctx, program, v.Version); err != nil {
		return err
	}
	if err := e.step("smoke-tested"); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := e.step("renaming"); err != nil {
		return err
	}
	return os.Rename(staging, dir)
}

func download(ctx context.Context, src source, file release.File, path string) (err error) {
	r, err := src(ctx, file.Name)
	if err != nil {
		return err
	}
	defer r.Close()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	defer func() {
		if closed := f.Close(); err == nil {
			err = closed
		}
	}()
	if err := file.Copy(f, r); err != nil {
		return err
	}
	return f.Sync()
}

// smoke runs the staged program, which shows that it starts on this machine and
// is the version and platform it claims.
func (e *Env) smoke(ctx context.Context, program, version string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var out []byte
	var err error
	for attempt := 0; ; attempt++ {
		out, err = e.Command(ctx, program, "version")
		// Another thread of this process may still hold the new file open.
		if !errors.Is(err, syscall.ETXTBSY) || attempt == 50 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("the new version does not start: %w", err)
	}
	want := release.Bridge + " " + version + " " + e.GOOS + "/" + e.GOARCH
	if got := strings.TrimSpace(string(out)); got != want {
		return fmt.Errorf("the new version calls itself %.100q, not %q", got, want)
	}
	return nil
}

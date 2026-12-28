// Package release describes, signs and checks a published release.
//
// A release is manifest.json, its signature and the binaries it lists. The
// signature is made offline; the public keys are compiled into the program that
// checks it.
package release

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// publicKeys lists the base64 Ed25519 public keys that may sign a release,
// separated by spaces. It is empty until a person makes a key (see docs/manual-setup.md),
// and nothing installs or updates while it is.
const publicKeys = ""

const (
	ManifestName  = "manifest.json"
	SignatureName = "manifest.json.sig"

	// Bridge is the program that install and update place on a host.
	Bridge = "pane-cluster"

	MaxManifestBytes  = 64 << 10
	MaxSignatureBytes = 1 << 10
	MaxBinaryBytes    = 256 << 20

	// signingContext keeps a signature from meaning anything elsewhere.
	signingContext = "pane-cluster manifest v1\n"
)

// Manifest lists one version's files.
type Manifest struct {
	Version  string `json:"version"`
	Protocol int    `json:"protocol"`
	Go       string `json:"go"`
	// RunnerImage is the image that test jobs run, as name@sha256:digest.
	RunnerImage string `json:"runner_image,omitempty"`
	Files       []File `json:"files"`
}

// File is one binary of a release.
type File struct {
	Name    string `json:"name"`
	Program string `json:"program"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
}

// Keys is the set of keys a signature is checked against.
type Keys []ed25519.PublicKey

// CompiledKeys returns the keys built into this program.
func CompiledKeys() (Keys, error) { return ParseKeys(publicKeys) }

// ParseKeys reads space-separated base64 public keys.
func ParseKeys(s string) (Keys, error) {
	var keys Keys
	for _, f := range strings.Fields(s) {
		k, err := base64.StdEncoding.DecodeString(f)
		if err != nil || len(k) != ed25519.PublicKeySize {
			return nil, errors.New("a release public key is malformed")
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// ErrNoKey means this build cannot check any release.
var ErrNoKey = errors.New("this build has no release public key, so it cannot verify a release; see docs/manual-setup.md, Releases")

// Sign returns the content of the signature file for a manifest.
func Sign(key ed25519.PrivateKey, manifest []byte) []byte {
	sig := ed25519.Sign(key, append([]byte(signingContext), manifest...))
	return []byte(base64.StdEncoding.EncodeToString(sig) + "\n")
}

// Open checks the signature and only then reads the manifest.
func (keys Keys) Open(manifest, signature []byte) (Manifest, error) {
	var m Manifest
	if len(keys) == 0 {
		return m, ErrNoKey
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(signature)))
	signed := append([]byte(signingContext), manifest...)
	ok := false
	for _, k := range keys {
		ok = ok || (err == nil && ed25519.Verify(k, signed, sig))
	}
	if !ok {
		return m, errors.New("the manifest signature is not valid for any release key")
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return Manifest{}, fmt.Errorf("manifest: %w", err)
	}
	if err := contract.ValidateVersion(m.Version); err != nil {
		return Manifest{}, fmt.Errorf("manifest version %q: %w", m.Version, err)
	}
	if m.RunnerImage != "" && !imageName.MatchString(m.RunnerImage) {
		return Manifest{}, errors.New("the runner image must be given by digest")
	}
	for _, f := range m.Files {
		if !fileName.MatchString(f.Name) || f.Size <= 0 || f.Size > MaxBinaryBytes || contract.ValidateDigest(f.SHA256) != nil {
			return Manifest{}, fmt.Errorf("manifest entry %q is not usable", f.Name)
		}
	}
	return m, nil
}

// The image is used in a job variable and given to Docker.
var imageName = regexp.MustCompile(`^[a-z0-9][a-z0-9./:_-]{0,200}@sha256:[0-9a-f]{64}$`)

// A file name is used in a path and a URL.
var fileName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

// Find returns the file of a program built for a platform.
func (m Manifest) Find(program, goos, goarch string) (File, error) {
	for _, f := range m.Files {
		if f.Program == program && f.OS == goos && f.Arch == goarch {
			return f, nil
		}
	}
	return File{}, fmt.Errorf("release %s has no %s for %s/%s", m.Version, program, goos, goarch)
}

// Digest is the SHA-256 of a manifest, which the hub pins.
func Digest(manifest []byte) string {
	sum := sha256.Sum256(manifest)
	return hex.EncodeToString(sum[:])
}

// Copy writes exactly the file that f describes from r to w, or fails.
func (f File) Copy(w io.Writer, r io.Reader) error {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(r, f.Size+1))
	if err != nil {
		return err
	}
	if n != f.Size {
		return fmt.Errorf("%s is not %d bytes long", f.Name, f.Size)
	}
	if hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return fmt.Errorf("%s does not match its SHA-256", f.Name)
	}
	return nil
}

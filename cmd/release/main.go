// Command release builds a release, and signs and checks its manifest. The
// private key is only ever read on the machine of the person who signs.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/lspaya05/nomad-mcp/internal/release"
	"github.com/lspaya05/nomad-mcp/internal/secretfile"
)

const usage = `usage:
  release build -version vX.Y.Z -out DIR [-runner-image NAME@sha256:DIGEST]
                                           (run in the repository root)
  release keygen -key FILE
  release sign -key FILE -dir DIR
  release verify -dir DIR -public-key KEY
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	f.SetOutput(stderr)
	version := f.String("version", "", "release version, vX.Y.Z")
	out := f.String("out", "dist", "output directory")
	dir := f.String("dir", "dist", "directory that holds the release files")
	keyFile := f.String("key", "", "private key file")
	public := f.String("public-key", "", "base64 public key")
	image := f.String("runner-image", "", "runner image of the release, as name@sha256:digest")
	if err := f.Parse(args[1:]); err != nil || f.NArg() != 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "build":
		err = release.Build(ctx, *version, *image, *out, stderr)
	case "keygen":
		err = keygen(*keyFile, stdout)
	case "sign":
		err = sign(*keyFile, *dir, stdout)
	case "verify":
		err = verify(*dir, *public, stdout)
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "release:", err)
		return 1
	}
	return 0
}

// keygen writes a new private key and prints its public key. It never replaces a
// key file.
func keygen(path string, stdout io.Writer) error {
	if path == "" {
		return errors.New("set -key to a file outside the repository")
	}
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	seed := base64.StdEncoding.EncodeToString(private.Seed())
	if err := secretfile.Write(path, []byte(seed+"\n")); err != nil {
		return err
	}
	fmt.Fprintln(stdout, base64.StdEncoding.EncodeToString(public))
	return nil
}

func readKey(path string) (ed25519.PrivateKey, error) {
	text, err := secretfile.ReadToken(path)
	if err != nil {
		return nil, err
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("the key file does not hold a signing key")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// sign checks that the files are the ones the manifest lists, signs it and
// prints what to pin.
func sign(keyFile, dir string, stdout io.Writer) error {
	key, err := readKey(keyFile)
	if err != nil {
		return err
	}
	manifest, err := os.ReadFile(filepath.Join(dir, release.ManifestName))
	if err != nil {
		return err
	}
	signature := release.Sign(key, manifest)
	m, err := release.Keys{key.Public().(ed25519.PublicKey)}.Open(manifest, signature)
	if err != nil {
		return err
	}
	if err := checkFiles(m, dir, stdout); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, release.SignatureName), signature, 0o644); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "signed", m.Version, release.Digest(manifest))
	return nil
}

func verify(dir, public string, stdout io.Writer) error {
	keys, err := release.ParseKeys(public)
	if err != nil || len(keys) == 0 {
		return errors.New("set -public-key")
	}
	manifest, err := os.ReadFile(filepath.Join(dir, release.ManifestName))
	if err != nil {
		return err
	}
	signature, err := os.ReadFile(filepath.Join(dir, release.SignatureName))
	if err != nil {
		return err
	}
	m, err := keys.Open(manifest, signature)
	if err != nil {
		return err
	}
	if err := checkFiles(m, dir, stdout); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "verified", m.Version, release.Digest(manifest))
	return nil
}

// checkFiles checks every listed file that is in dir, and that at least one is,
// and names each one. A file that looks like a program of ours and is not listed,
// such as a second download saved under another name, fails: a person is about to
// run something from this folder.
func checkFiles(m release.Manifest, dir string, stdout io.Writer) error {
	listed := map[string]release.File{}
	for _, f := range m.Files {
		listed[f.Name] = f
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	found := 0
	for _, entry := range entries {
		f, ok := listed[entry.Name()]
		if !ok {
			if strings.HasPrefix(strings.ToLower(entry.Name()), release.Bridge) {
				return fmt.Errorf("%s is not a file of release %s; do not run it", entry.Name(), m.Version)
			}
			continue
		}
		file, err := os.Open(filepath.Join(dir, f.Name))
		if err != nil {
			return err
		}
		err = f.Copy(io.Discard, file)
		file.Close()
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, "checked", f.Name)
		found++
	}
	if found == 0 {
		return errors.New("none of the release's files are in " + dir)
	}
	return nil
}

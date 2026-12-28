package system

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Owned maps each file that setup or join wrote to the SHA-256 of what it wrote,
// and of what it replaced, so that a crash between recording and writing loses
// nothing. A file is ours only while it holds one of these.
type Owned map[string][]string

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// state reports whether the file at p is there, and whether it is ours.
func (m *Machine) state(o Owned, p string) (exists, ours bool, err error) {
	data, err := m.Read(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return true, false, err
	}
	return true, slices.Contains(o[p], digest(data)), nil
}

// Owns reports whether the file at p is there and ours.
func (m *Machine) Owns(o Owned, p string) bool {
	_, ours, err := m.state(o, p)
	return ours && err == nil
}

// Adopt records the file at p as ours if it holds exactly data.
func (m *Machine) Adopt(o Owned, p string, data []byte) error {
	held, err := m.Read(p)
	if errors.Is(err, fs.ErrNotExist) || err == nil && digest(held) != digest(data) {
		return nil
	}
	if err == nil {
		o[p] = []string{digest(data)}
	}
	return err
}

// Changed reports whether the file at p was recorded as ours and no longer holds
// what was written.
func (m *Machine) Changed(o Owned, p string) bool {
	exists, ours, err := m.state(o, p)
	return err == nil && exists && !ours && len(o[p]) > 0
}

// Claim writes a file that is ours: one that is not there yet, or that holds
// what we wrote before. It saves the record before it writes.
func (m *Machine) Claim(o Owned, save func() error, p string, data []byte, mode fs.FileMode) error {
	exists, ours, err := m.state(o, p)
	if err != nil {
		return err
	}
	if exists && !ours {
		return fmt.Errorf("%s exists and pane-cluster did not write it, or it was changed since, so it is left alone", p)
	}
	hashes := []string{digest(data)}
	if exists {
		old, err := m.Read(p)
		if err != nil {
			return err
		}
		if h := digest(old); h != hashes[0] {
			hashes = append(hashes, h)
		}
	}
	o[p] = hashes
	if err := save(); err != nil {
		return err
	}
	return m.Write(p, data, mode)
}

// Release removes the file at p if it is ours, and says so if it is kept.
func (m *Machine) Release(o Owned, p string) error {
	exists, ours, err := m.state(o, p)
	switch {
	case err != nil:
		return err
	case exists && !ours:
		fmt.Fprintln(m.Out, "kept, because pane-cluster did not write it or it was changed:", p)
	case exists:
		if err := os.Remove(m.Path(p)); err != nil {
			return err
		}
	}
	delete(o, p)
	return nil
}

// Nomad's places.
const (
	NomadUnit = "/etc/systemd/system/nomad.service"
	NomadDir  = "/etc/nomad.d"
	NomadData = "/opt/nomad"
)

// ForeignNomad says what shows a Nomad that is not ours, or "". ourDirs says
// that we made its directories. A file that only root can read is passed over:
// the run that changes anything is root and looks again.
func (m *Machine) ForeignNomad(ctx context.Context, o Owned, ourDirs bool) string {
	foreign := func(p string) bool {
		exists, ours, err := m.state(o, p)
		return exists && !ours && !errors.Is(err, fs.ErrPermission)
	}
	for _, p := range []string{NomadBinary, NomadUnit} {
		if foreign(p) {
			return p
		}
	}
	if !ourDirs {
		for _, p := range []string{NomadDir, NomadData} {
			if m.Exists(p) {
				return p
			}
		}
	}
	found := ""
	_ = filepath.WalkDir(m.Path(NomadDir), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // a missing or unreadable directory
		}
		rel, err := filepath.Rel(m.Path(NomadDir), path)
		if p := NomadDir + "/" + filepath.ToSlash(rel); err == nil && foreign(p) {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	if found != "" {
		return found
	}
	if path, err := m.LookPath("nomad"); err == nil && path != NomadBinary {
		return path
	}
	if !m.Exists(NomadUnit) {
		if _, err := m.Run(ctx, Cmd{Name: "systemctl", Args: []string{"cat", "nomad.service"}}); err == nil {
			return "the nomad service"
		}
	}
	return ""
}

// WarnBefore is how long before a certificate expires everyone is told.
const WarnBefore = 30 * 24 * time.Hour

// CertExpiry returns when a PEM certificate stops working.
func CertExpiry(data []byte) (time.Time, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return time.Time{}, errors.New("that is not a certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, err
	}
	return cert.NotAfter, nil
}

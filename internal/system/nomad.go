package system

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// NomadVersion is the only version setup and join install.
const NomadVersion = "2.1.1"

// The SHA-256 of each pinned download, from HashiCorp's SHA256SUMS file.
var nomadSums = map[string]string{
	"amd64": "073084f7690fdaea756ff1eff8b669b25c3a6c17778f19ae0c47606973ed3f39",
	"arm64": "ed7222af2f9b924262a8c4e053688ad9e7a7c82fa9485d6d147261072b3b8d50",
}

const (
	NomadBinary = "/usr/local/bin/nomad"
	maxNomadZip = 256 << 20
	maxNomad    = 512 << 20
)

// ForeignNomad says what shows that someone else's Nomad is here, or "".
func (m *Machine) ForeignNomad(ctx context.Context) string {
	for _, p := range []string{NomadBinary, "/etc/nomad.d", "/opt/nomad", "/etc/systemd/system/nomad.service"} {
		if m.Exists(p) {
			return p
		}
	}
	if path, err := m.LookPath("nomad"); err == nil {
		return path
	}
	if _, err := m.Run(ctx, Cmd{Name: "systemctl", Args: []string{"cat", "nomad.service"}}); err == nil {
		return "the nomad service"
	}
	return ""
}

// InstallNomad downloads the pinned Nomad, checks it and places it.
func (m *Machine) InstallNomad(ctx context.Context) error {
	want := nomadSums[m.Arch]
	if m.NomadSums != nil {
		want = m.NomadSums[m.Arch]
	}
	if want == "" {
		return fmt.Errorf("there is no pinned Nomad for %s", m.Arch)
	}
	url := "https://releases.hashicorp.com/nomad/" + NomadVersion + "/nomad_" + NomadVersion + "_linux_" + m.Arch + ".zip"
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Transport: m.Transport}).Do(req)
	if err != nil {
		return fmt.Errorf("download Nomad: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download Nomad: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxNomadZip))
	if err != nil {
		return fmt.Errorf("download Nomad: %w", err)
	}
	if sum := sha256.Sum256(data); !strings.EqualFold(hex.EncodeToString(sum[:]), want) {
		return errors.New("the Nomad download does not match its pinned SHA-256")
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	f, err := archive.Open("nomad")
	if err != nil {
		return err
	}
	defer f.Close()
	program, err := io.ReadAll(io.LimitReader(f, maxNomad))
	if err != nil {
		return err
	}
	return m.Write(NomadBinary, program, 0o755)
}

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/hub"
)

// nomadFiles writes a self-signed certificate, its key and a token.
func nomadFiles(t *testing.T) settings {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	certFile := write("cert.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}))
	s := settings{
		address: "https://127.0.0.1:4646", namespace: "pane-cluster", hubURL: "https://hub.example:8444",
		caFile: certFile, certFile: certFile,
		keyFile:   write("key.pem", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})),
		tokenFile: write("token", []byte("nomad-secret\n")),
	}
	makePrivate(t, s.keyFile, s.tokenFile)
	return s
}

func TestNewNomad(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(*testing.T, *settings)
		want   []string // parts of the error; none means success
	}{
		"complete":      {func(*testing.T, *settings) {}, nil},
		"nothing":       {func(_ *testing.T, s *settings) { *s = settings{} }, []string{"-nomad-addr", "-nomad-namespace", "-nomad-token-file", "-nomad-ca", "-nomad-cert", "-nomad-key", "-hub-url"}},
		"no address":    {func(_ *testing.T, s *settings) { s.address = "" }, []string{"-nomad-addr is not set"}},
		"plain Nomad":   {func(_ *testing.T, s *settings) { s.address = "http://127.0.0.1:4646" }, []string{"-nomad-addr must"}},
		"plain hub":     {func(_ *testing.T, s *settings) { s.hubURL = "http://127.0.0.1:8780" }, []string{"-hub-url must"}},
		"no token file": {func(t *testing.T, s *settings) { s.tokenFile = filepath.Join(t.TempDir(), "none") }, []string{"-nomad-token-file"}},
		"open token":    {func(t *testing.T, s *settings) { makeShared(t, s.tokenFile) }, []string{"-nomad-token-file"}},
		"open key":      {func(t *testing.T, s *settings) { makeShared(t, s.keyFile) }, []string{"-nomad-key"}},
		"no CA":         {func(t *testing.T, s *settings) { s.caFile = filepath.Join(t.TempDir(), "none") }, []string{"none"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := nomadFiles(t)
			c.change(t, &s)
			sched, err := newNomad(s)
			if c.want == nil {
				if err != nil || sched == nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted")
			}
			for _, part := range c.want {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("%q does not say %q", err, part)
				}
			}
			if strings.Contains(err.Error(), "nomad-secret") {
				t.Errorf("the error shows the token: %v", err)
			}
		})
	}
}

// Every flag reaches its setting.
func TestServePassesTheSettings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writePolicy(t, dir)
	want := settings{"https://a", "ns", "tok", "ca", "cert", "key", "https://h"}
	var got settings
	var stderr strings.Builder
	args := []string{"serve", "-data", dir}
	for i, name := range []string{"nomad-addr", "nomad-namespace", "nomad-token-file", "nomad-ca", "nomad-cert", "nomad-key", "hub-url"} {
		value := []string{want.address, want.namespace, want.tokenFile, want.caFile, want.certFile, want.keyFile, want.hubURL}[i]
		args = append(args, "-"+name, value)
	}
	code := run(t.Context(), slices.Clone(args), io.Discard, &stderr, func(s settings) (hub.Scheduler, error) {
		got = s
		return newNomad(settings{})
	})
	if code != 1 || got != want || !strings.Contains(stderr.String(), "-hub-url is not set") {
		t.Errorf("code %d, settings %+v, %q", code, got, stderr.String())
	}
}

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/hub"
)

// issue signs a certificate with the parent's key, or with its own for a CA.
func issue(t *testing.T, template, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, []byte, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template.NotBefore, template.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	if parent == nil {
		parent, parentKey = template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), key
}

// nomadFiles writes a CA, a client certificate, its key and a token, and returns
// the TLS setup of a Nomad that accepts only that CA's clients.
func nomadFiles(t *testing.T) (settings, *tls.Config) {
	t.Helper()
	ca, caPEM, caKey := issue(t, &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, nil, nil)
	server, _, serverKey := issue(t, &x509.Certificate{SerialNumber: big.NewInt(2), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, ca, caKey)
	_, clientPEM, clientKey := issue(t, &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "hub"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, ca, caKey)
	der, err := x509.MarshalECPrivateKey(clientKey)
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
	s := settings{
		address: "https://127.0.0.1:4646", namespace: "pane-cluster", hubURL: "https://hub.example:8444",
		caFile:    write("ca.pem", caPEM),
		certFile:  write("cert.pem", clientPEM),
		keyFile:   write("key.pem", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})),
		tokenFile: write("token", []byte("nomad-secret\n")),
	}
	makePrivate(t, s.keyFile, s.tokenFile)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return s, &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{server.Raw}, PrivateKey: serverKey}},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
	}
}

// What serve is given is what Nomad receives, over mTLS.
func TestNewNomadTalksToNomad(t *testing.T) {
	t.Parallel()
	s, serverTLS := nomadFiles(t)
	s.namespace = "other-namespace" // not the default
	var dispatched atomic.Bool
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Nomad-Token"); got != "nomad-secret" {
			t.Errorf("token = %q", got)
		}
		if got := r.URL.Query().Get("namespace"); got != s.namespace {
			t.Errorf("namespace = %q", got)
		}
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || r.TLS.PeerCertificates[0].Subject.CommonName != "hub" {
			t.Error("no client certificate")
		}
		w.Header().Set("X-Nomad-Index", "1")
		w.Header().Set("X-Nomad-LastContact", "0")
		w.Header().Set("X-Nomad-KnownLeader", "true")
		if r.URL.Path != "/v1/job/go-small/dispatch" {
			_, _ = io.WriteString(w, `{"ID":"go-small/dispatch-1"}`)
			return
		}
		var body struct{ Meta map[string]string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Meta["hub_url"] != s.hubURL {
			t.Errorf("meta = %v, %v", body.Meta, err)
		}
		dispatched.Store(true)
		_, _ = io.WriteString(w, `{"DispatchedJobID":"go-small/dispatch-1","JobCreateIndex":2}`)
	}))
	server.TLS = serverTLS
	server.StartTLS()
	t.Cleanup(server.Close)
	s.address = server.URL

	sched, err := newNomad(s)
	if err != nil {
		t.Fatal(err)
	}
	child, err := sched.Dispatch(t.Context(), hub.Dispatch{
		RunID: "r-0123456789abcdef0123456789abcdef", Template: "go", Profile: "small", SnapshotDigest: strings.Repeat("ab", 32),
	})
	if err != nil || child != "go-small/dispatch-1" || !dispatched.Load() {
		t.Errorf("dispatch = %q, %v", child, err)
	}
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
			s, _ := nomadFiles(t)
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

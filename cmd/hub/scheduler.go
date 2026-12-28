package main

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/clock"
	"github.com/lspaya05/nomad-mcp/internal/hub"
	"github.com/lspaya05/nomad-mcp/internal/nomad"
	"github.com/lspaya05/nomad-mcp/internal/secretfile"
	"github.com/lspaya05/nomad-mcp/internal/system"
)

// settings connects serve to Nomad. Secrets are only ever named by file.
type settings struct {
	address, namespace, tokenFile string
	caFile, certFile, keyFile     string
	hubURL                        string
}

func (s *settings) register(f *flag.FlagSet) {
	f.StringVar(&s.address, "nomad-addr", "", "Nomad server URL (https)")
	f.StringVar(&s.namespace, "nomad-namespace", nomad.DefaultNamespace, "Nomad namespace of the jobs")
	f.StringVar(&s.tokenFile, "nomad-token-file", "", "file holding the hub's Nomad token, readable only by you")
	f.StringVar(&s.caFile, "nomad-ca", "", "CA certificate of the Nomad cluster")
	f.StringVar(&s.certFile, "nomad-cert", "", "client certificate for Nomad")
	f.StringVar(&s.keyFile, "nomad-key", "", "key of the client certificate, readable only by you")
	f.StringVar(&s.hubURL, "hub-url", "", "URL at which runners reach this hub (https)")
}

// certExpiry is when the first of the hub's certificates stops working, or zero.
// The server's certificate is made with the client's, so it expires with it.
func (s *settings) certExpiry() time.Time {
	var first time.Time
	for _, path := range []string{s.caFile, s.certFile} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if end, err := system.CertExpiry(data); err == nil && (first.IsZero() || end.Before(first)) {
			first = end
		}
	}
	return first
}

// newNomad checks the settings and reads the token. It does not contact Nomad.
func newNomad(s settings) (hub.Scheduler, error) {
	var problems []error
	for _, v := range []struct{ flag, value string }{
		{"nomad-addr", s.address},
		{"nomad-namespace", s.namespace},
		{"nomad-token-file", s.tokenFile},
		{"nomad-ca", s.caFile},
		{"nomad-cert", s.certFile},
		{"nomad-key", s.keyFile},
		{"hub-url", s.hubURL},
	} {
		if v.value == "" {
			problems = append(problems, fmt.Errorf("-%s is not set", v.flag))
		}
	}
	for _, v := range []struct{ flag, value string }{{"nomad-addr", s.address}, {"hub-url", s.hubURL}} {
		if u, err := url.Parse(v.value); v.value != "" && (err != nil || u.Scheme != "https" || u.Host == "") {
			problems = append(problems, fmt.Errorf("-%s must be like https://host:port", v.flag))
		}
	}
	if err := errors.Join(problems...); err != nil {
		return nil, err
	}
	token, err := secretfile.ReadToken(s.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("-nomad-token-file: %w", err)
	}
	if err := secretfile.Check(s.keyFile); err != nil {
		return nil, fmt.Errorf("-nomad-key: %w", err)
	}
	// The certificates are read by the client, which names a file it cannot use.
	return nomad.New(nomad.Config{
		Address:    s.address,
		Token:      token,
		Namespace:  s.namespace,
		CACert:     s.caFile,
		ClientCert: s.certFile,
		ClientKey:  s.keyFile,
		HubURL:     s.hubURL,
		Clock:      clock.System{},
	})
}

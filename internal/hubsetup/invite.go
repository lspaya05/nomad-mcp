package hubsetup

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/hub"
	"github.com/lspaya05/nomad-mcp/internal/invite"
	"github.com/lspaya05/nomad-mcp/internal/system"
)

const releasesURL = "https://github.com/lspaya05/nomad-mcp/releases/latest/download"

// Invite makes a code and prints the line to paste on the other computer. It
// runs as root: only root can read the CA key that signs a worker's certificate.
func (s *Setup) Invite(ctx context.Context, worker bool) error {
	rec, err := s.load()
	if err != nil {
		return err
	}
	if !rec.Done["serve"] {
		return errors.New("the hub is not set up yet")
	}
	code, err := s.invite(ctx, &rec, worker)
	if err != nil {
		return err
	}
	s.printLines(code)
	return nil
}

func (s *Setup) printLines(code string) {
	c, _ := invite.Parse(code)
	what := "uses the cluster"
	if c.Worker {
		what = "runs tests"
	}
	fmt.Fprintf(s.M.Out, "Paste this on the computer that %s. It works once, within %d minutes.\n\n", what, int(invite.TTL.Minutes()))
	fmt.Fprintf(s.M.Out, "  curl -fsSL %s/install.sh | sh -s -- join %s\n\n", releasesURL, code)
	fmt.Fprintf(s.M.Out, "On Windows, in PowerShell:\n\n  & ([scriptblock]::Create((irm %s/install.ps1))) join %s\n\n", releasesURL, code)
}

// invite makes the client's credential, and for a worker its certificate, and
// leaves them on the hub sealed under the code it returns.
func (s *Setup) invite(ctx context.Context, rec *record, worker bool) (string, error) {
	code, err := invite.New(rec.Host, worker)
	if err != nil {
		return "", err
	}
	var random [36]byte
	rand.Read(random[:])
	kind := "c"
	if worker {
		kind = "w"
	}
	bundle := invite.Bundle{
		Client: kind + "-" + hex.EncodeToString(random[:4]),
		Token:  base64.RawURLEncoding.EncodeToString(random[4:]),
		Hub:    "https://" + rec.Host + ":" + servePort,
	}
	var certExpires time.Time
	if worker {
		if err := s.workerCertificate(ctx, &bundle); err != nil {
			return "", err
		}
		bundle.Server = rec.IP + ":4647"
		if certExpires, err = system.CertExpiry([]byte(bundle.Cert)); err != nil {
			return "", fmt.Errorf("the worker's certificate: %w", err)
		}
	}
	sealed, err := code.Seal(bundle)
	if err != nil {
		return "", err
	}
	now := s.Now()
	data, err := json.Marshal(hub.Invite{
		Client: bundle.Client, TokenHash: hub.TokenHash(bundle.Token), ID: code.ID(),
		Sealed: sealed, Expires: now.Add(invite.TTL), CertExpires: certExpires,
	})
	if err != nil {
		return "", err
	}
	// The database belongs to the hub's user; root writing it would lock the hub out.
	_, err = s.M.Cmd(ctx, system.Cmd{Name: "runuser", Dir: "/", Stdin: data,
		Args: []string{"-u", serviceUsr, "--", s.M.Path(hubBinary), "invite-store", "-data", s.M.Path(dataDir)}})
	if err != nil {
		return "", err
	}
	fmt.Fprintln(s.M.Out, "made a credential for the client", bundle.Client)
	return code.String(), nil
}

// workerCertificate makes a Nomad client certificate that exists nowhere else.
func (s *Setup) workerCertificate(ctx context.Context, b *invite.Bundle) error {
	dir, err := os.MkdirTemp(s.M.Path(rootDir), "worker-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	ca := s.M.Path(caDir + "/nomad-agent-ca.pem")
	_, err = s.M.Cmd(ctx, system.Cmd{Name: s.M.Path(system.NomadBinary), Dir: dir, Args: []string{
		"tls", "cert", "create", "-client", "-region", "global",
		"-ca", ca, "-key", s.M.Path(caDir + "/nomad-agent-ca-key.pem")}})
	if err != nil {
		return err
	}
	for _, f := range []struct {
		path string
		into *string
	}{
		{ca, &b.CA},
		{dir + "/global-client-nomad.pem", &b.Cert},
		{dir + "/global-client-nomad-key.pem", &b.Key},
	} {
		data, err := os.ReadFile(f.path)
		if err != nil {
			return err
		}
		*f.into = string(data)
	}
	return nil
}

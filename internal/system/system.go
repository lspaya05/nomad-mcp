// Package system is how setup and join reach the machine they change: files
// under a root, system programs, downloads and the person's answers. Tests give
// it a temporary root and fake programs.
package system

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Cmd is one run of a program. Secrets go in Stdin, Env or files, never in Args.
type Cmd struct {
	Name  string
	Args  []string
	Env   []string // added to this process's
	Dir   string
	Stdin []byte
	// Interactive gives the program this terminal, for a password prompt or an
	// installer; only Stdin, if set, still replaces the input.
	Interactive bool
}

// Line is the command as text.
func (c Cmd) Line() string { return strings.Join(append([]string{c.Name}, c.Args...), " ") }

// Machine is the computer being changed.
type Machine struct {
	Root string // prefix of every absolute path; empty on a real machine
	Arch string
	// Run returns the program's standard output. Its error holds what the program
	// wrote to standard error.
	Run      func(context.Context, Cmd) ([]byte, error)
	LookPath func(string) (string, error)
	// Confirm asks a yes or no question at the terminal.
	Confirm   func(question string) (bool, error)
	Out       io.Writer
	Transport http.RoundTripper
	// Wait pauses between two tries.
	Wait func(context.Context, time.Duration) error
	// NomadSums overrides the pinned hashes in tests.
	NomadSums map[string]string
}

// Exec is Run on a real machine.
func Exec(ctx context.Context, c Cmd) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Env = append(os.Environ(), c.Env...)
	cmd.Dir = c.Dir
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if c.Interactive {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr
	}
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("%w: %s", err, bytes.TrimSpace(errs.Bytes()))
	}
	return out.Bytes(), nil
}

// Sleep is Wait on a real machine.
func Sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// Path places an absolute path of the machine under Root.
func (m *Machine) Path(p string) string {
	if m.Root == "" {
		return p
	}
	return filepath.Join(m.Root, filepath.FromSlash(p))
}

// Do runs a program and names it in the error.
func (m *Machine) Do(ctx context.Context, name string, args ...string) ([]byte, error) {
	return m.Cmd(ctx, Cmd{Name: name, Args: args})
}

// Cmd runs a program and names it in the error.
func (m *Machine) Cmd(ctx context.Context, c Cmd) ([]byte, error) {
	out, err := m.Run(ctx, c)
	if err != nil {
		err = fmt.Errorf("%s: %w", c.Line(), err)
	}
	return out, err
}

// Exists reports whether the machine has a file or directory at p.
func (m *Machine) Exists(p string) bool {
	_, err := os.Lstat(m.Path(p))
	return !errors.Is(err, fs.ErrNotExist)
}

// Write replaces the file at p, so that a reader never sees half of it.
func (m *Machine) Write(p string, data []byte, mode fs.FileMode) error {
	path := m.Path(p)
	if err := m.Mkdir(filepath.ToSlash(filepath.Dir(p)), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = os.Chmod(f.Name(), mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Mkdir makes the directory at p and any missing above it. The ones it makes get
// mode, also under a umask that would take bits away.
func (m *Machine) Mkdir(p string, mode fs.FileMode) error {
	var missing []string
	for dir := m.Path(p); ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) || dir == filepath.Dir(dir) {
			break
		}
		missing = append(missing, dir)
	}
	for _, dir := range slices.Backward(missing) {
		if err := os.Mkdir(dir, mode); err != nil {
			return err
		}
		if err := os.Chmod(dir, mode); err != nil {
			return err
		}
	}
	return nil
}

// Read returns the file at p.
func (m *Machine) Read(p string) ([]byte, error) { return os.ReadFile(m.Path(p)) }

// ReadJSON fills v from the file at p, and leaves it alone if there is none.
func (m *Machine) ReadJSON(p string, v any) error {
	data, err := m.Read(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = json.Unmarshal(data, v)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	return nil
}

// WriteJSON stores v at p.
func (m *Machine) WriteJSON(p string, v any, mode fs.FileMode) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return m.Write(p, append(data, '\n'), mode)
}

// Remove deletes files or whole directories; a missing one is fine.
func (m *Machine) Remove(paths ...string) error {
	for _, p := range paths {
		if err := os.RemoveAll(m.Path(p)); err != nil {
			return err
		}
	}
	return nil
}

// Tailnet is this machine's place on its tailnet.
type Tailnet struct {
	Name string // DNS name, without the final dot
	IP   string // IPv4
	// HTTPS reports whether the tailnet issues certificates.
	HTTPS bool
}

// Tailscale reads `tailscale status`.
func (m *Machine) Tailscale(ctx context.Context) (Tailnet, error) {
	var t Tailnet
	if _, err := m.LookPath("tailscale"); err != nil {
		return t, errors.New("Tailscale is not installed; install it, sign in and run this again")
	}
	out, err := m.Do(ctx, "tailscale", "status", "--json")
	if err != nil {
		return t, err
	}
	var status struct {
		BackendState string
		Self         struct {
			DNSName      string
			TailscaleIPs []string
		}
		CertDomains []string
	}
	if err := json.Unmarshal(out, &status); err != nil {
		return t, fmt.Errorf("tailscale status: %w", err)
	}
	for _, ip := range status.Self.TailscaleIPs {
		if !strings.Contains(ip, ":") {
			t.IP = ip
			break
		}
	}
	t.Name = strings.TrimSuffix(status.Self.DNSName, ".")
	t.HTTPS = len(status.CertDomains) > 0
	if status.BackendState != "Running" || t.IP == "" || t.Name == "" {
		return t, errors.New("Tailscale is not signed in with MagicDNS; run `tailscale up`, turn MagicDNS on and run this again")
	}
	return t, nil
}

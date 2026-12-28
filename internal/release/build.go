package release

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// Target is one binary that a release holds.
type Target struct{ Program, Package, OS, Arch string }

// Targets are the binaries of every release.
var Targets = []Target{
	{Bridge, "./cmd/pane-cluster", "linux", "arm64"},
	{Bridge, "./cmd/pane-cluster", "linux", "amd64"},
	{Bridge, "./cmd/pane-cluster", "windows", "amd64"},
	{Bridge, "./cmd/pane-cluster", "windows", "arm64"},
	{"pane-cluster-hub", "./cmd/hub", "linux", "arm64"},
	{"pane-cluster-hub", "./cmd/hub", "linux", "amd64"},
}

// Name is the target's file name in a release.
func (t Target) Name() string {
	name := t.Program + "_" + t.OS + "_" + t.Arch
	if t.OS == "windows" {
		name += ".exe"
	}
	return name
}

// Command is the go invocation that builds t reproducibly: the same source and
// Go version give the same bytes on any machine.
func (t Target) Command(version, out string) (args, env []string) {
	args = []string{"build", "-trimpath", "-buildvcs=false",
		"-ldflags", "-s -w -buildid= -X github.com/lspaya05/nomad-mcp/internal/version.Version=" + version,
		"-o", out, t.Package}
	env = []string{"CGO_ENABLED=0", "GOOS=" + t.OS, "GOARCH=" + t.Arch,
		"GOAMD64=v1", "GOARM64=v8.0", "GOFLAGS=", "GOEXPERIMENT=", "GOWORK=off"}
	return args, env
}

// Build builds every target of the module in the current directory into dir and
// writes the manifest and the two install scripts. runnerImage, which the
// release workflow has pushed, goes into the manifest.
func Build(ctx context.Context, version, runnerImage, dir string, log io.Writer) error {
	if err := contract.ValidateVersion(version); err != nil {
		return err
	}
	if runnerImage != "" && !imageName.MatchString(runnerImage) {
		return errors.New("the runner image must be given as name@sha256:digest")
	}
	goVersion, err := exec.CommandContext(ctx, "go", "env", "GOVERSION").Output()
	if err != nil {
		return fmt.Errorf("go env GOVERSION: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	m := Manifest{Version: version, Protocol: contract.Protocol, Go: strings.TrimSpace(string(goVersion)), RunnerImage: runnerImage}
	for _, t := range Targets {
		out := filepath.Join(dir, t.Name())
		args, env := t.Command(version, out)
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Env = append(os.Environ(), env...)
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("build %s: %w\n%s", t.Name(), err, output.Bytes())
		}
		f, err := Describe(t, out)
		if err != nil {
			return err
		}
		m.Files = append(m.Files, f)
		fmt.Fprintln(log, "built", t.Name(), f.SHA256)
	}
	if err := writeScripts(m, dir); err != nil {
		return err
	}
	data, err := m.Encode()
	if err != nil {
		return err
	}
	// Two people who build the same commit see the same line.
	fmt.Fprintln(log, "manifest", version, m.Go, Digest(data))
	return os.WriteFile(filepath.Join(dir, ManifestName), data, 0o644)
}

// Describe returns the manifest entry of a built file.
func Describe(t Target, path string) (File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return File{}, err
	}
	return File{Name: t.Name(), Program: t.Program, OS: t.OS, Arch: t.Arch, Size: int64(len(data)), SHA256: Digest(data)}, nil
}

// Encode returns the bytes of manifest.json.
func (m Manifest) Encode() ([]byte, error) {
	data, err := json.MarshalIndent(m, "", "  ")
	return append(data, '\n'), err
}

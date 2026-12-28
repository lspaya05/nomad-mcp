package scripts_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/release"
)

const markerEnv = "PANE_CLUSTER_SCRIPT_MARKER"

// The test binary stands in for pane-cluster.exe, which PowerShell must be able
// to start.
func TestMain(m *testing.M) {
	if marker := os.Getenv(markerEnv); marker != "" && len(os.Args) > 1 && os.Args[1] == "join" {
		if err := os.WriteFile(marker, []byte(strings.Join(os.Args[1:], " ")), 0o600); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// render returns the scripts of a release whose every program is body.
func render(body []byte) map[string][]byte {
	sum := sha256.Sum256(body)
	m := release.Manifest{Version: "v1.2.3"}
	for _, t := range release.Targets {
		m.Files = append(m.Files, release.File{Name: t.Name(), Program: t.Program, OS: t.OS, Arch: t.Arch, SHA256: hex.EncodeToString(sum[:])})
	}
	return release.Scripts(m)
}

func TestScriptsHoldTheReleaseAndNothingToFillIn(t *testing.T) {
	t.Parallel()
	for name, data := range render([]byte("program")) {
		s := string(data)
		if strings.Contains(s, "@SHA_") || strings.Contains(s, "@VERSION@") || strings.Contains(s, "\r") {
			t.Errorf("%s was not filled in:\n%s", name, s)
		}
		sum := sha256.Sum256([]byte("program"))
		if !strings.Contains(s, "releases/download/v1.2.3/") || !strings.Contains(s, hex.EncodeToString(sum[:])) {
			t.Errorf("%s does not name the release and its hash", name)
		}
	}
}

func ran(t *testing.T, marker string) string {
	t.Helper()
	data, err := os.ReadFile(marker)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// shell runs install.sh as `curl | sh -s -- args` does, with a fake curl and
// uname on the PATH. It returns what the downloaded program was given.
func shell(t *testing.T, script, served []byte, curlExit, system string, args ...string) (ranWith, output string, err error) {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	for name, content := range map[string]string{
		"served": string(served),
		"curl": `#!/bin/sh
while [ $# -gt 1 ]; do
	if [ "$1" = -o ]; then out=$2; fi
	shift
done
echo "$1" >>"$FAKE/urls"
cat "$FAKE/served" >"$out"
exit ` + curlExit + "\n",
		"uname": "#!/bin/sh\nif [ \"$1\" = -s ]; then echo " + system + "; else echo x86_64; fi\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "sh", append([]string{"-s", "--"}, args...)...)
	cmd.Stdin = strings.NewReader(string(script))
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE="+dir, markerEnv+"="+marker)
	out, err := cmd.CombinedOutput()
	return ran(t, marker), string(out), err
}

var fakeProgram = []byte("#!/bin/sh\necho \"$*\" >\"$" + markerEnv + "\"\n")

func TestShellScript(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux")
	}
	script := render(fakeProgram)["install.sh"]
	for name, c := range map[string]struct {
		served   []byte
		curlExit string
		system   string
		args     []string
		want     string // what the program was run with, or "" for not run
		says     string
	}{
		"join":            {fakeProgram, "0", "Linux", []string{"join", "CODE"}, "join CODE\n", ""},
		"hub":             {fakeProgram, "0", "Linux", []string{"hub", "--yes"}, "setup --yes\n", ""},
		"wrong hash":      {append(fakeProgram[:len(fakeProgram):len(fakeProgram)], '#'), "0", "Linux", []string{"join", "C"}, "", "does not match its SHA-256"},
		"cut-off file":    {fakeProgram[:20], "0", "Linux", []string{"join", "C"}, "", "does not match its SHA-256"},
		"failed download": {fakeProgram, "18", "Linux", []string{"join", "C"}, "", "download failed"},
		"macOS":           {fakeProgram, "0", "Darwin", []string{"join", "C"}, "", "no macOS build"},
		"other command":   {fakeProgram, "0", "Linux", []string{"uninstall"}, "", "join CODE"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, out, err := shell(t, script, c.served, c.curlExit, c.system, c.args...)
			if got != c.want || (err == nil) != (c.want != "") || !strings.Contains(out, c.says) {
				t.Fatalf("ran %q, %v:\n%s", got, err, out)
			}
		})
	}
}

// A script that arrives in part runs nothing, wherever it was cut.
func TestShellScriptCutOff(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux")
	}
	script := render(fakeProgram)["install.sh"]
	// All of it but the last newline is still complete.
	for end := 0; end < len(script)-1; end += 7 {
		if got, out, _ := shell(t, script[:end], fakeProgram, "0", "Linux", "join", "CODE"); got != "" {
			t.Fatalf("cut after %d bytes, it ran %q:\n%s", end, got, out)
		}
	}
	if got, out, err := shell(t, script[:len(script)-2], fakeProgram, "0", "Linux", "join", "CODE"); got != "" {
		t.Fatalf("without the last brace, it ran %q, %v:\n%s", got, err, out)
	}
}

// powershell runs install.ps1 the way the printed line does, with
// Invoke-WebRequest replaced by a copy of a local file.
func powershell(t *testing.T, script, served []byte) (ranWith, output string, err error) {
	t.Helper()
	dir := t.TempDir()
	marker, body, file := filepath.Join(dir, "marker"), filepath.Join(dir, "served"), filepath.Join(dir, "install.ps1")
	driver := filepath.Join(dir, "driver.ps1")
	for path, content := range map[string][]byte{
		body: served, file: script,
		driver: []byte(`function Invoke-WebRequest { param([switch]$UseBasicParsing, $OutFile, $Uri) Copy-Item $env:FAKE_BODY $OutFile }
& ([scriptblock]::Create((Get-Content -Raw $env:FAKE_SCRIPT))) join CODE
`),
	} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", driver)
	cmd.Env = append(os.Environ(), "FAKE_BODY="+body, "FAKE_SCRIPT="+file, markerEnv+"="+marker)
	out, err := cmd.CombinedOutput()
	return ran(t, marker), string(out), err
}

func TestPowerShellScript(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("install.ps1 is for Windows")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	script := render(program)["install.ps1"]
	// A script that does not parse leaves PowerShell's exit code at 0, so what
	// counts is what ran and why not.
	for name, c := range map[string]struct {
		script, served []byte
		want, says     string
	}{
		"complete":          {script, program, "join CODE", ""},
		"wrong hash":        {script, append(program[:len(program):len(program)], 0), "", "does not match its SHA-256"},
		"cut-off file":      {script, program[:len(program)/2], "", "does not match its SHA-256"},
		"cut-off script":    {script[:len(script)/2], program, "", "ParseException"},
		"without the brace": {script[:len(script)-len("} @args\n")], program, "", "ParseException"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, out, err := powershell(t, c.script, c.served)
			if got != c.want || c.want != "" && err != nil || !strings.Contains(out, c.says) {
				t.Fatalf("ran %q, %v:\n%s", got, err, out)
			}
		})
	}
}

package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// EnvRunpaneBin is where Pane says its CLI is.
const EnvRunpaneBin = "PANE_RUNPANE_BIN"

const waitDelay = 5 * time.Second

// Runpane runs Pane's CLI without a shell. The environment passes through
// unchanged: runpane reads the caller's Session and tab from it.
type Runpane struct {
	bin string
	// waitDelay is how long after a cancel Run waits for the output pipes.
	waitDelay time.Duration
}

// FindRunpane locates the CLI through PANE_RUNPANE_BIN, then PATH.
func FindRunpane(lookup func(string) (string, bool)) (*Runpane, error) {
	if p, ok := lookup(EnvRunpaneBin); ok && p != "" {
		return &Runpane{bin: p, waitDelay: waitDelay}, nil
	}
	p, err := exec.LookPath("runpane")
	if err != nil {
		return nil, fmt.Errorf("runpane was not found: set %s or add it to PATH", EnvRunpaneBin)
	}
	return &Runpane{bin: p, waitDelay: waitDelay}, nil
}

// Run returns what the command printed. The error is non-nil for a failed exit,
// and the output is still returned because runpane explains failures there.
func (r *Runpane) Run(ctx context.Context, args ...string) ([]byte, error) {
	cmd, err := command(ctx, r.bin, args)
	if err != nil {
		return nil, err
	}
	// A batch shim's child can outlive a canceled cmd.exe and hold the pipes.
	cmd.WaitDelay = r.waitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("runpane: %w: %s", err, tail(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	return s[max(0, len(s)-500):]
}

func isBatchFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".cmd" || ext == ".bat"
}

// batchLine builds the command line that runs a batch file through cmd.exe,
// which reads it unlike any other program. Inside quotes it leaves & | < > ( )
// and ^ alone, but it still expands % (and ! when delayed expansion is on), and a
// quote or newline ends the quoting. Arguments with those are refused: there is
// no escape that survives the batch file passing its arguments on.
func batchLine(cmdExe, script string, args []string) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, `"%s" /d /v:off /s /c "`, cmdExe)
	for i, a := range append([]string{script}, args...) {
		if strings.ContainsAny(a, "\"%!\r\n\x00") {
			return "", errors.New(`argument cannot be passed safely to a batch file: it contains " % ! or a line break`)
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		// Trailing backslashes would escape the closing quote for the program.
		slashes := len(a) - len(strings.TrimRight(a, `\`))
		b.WriteString(`"` + a + strings.Repeat(`\`, slashes) + `"`)
	}
	b.WriteByte('"')
	return b.String(), nil
}

// runpaneFailure is how runpane reports an error with --json.
type runpaneFailure struct {
	OK    *bool `json:"ok"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Next    string `json:"next"`
	} `json:"error"`
}

// runJSON runs a command and decodes its output into out. Unknown fields are
// ignored; the caller checks the ones it needs. A failed exit with a decodable
// result is not an error here, because the result says what failed.
func runJSON(ctx context.Context, r CommandRunner, out any, args ...string) ([]byte, error) {
	data, runErr := r.Run(ctx, args...)
	var failure runpaneFailure
	if json.Unmarshal(data, &failure) != nil {
		if runErr != nil {
			return data, runErr
		}
		return data, errors.New("runpane printed no JSON")
	}
	if e := failure.Error; e != nil && failure.OK != nil && !*failure.OK {
		return data, fmt.Errorf("runpane: %s: %s %s", e.Code, e.Message, e.Next)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return data, fmt.Errorf("runpane output has an unexpected shape: %w", err)
	}
	return data, nil
}

// CommandRunner is what Prove needs from Runpane.
type CommandRunner interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

package contract

import (
	"encoding/hex"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	lower     = "abcdefghijklmnopqrstuvwxyz"
	digits    = "0123456789"
	alnum     = lower + "ABCDEFGHIJKLMNOPQRSTUVWXYZ" + digits
	hexDigits = "0123456789abcdef"

	runIDPrefix = "r-"
	runIDHex    = 32
	digestHex   = 64
)

func invalid(format string, args ...any) error {
	return NewError(CodeInvalidArgument, fmt.Sprintf(format, args...))
}

// token checks length, first byte and character set. Messages never echo the value.
func token(field, s string, max int, first, rest string) error {
	if s == "" {
		return invalid("%s is required", field)
	}
	if len(s) > max {
		return invalid("%s is longer than %d bytes", field, max)
	}
	if strings.IndexByte(first, s[0]) < 0 {
		return invalid("%s starts with an unsupported character", field)
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(rest, s[i]) < 0 {
			return invalid("%s contains an unsupported character", field)
		}
	}
	return nil
}

func name(field, s string) error {
	return token(field, s, MaxNameBytes, lower, lower+digits+"-")
}

// NewRunID formats 16 random bytes as a run ID: "r-" and 32 lowercase hex digits.
func NewRunID(random [16]byte) string {
	return runIDPrefix + hex.EncodeToString(random[:])
}

// ValidateRunID checks the format made by NewRunID.
func ValidateRunID(id string) error {
	h, ok := strings.CutPrefix(id, runIDPrefix)
	if !ok || len(h) != runIDHex || token("run_id", h, runIDHex, hexDigits, hexDigits) != nil {
		return invalid("run_id is malformed")
	}
	return nil
}

// ValidateDigest checks for a SHA-256 written as 64 lowercase hex digits.
func ValidateDigest(d string) error {
	if len(d) != digestHex || token("digest", d, digestHex, hexDigits, hexDigits) != nil {
		return invalid("snapshot digest must be 64 lowercase hex digits")
	}
	return nil
}

// Validate checks the scope's kind and ID.
func (s Scope) Validate() error {
	id, ok := strings.CutPrefix(string(s), scopeSession)
	if !ok {
		if id, ok = strings.CutPrefix(string(s), scopePane); !ok {
			return invalid("scope must start with %q or %q", scopeSession, scopePane)
		}
	}
	return token("scope", id, MaxPaneIDBytes, alnum+"_", alnum+"._-")
}

// Validate checks both parts of the identity.
func (i Identity) Validate() error {
	if err := name("client ID", i.ClientID); err != nil {
		return err
	}
	return i.Scope.Validate()
}

// Validate checks the tool arguments.
func (r RunRequest) Validate() error {
	if err := token("request_id", r.RequestID, MaxRequestIDBytes, alnum, alnum+"._-"); err != nil {
		return err
	}
	if err := name("template", r.Template); err != nil {
		return err
	}
	return name("profile", r.Profile)
}

// Validate checks the run arguments and the digest.
func (r SubmitRequest) Validate() error {
	if err := r.RunRequest.Validate(); err != nil {
		return err
	}
	return ValidateDigest(r.SnapshotDigest)
}

// Validate checks the run ID and wait.
func (r StatusRequest) Validate() error {
	if err := ValidateRunID(r.RunID); err != nil {
		return err
	}
	if r.WaitMS < 0 || r.WaitMS > MaxWaitMS {
		return invalid("wait_ms must be from 0 to %d", MaxWaitMS)
	}
	return nil
}

// Validate checks the run ID and, when present, the cursor.
func (r ResultRequest) Validate() error {
	if err := ValidateRunID(r.RunID); err != nil {
		return err
	}
	if r.Cursor == "" {
		return nil
	}
	_, err := ParseCursor(r.Cursor)
	return err
}

// Validate checks the run ID.
func (r CancelRequest) Validate() error { return ValidateRunID(r.RunID) }

// Validate checks that the verdict is complete and agrees with itself.
func (r RunnerResult) Validate() error {
	if !r.Outcome.Valid() {
		return invalid("outcome is unknown")
	}
	if r.Counts.Passed < 0 || r.Counts.Failed < 0 || r.Counts.Skipped < 0 {
		return invalid("counts must not be negative")
	}
	if len(r.Reason) > MaxReasonBytes || !utf8.ValidString(r.Reason) {
		return invalid("reason must be UTF-8 of at most %d bytes", MaxReasonBytes)
	}
	if f := r.FirstFailure; f != nil {
		if f.Test == "" || len(f.Test) > MaxTestNameBytes || !utf8.ValidString(f.Test) {
			return invalid("first failure needs a UTF-8 test name of at most %d bytes", MaxTestNameBytes)
		}
		if len(f.Message) > MaxFailureBytes || !utf8.ValidString(f.Message) {
			return invalid("first failure message must be UTF-8 of at most %d bytes", MaxFailureBytes)
		}
	}
	switch r.Outcome {
	case OutcomePassed:
		if r.Counts.Failed > 0 || r.FirstFailure != nil {
			return invalid("a passed result cannot contain failures")
		}
	case OutcomeFailed:
		if r.FirstFailure == nil {
			return invalid("a failed result needs its first failure")
		}
	case OutcomeInfraError:
		if r.Reason == "" {
			return invalid("an infra_error result needs a reason")
		}
	}
	return nil
}

// ValidateSnapshotPath accepts only a clean, relative, slash-separated path that
// is safe to extract on Linux and Windows. The rules are the same on every OS, so
// a snapshot is valid everywhere or nowhere. The builder and the runner both apply
// them, because the runner must not trust the archive.
func ValidateSnapshotPath(p string) error {
	if len(p) > MaxSnapshotPathBytes || p == "." || !fs.ValidPath(p) {
		return invalid("snapshot path is not a clean relative path")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`\:<>"|?*`, r) {
			return invalid("snapshot path contains an unsupported character")
		}
	}
	for part := range strings.SplitSeq(p, "/") {
		// Windows drops trailing dots and spaces, so "a." would overwrite "a".
		if strings.TrimRight(part, ". ") != part {
			return invalid("snapshot path has a component ending in a dot or space")
		}
		if isGitDir(part) {
			return invalid("snapshot path is inside .git")
		}
		if isWindowsDevice(part) {
			return invalid("snapshot path uses a reserved Windows name")
		}
	}
	return nil
}

// isGitDir matches .git and its Windows short names, such as GIT~1.
func isGitDir(part string) bool {
	part = strings.ToLower(part)
	n, short := strings.CutPrefix(part, "git~")
	return part == ".git" || (short && n != "" && strings.Trim(n, digits) == "")
}

// isWindowsDevice matches names that Windows opens as a device, with or without
// an extension.
func isWindowsDevice(part string) bool {
	base, _, _ := strings.Cut(part, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	n, ok := strings.CutPrefix(base, "COM")
	if !ok {
		n, ok = strings.CutPrefix(base, "LPT")
	}
	return ok && utf8.RuneCountInString(n) == 1 && strings.Contains("123456789\u00b9\u00b2\u00b3", n)
}

// Source names the text that a result page is cut from.
type Source string

const (
	SourceFailure Source = "failure" // the first failure's message
	SourceLog     Source = "log"     // the uploaded log
	SourceJUnit   Source = "junit"   // the uploaded JUnit report
)

// Cursor is a byte position in one source. Its text form is "log:1234".
type Cursor struct {
	Source Source
	Offset int
}

func (c Cursor) String() string { return string(c.Source) + ":" + strconv.Itoa(c.Offset) }

// ParseCursor parses the exact form produced by String.
func ParseCursor(s string) (Cursor, error) {
	source, offset, _ := strings.Cut(s, ":")
	n, err := strconv.Atoi(offset)
	c := Cursor{Source: Source(source), Offset: n}
	if err != nil || n < 0 || n > MaxLogBytes || c.String() != s ||
		(c.Source != SourceFailure && c.Source != SourceLog && c.Source != SourceJUnit) {
		return Cursor{}, invalid("cursor is malformed")
	}
	return c, nil
}

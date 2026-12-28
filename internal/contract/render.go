package contract

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// toolResultOverhead covers {"content":[{"type":"text","text":""}],"isError":true}.
const toolResultOverhead = 64

const ellipsis = "..."

// Page is a slice of a source. Offset and Size count bytes of the stored source.
type Page struct {
	Source Source `json:"source"`
	Offset int    `json:"offset"`
	Size   int    `json:"size"` // of the whole source
	Text   string `json:"text"`
}

// NewPage builds a page from raw bytes read at c.Offset, normally MaxPageBytes
// of them. Bytes that are not printable UTF-8 become '?' one for one, so that
// offsets keep matching the stored source. A character cut off at the end is left
// for the next page. An offset at or past the end gives an empty page.
func NewPage(c Cursor, size int, chunk []byte) Page {
	if c.Offset+len(chunk) < size {
		for i := 1; i < utf8.UTFMax && i < len(chunk); i++ {
			if tail := chunk[len(chunk)-i:]; utf8.RuneStart(tail[0]) {
				if !utf8.FullRune(tail) {
					chunk = chunk[:len(chunk)-i]
				}
				break
			}
		}
	}
	return Page{Source: c.Source, Offset: c.Offset, Size: size, Text: clean(string(chunk))}
}

// OneLine makes s a single printable line of at most max bytes, for reasons and
// test names. It cuts on a character boundary.
func OneLine(s string, max int) string {
	s = strings.Join(strings.Fields(clean(s)), " ")
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// clean replaces invalid bytes and control characters, keeping the length.
func clean(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\r':
			b.WriteByte(' ')
		case r == utf8.RuneError && n == 1, r < 0x20 && r != '\n' && r != '\t', r == 0x7f:
			b.WriteByte('?')
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}

// serializedRune is the most bytes encoding/json uses for r, HTML escaping included.
func serializedRune(r rune) int {
	switch r {
	case '"', '\\', '\n', '\t':
		return 2
	case '<', '>', '&', '\u2028', '\u2029', utf8.RuneError:
		return 6
	}
	if r < 0x20 {
		return 6
	}
	return utf8.RuneLen(r)
}

func serializedLen(s string) int {
	n := 0
	for _, r := range s {
		n += serializedRune(r)
	}
	return n
}

// ReplySize bounds the serialized size of an MCP tool result with this one text item.
func ReplySize(text string) int { return serializedLen(text) + toolResultOverhead }

// prefix returns the longest prefix of s that serializes to at most max bytes.
func prefix(s string, max int) string {
	for i, r := range s {
		if max -= serializedRune(r); max < 0 {
			return s[:i]
		}
	}
	return s
}

// clip fits one line into max serialized bytes and marks a cut.
func clip(s string, max int) string {
	s = OneLine(s, len(s))
	if serializedLen(s) <= max {
		return s
	}
	return prefix(s, max-len(ellipsis)) + ellipsis
}

// RenderRun renders a run acknowledgement within MaxAckReply.
func RenderRun(r RunResponse) string {
	s := "run " + r.RunID + " " + string(r.State)
	if r.Existing {
		s += " (existing)"
	}
	if r.Excluded > 0 {
		s += fmt.Sprintf("\nsnapshot left out %d files", r.Excluded)
	}
	if d := r.CertDays; d != nil {
		if *d > 0 {
			s += fmt.Sprintf("\ncluster certificates expire in %d days: see pane-cluster-hub doctor", *d)
		} else {
			s += "\na cluster certificate has expired: see pane-cluster-hub doctor"
		}
	}
	return clipReply(s, MaxAckReply)
}

// RenderCancel renders a cancel acknowledgement within MaxAckReply.
func RenderCancel(r CancelResponse) string {
	return clipReply("run "+r.RunID+" "+string(r.State), MaxAckReply)
}

// RenderStatus renders a status within MaxStatusReply.
func RenderStatus(r StatusResponse) string {
	s := "run " + r.RunID + " " + string(r.State) + " " +
		(time.Duration(r.ElapsedMS) * time.Millisecond).Round(time.Second).String()
	reason := 320
	if i := r.Spawn; i != nil {
		reason = 160
		s += spawnLines(*i)
	}
	if r.Reason != "" {
		s += "\nreason: " + clip(r.Reason, reason)
	}
	return clipReply(s, MaxStatusReply)
}

// RenderError renders an error within MaxStatusReply. The text of an error that
// is not an *Error is withheld, because it may hold internal details.
func RenderError(err error) string {
	code, message := CodeOf(err), "internal error"
	if e, ok := asError(err); ok {
		message = e.Message
	}
	return clipReply(string(code)+": "+clip(message, 400), MaxStatusReply)
}

// RenderResult renders a result. Unfinished, passed and canceled runs stay within
// MaxStatusReply. The first reply names the JUnit cursor if a report exists. Failures, and any page the caller asked for by cursor, stay
// within MaxFailureReply. When more text exists the last line gives its cursor.
func RenderResult(r ResultResponse) string {
	head := "run " + r.RunID + " " + string(r.State)
	if r.Spawn != nil {
		head += "\nspawn run: there is no test result. Use status; the work is in its Pane." + spawnLines(*r.Spawn)
		if r.Reason != "" {
			head += "\nreason: " + clip(r.Reason, 120)
		}
		return clipReply(head, MaxStatusReply)
	}
	if !r.State.Terminal() {
		return clipReply(head+", not finished", MaxStatusReply)
	}

	firstPage := r.Page == nil || (r.Page.Source == SourceFailure && r.Page.Offset == 0)
	if firstPage {
		if r.State == StatePassed || r.State == StateFailed {
			head += fmt.Sprintf("\ntests: %d passed, %d failed, %d skipped", r.Counts.Passed, r.Counts.Failed, r.Counts.Skipped)
		}
		if r.Reason != "" {
			head += "\nreason: " + clip(r.Reason, 240)
		}
		if r.JUnitSize > 0 {
			head += "\njunit: cursor " + Cursor{Source: SourceJUnit}.String()
		}
		if r.FailedTest != "" {
			head += "\nfirst failure: " + clip(r.FailedTest, 256)
		}
	}
	if r.Page == nil {
		if r.LogSize > 0 {
			head += moreLine(Cursor{Source: SourceLog})
		}
		if r.State == StatePassed || r.State == StateCanceled {
			return clipReply(head, MaxStatusReply)
		}
		return clipReply(head, MaxFailureReply)
	}

	p := *r.Page
	if !firstPage {
		head += fmt.Sprintf("\n%s from byte %d of %d", p.Source, p.Offset, p.Size)
	}
	head += "\n"
	text := clean(p.Text)
	// Reserve room for the longest cursor line, so the cut never depends on it.
	reserve := serializedLen(moreLine(Cursor{Source: SourceFailure, Offset: MaxLogBytes}))
	shown := prefix(text, MaxFailureReply-ReplySize(head)-reserve)

	next := p.Offset + len(shown)
	switch {
	case next < p.Size:
		shown += moreLine(Cursor{Source: p.Source, Offset: next})
	case p.Source == SourceFailure && r.LogSize > 0:
		shown += moreLine(Cursor{Source: SourceLog})
	}
	return clipReply(head+shown, MaxFailureReply)
}

// spawnLines names where a spawn run's work is.
func spawnLines(i SpawnInfo) string {
	s := ""
	if i.Step != StepUnclaimed {
		s += "\nstep: " + clip(string(i.Step), 16)
	}
	for _, v := range []struct{ label, value string }{{"host", i.Machine}, {"pane", i.PaneID}, {"tab", i.PanelID}} {
		if v.value != "" {
			s += "\n" + v.label + ": " + clip(v.value, 48)
		}
	}
	return s
}

func moreLine(c Cursor) string { return "\nmore: cursor " + c.String() }

// clipReply is the final guard. Well-formed responses already fit.
func clipReply(s string, max int) string {
	return prefix(clean(s), max-toolResultOverhead)
}

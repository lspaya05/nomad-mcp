package contract

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"unicode/utf8"
)

// toolResultSize measures the whole serialized MCP tool result.
func toolResultSize(t *testing.T, text string) int {
	t.Helper()
	type item struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	b, err := json.Marshal(struct {
		Content []item `json:"content"`
		IsError bool   `json:"isError"`
	}{[]item{{"text", text}}, true})
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}

// hostile strings are expensive to escape, multi-byte or not valid UTF-8.
var hostile = map[string]string{
	"ascii":    "a",
	"html":     "<&>",
	"quotes":   "\"\\\n\t",
	"control":  "\x1b\x00\r",
	"emoji":    "😀é",
	"invalid":  "\xff\xe2\x82",
	"line sep": "\u2028",
}

func TestRepliesStayWithinBudget(t *testing.T) {
	t.Parallel()
	counts := Counts{math.MaxInt, math.MaxInt, math.MaxInt}
	for name, unit := range hostile {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := strings.Repeat(unit, 5000)
			check := func(what, text string, max int) {
				t.Helper()
				if n := toolResultSize(t, text); n > max {
					t.Errorf("%s: %d bytes, limit %d", what, n, max)
				}
				if !utf8.ValidString(text) {
					t.Errorf("%s: not valid UTF-8", what)
				}
			}
			check("run", RenderRun(RunResponse{testRunID, StateDispatching, true, math.MaxInt, ptr(math.MaxInt)}), MaxAckReply)
			check("cancel", RenderCancel(CancelResponse{testRunID, StateCanceling}), MaxAckReply)
			check("status", RenderStatus(StatusResponse{testRunID, StateQueued, s, math.MaxInt64, nil}), MaxStatusReply)
			check("error", RenderError(NewError(CodeSnapshotMismatch, s)), MaxStatusReply)
			for _, st := range allStates {
				max := MaxFailureReply
				if st == StatePassed || st == StateCanceled || !st.Terminal() {
					max = MaxStatusReply
				}
				failed := ""
				if st == StateFailed {
					failed = s
				}
				text := RenderResult(ResultResponse{
					RunID: testRunID, State: st, Reason: s, Counts: counts, FailedTest: failed,
					LogSize: MaxLogBytes, JUnitSize: MaxJUnitBytes,
				})
				check(string(st), text, max)
				if st.Terminal() && (!strings.Contains(text, "\njunit: cursor junit:0") || !strings.HasSuffix(text, "\nmore: cursor log:0")) {
					t.Errorf("%s: a cursor is missing from %q", st, text)
				}
			}
			for _, src := range []Source{SourceFailure, SourceLog, SourceJUnit} {
				text := RenderResult(ResultResponse{
					RunID: testRunID, State: StateFailed, Reason: s, Counts: counts, FailedTest: s,
					LogSize: MaxLogBytes, JUnitSize: MaxJUnitBytes, Page: &Page{Source: src, Size: MaxLogBytes, Text: s},
				})
				check("page "+string(src), text, MaxFailureReply)
				if !strings.Contains(text, "\nmore: cursor "+string(src)+":") {
					t.Errorf("cut %s page has no cursor", src)
				}
			}
		})
	}
}

func TestRenderText(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ got, want string }{
		"run": {RenderRun(RunResponse{RunID: testRunID, State: StatePending, Existing: true, Excluded: 2}),
			"run " + testRunID + " pending (existing)\nsnapshot left out 2 files"},
		"status": {RenderStatus(StatusResponse{testRunID, StateQueued, "no node has\n16 GB", 61000, nil}),
			"run " + testRunID + " queued 1m1s\nreason: no node has 16 GB"},
		"unfinished": {RenderResult(ResultResponse{RunID: testRunID, State: StateRunning}),
			"run " + testRunID + " running, not finished"},
		"passed": {RenderResult(ResultResponse{RunID: testRunID, State: StatePassed, Counts: Counts{Passed: 3}, LogSize: 9}),
			"run " + testRunID + " passed\ntests: 3 passed, 0 failed, 0 skipped\nmore: cursor log:0"},
		"failed": {RenderResult(ResultResponse{RunID: testRunID, State: StateFailed, Counts: Counts{Failed: 1},
			FailedTest: "TestX", Page: &Page{SourceFailure, 0, 4, "boom"}}),
			"run " + testRunID + " failed\ntests: 0 passed, 1 failed, 0 skipped\nfirst failure: TestX\nboom"},
		"passed with junit": {RenderResult(ResultResponse{RunID: testRunID, State: StatePassed, LogSize: 9, JUnitSize: 5}),
			"run " + testRunID + " passed\ntests: 0 passed, 0 failed, 0 skipped\njunit: cursor junit:0\nmore: cursor log:0"},
		"last junit page": {RenderResult(ResultResponse{RunID: testRunID, State: StatePassed, LogSize: 9, JUnitSize: 5,
			Page: &Page{SourceJUnit, 0, 5, "<a/>\n"}}),
			"run " + testRunID + " passed\njunit from byte 0 of 5\n<a/>\n"},
		"last log page": {RenderResult(ResultResponse{RunID: testRunID, State: StateFailed, FailedTest: "TestX",
			LogSize: 9, Page: &Page{SourceLog, 5, 9, "tail"}}),
			"run " + testRunID + " failed\nlog from byte 5 of 9\ntail"},
		"internal error is withheld": {RenderError(errors.New("secret path")), "INTERNAL: internal error"},
	} {
		if c.got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", name, c.got, c.want)
		}
	}
}

// Following cursors must return every byte of the source exactly once.
func TestCursorsCoverTheSource(t *testing.T) {
	t.Parallel()
	for name, unit := range hostile {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw := strings.Repeat(unit+"x", 4000)
			c := Cursor{Source: SourceLog}
			var got strings.Builder
			for pages := 0; ; pages++ {
				if pages > len(raw) {
					t.Fatal("cursors do not make progress")
				}
				end := min(c.Offset+MaxPageBytes, len(raw))
				page := NewPage(c, len(raw), []byte(raw[c.Offset:end]))
				text := RenderResult(ResultResponse{RunID: testRunID, State: StateFailed, LogSize: len(raw), Page: &page})
				body := text
				for range 2 {
					_, body, _ = strings.Cut(body, "\n")
				}
				if c.Offset == 0 && !strings.HasPrefix(text, "run "+testRunID+" failed\nlog from byte 0 of ") {
					t.Fatalf("unexpected header in %q", text[:80])
				}
				body, next, more := strings.Cut(body, "\nmore: cursor ")
				got.WriteString(body)
				if !more {
					break
				}
				var err error
				if c, err = ParseCursor(next); err != nil {
					t.Fatal(err)
				}
			}
			if got.String() != clean(raw) {
				t.Fatalf("reassembled %d bytes, want %d", got.Len(), len(raw))
			}
		})
	}
}

func TestOneLine(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   string
		max  int
		want string
	}{
		{"a\r\n b\tc", 99, "a b c"}, {"aé", 2, "a"}, {"aé", 3, "aé"}, {"abc", 0, ""}, {"\x1b[1m", 9, "?[1m"},
	} {
		if got := OneLine(c.in, c.max); got != c.want {
			t.Errorf("OneLine(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
}

func ptr[T any](v T) *T { return &v }

func TestRenderRunCertificates(t *testing.T) {
	t.Parallel()
	for days, want := range map[int]string{7: "expire in 7 days", 0: "has expired"} {
		if got := RenderRun(RunResponse{RunID: testRunID, State: StatePending, CertDays: &days}); !strings.Contains(got, want) {
			t.Errorf("%d: %q", days, got)
		}
	}
}

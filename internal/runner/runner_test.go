package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
)

const (
	testRunID = "r-0123456789abcdef0123456789abcdef"
	testToken = "secret-identity-token"
)

type entry struct {
	name string
	body string
	kind byte // 0 is a regular file
}

func archive(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if e.kind != 0 {
			h.Typeflag, h.Size, h.Linkname = e.kind, 0, e.body
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.kind == 0 {
			if _, err := io.WriteString(tw, e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// hub is the runner's side of the hub, on loopback.
type hub struct {
	*httptest.Server
	snapshot []byte

	mu       sync.Mutex
	requests []string
	bodies   map[string][]byte
	status   map[string][]int // statuses to answer before succeeding, by key

	started chan struct{} // the fake go runs
	held    chan struct{} // its child process connected
	gone    chan struct{} // and was killed
}

func newHub(t *testing.T, snapshot []byte) *hub {
	h := &hub{
		snapshot: snapshot, bodies: map[string][]byte{}, status: map[string][]int{},
		started: make(chan struct{}, 1), held: make(chan struct{}, 1), gone: make(chan struct{}, 1),
	}
	h.Server = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.Close)
	return h
}

func (h *hub) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/started":
		h.started <- struct{}{}
		return
	case "/hold":
		h.held <- struct{}{}
		<-r.Context().Done()
		h.gone <- struct{}{}
		return
	}
	body, _ := io.ReadAll(r.Body)
	key := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:] // the digest, log, junit or result
	if r.Method == http.MethodGet {
		key = "snapshot"
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, key)
	if r.Header.Get("Authorization") != "Bearer "+testToken || !strings.HasPrefix(r.URL.Path, "/v1/runner/runs/"+testRunID+"/") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if s := h.status[key]; len(s) > 0 {
		h.status[key] = s[1:]
		w.WriteHeader(s[0])
		if s[0] == http.StatusConflict {
			_ = json.NewEncoder(w).Encode(contract.ErrorResponse{Error: *contract.NewError(contract.CodeRunFinished, "done")})
		}
		return
	}
	if key == "snapshot" {
		_, _ = w.Write(h.snapshot)
		return
	}
	h.bodies[key] = body
	w.WriteHeader(http.StatusNoContent)
}

func (h *hub) seen() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.requests)
}

func (h *hub) result(t *testing.T) contract.RunnerResult {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	var r contract.RunnerResult
	if err := json.Unmarshal(h.bodies["result"], &r); err != nil {
		t.Fatalf("no result: %v; requests %v", err, h.requests)
	}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	return r
}

var goodSnapshot = []entry{{name: "go.mod", body: "module x\n"}, {name: "a/a.go", body: "package a\n"}}

func config(t *testing.T, h *hub, scenario string) Config {
	t.Helper()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		HubURL: h.URL, RunID: testRunID, Digest: digestOf(h.snapshot), TokenFile: token,
		Timeout: time.Hour, Go: self, TempDir: t.TempDir(), Clock: fakes.NewClock(),
		Env: append(os.Environ(), fakeGoEnv+"="+scenario, fakePingEnv+"="+h.URL, "KEPT=yes",
			"NOMAD_TOKEN_hub="+testToken, "NOMAD_SECRETS_DIR=/secrets"),
	}
}

func TestVerdicts(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		outcome contract.Outcome
		counts  contract.Counts
		test    string // of the first failure
		message string // in the first failure or the reason
		log     string
	}{
		"pass":        {outcome: "passed", counts: contract.Counts{Passed: 2, Skipped: 1}, log: "go: downloading"},
		"fail":        {outcome: "failed", counts: contract.Counts{Passed: 1, Failed: 2}, test: "x/a.TestSub/child", message: "boom <&>", log: "boom <&>"},
		"build":       {outcome: "failed", counts: contract.Counts{Passed: 1}, test: "x/broken", message: "undefined: y", log: "undefined: y"},
		"exit":        {outcome: "failed", counts: contract.Counts{Failed: 1}, test: "x/a.TestExit", message: "exit status 3"},
		"setup":       {outcome: "failed", test: "x/a", message: "setup failed"},
		"oom":         {outcome: "infra_error", counts: contract.Counts{Failed: 1}, message: "out of memory", log: "signal: killed"},
		"tool":        {outcome: "infra_error", message: "exited 1 without a test result: go: go.mod requires go >= 9.9"},
		"environment": {outcome: "passed", counts: contract.Counts{Passed: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHub(t, archive(t, goodSnapshot...))
			if err := Run(t.Context(), config(t, h, name)); err != nil {
				t.Fatal(err)
			}
			got := h.result(t)
			if got.Outcome != c.outcome || got.Counts != c.counts {
				t.Errorf("got %s %+v %q; want %s %+v", got.Outcome, got.Counts, got.Reason, c.outcome, c.counts)
			}
			text := got.Reason
			if f := got.FirstFailure; f != nil {
				if f.Test != c.test {
					t.Errorf("first failure is %q, want %q", f.Test, c.test)
				}
				text = f.Message
			} else if c.test != "" {
				t.Error("no first failure")
			}
			if !strings.Contains(text, c.message) {
				t.Errorf("%q does not mention %q", text, c.message)
			}
			if !strings.Contains(string(h.bodies["log"]), c.log) {
				t.Errorf("log %q does not contain %q", h.bodies["log"], c.log)
			}
			// The result finishes the run, so it must be last.
			want := []string{"snapshot", "log", "junit", "result"}
			if len(h.bodies["log"]) == 0 {
				want = []string{"snapshot", "junit", "result"}
			}
			if !slices.Equal(h.seen(), want) {
				t.Errorf("requests %v, want %v", h.seen(), want)
			}
		})
	}
}

func TestSnapshotProblemsAreInfraErrors(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(*hub, *Config)
		reason string
	}{
		"wrong digest": {func(h *hub, c *Config) { c.Digest = strings.Repeat("0", 64) }, "does not match its digest"},
		"not found":    {func(h *hub, c *Config) { h.status["snapshot"] = []int{404} }, "download snapshot"},
		"go missing":   {func(h *hub, c *Config) { c.Go = filepath.Join(c.TempDir, "no-go") }, "go did not start"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHub(t, archive(t, goodSnapshot...))
			cfg := config(t, h, "pass")
			c.change(h, &cfg)
			if err := Run(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			got := h.result(t)
			if got.Outcome != contract.OutcomeInfraError || !strings.Contains(got.Reason, c.reason) {
				t.Errorf("got %s %q", got.Outcome, got.Reason)
			}
			select {
			case <-h.started:
				t.Error("tests ran")
			default:
			}
		})
	}
}

// awaitKilled fails if the fake go's child process outlives the run. Only unix
// has process groups; the runner runs on Linux.
func awaitKilled(t *testing.T, h *hub) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	select {
	case <-h.gone:
	case <-t.Context().Done():
	case <-time.After(30 * time.Second): // only a failing run waits for this
		t.Error("the child process was left running")
	}
}

func TestTimeout(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("killing a process tree needs process groups")
	}
	h := newHub(t, archive(t, goodSnapshot...))
	cfg := config(t, h, "hang")
	done := make(chan error, 1)
	go func() { done <- Run(t.Context(), cfg) }()
	<-h.held
	cfg.Clock.(*fakes.Clock).Advance(cfg.Timeout)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got := h.result(t)
	if got.Outcome != contract.OutcomeInfraError || got.Reason != "tests did not finish within 1h0m0s" {
		t.Errorf("got %s %q", got.Outcome, got.Reason)
	}
	if !strings.Contains(string(h.bodies["log"]), "TestHang") {
		t.Errorf("log: %q", h.bodies["log"])
	}
	awaitKilled(t, h)
}

func TestStopSignalUploadsNothing(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("killing a process tree needs process groups")
	}
	h := newHub(t, archive(t, goodSnapshot...))
	cfg := config(t, h, "hang")
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	<-h.held
	stop()
	if err := <-done; err == nil {
		t.Error("a stopped run reported success")
	}
	if got := h.seen(); !slices.Equal(got, []string{"snapshot"}) {
		t.Errorf("requests %v", got)
	}
	awaitKilled(t, h)
}

func TestUploadRetries(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		status  map[string][]int
		retries int // waits the clock must serve
		want    []string
		ok      bool
	}{
		"server errors are retried": {
			map[string][]int{"result": {500, 503}}, 2,
			[]string{"snapshot", "log", "junit", "result", "result", "result"}, true},
		"retries are bounded": {
			map[string][]int{"result": {500, 500, 500, 500, 500}}, 3,
			[]string{"snapshot", "log", "junit", "result", "result", "result", "result"}, false},
		"a lost log does not withhold the verdict": {
			map[string][]int{"log": {413}}, 0,
			[]string{"snapshot", "log", "junit", "result"}, true},
		"a finished run gets nothing more": {
			map[string][]int{"log": {409}}, 0,
			[]string{"snapshot", "log"}, false},
		"a download is retried": {
			map[string][]int{"snapshot": {502}}, 1,
			[]string{"snapshot", "snapshot", "log", "junit", "result"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHub(t, archive(t, goodSnapshot...))
			h.status = c.status
			cfg := config(t, h, "pass")
			clock := cfg.Clock.(*fakes.Clock)
			done := make(chan error, 1)
			go func() { done <- Run(t.Context(), cfg) }()
			for i := range c.retries {
				// The test timeout stays pending once tests ran, beside the retry.
				waiters := 2
				if name == "a download is retried" {
					waiters = 1
				}
				if err := clock.AwaitWaiters(t.Context(), waiters); err != nil {
					t.Fatal(err)
				}
				clock.Advance(time.Second << i)
			}
			if err := <-done; (err == nil) != c.ok {
				t.Errorf("Run: %v", err)
			}
			if !slices.Equal(h.seen(), c.want) {
				t.Errorf("requests %v, want %v", h.seen(), c.want)
			}
		})
	}
}

func TestConfig(t *testing.T) {
	t.Parallel()
	good := Config{HubURL: "https://hub.example", RunID: testRunID, Digest: strings.Repeat("a", 64),
		TokenFile: "t", Timeout: time.Minute, Go: "go", Clock: fakes.NewClock()}
	for url, ok := range map[string]bool{
		"https://hub.example:8444": true, "http://127.0.0.1:1": true, "http://[::1]:1": true,
		"http://hub.example": false, "http://localhost:1": false, "ftp://127.0.0.1": false, "": false,
	} {
		c := good
		c.HubURL = url
		if err := c.validate(); (err == nil) != ok {
			t.Errorf("%q: %v", url, err)
		}
	}
}

func TestUnpack(t *testing.T) {
	t.Parallel()
	small := limits{files: 3, unpacked: 100}
	f := func(name string) entry { return entry{name: name, body: "x"} }
	var bomb bytes.Buffer // one small file behind a huge header
	gz := gzip.NewWriter(&bomb)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "a", Typeflag: tar.TypeReg,
		PAXRecords: map[string]string{"comment": strings.Repeat("x", 100<<10)}})
	_ = tw.Close()
	_ = gz.Close()
	for name, c := range map[string]struct {
		data []byte
		ok   bool
	}{
		"nested files":     {archive(t, f("a"), f("d/e/f")), true},
		"dot dot":          {archive(t, f("../escape")), false},
		"inner dot dot":    {archive(t, f("d/../../escape")), false},
		"absolute":         {archive(t, f("/escape")), false},
		"backslash":        {archive(t, f(`..\escape`)), false},
		"drive":            {archive(t, f("C:/escape")), false},
		"git directory":    {archive(t, f(".git/config")), false},
		"symlink":          {archive(t, entry{name: "l", body: "..", kind: tar.TypeSymlink}), false},
		"hard link":        {archive(t, f("a"), entry{name: "l", body: "a", kind: tar.TypeLink}), false},
		"directory entry":  {archive(t, entry{name: "d", kind: tar.TypeDir}), false},
		"device":           {archive(t, entry{name: "d", kind: tar.TypeChar}), false},
		"duplicate":        {archive(t, f("a"), f("a")), false},
		"file as a parent": {archive(t, f("a"), f("a/b")), false},
		"too many files":   {archive(t, f("a"), f("b"), f("c"), f("d")), false},
		"file too large":   {archive(t, entry{name: "a", body: strings.Repeat("x", 101)}), false},
		"total too large": {archive(t, entry{name: "a", body: strings.Repeat("x", 60)},
			entry{name: "b", body: strings.Repeat("x", 60)}), false},
		"header bomb": {bomb.Bytes(), false},
		"not gzip":    {[]byte("plain"), false},
		"truncated":   {archive(t, f("a"))[:20], false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			dir := filepath.Join(parent, "root")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			err := unpack(bytes.NewReader(c.data), dir, small)
			if (err == nil) != c.ok {
				t.Fatalf("unpack: %v", err)
			}
			if outside, _ := os.ReadDir(parent); len(outside) != 1 {
				t.Errorf("wrote outside the root: %v", outside)
			}
			if c.ok {
				if b, err := os.ReadFile(filepath.Join(dir, "d", "e", "f")); err != nil || string(b) != "x" {
					t.Errorf("content: %q, %v", b, err)
				}
			}
		})
	}
}

func TestBoundedOutput(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ writes, size int }{
		"fits": {1, 40}, "one large write": {1, 1000}, "many small writes": {500, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const max = 100
			b := newBounded(max)
			_, _ = b.Write([]byte("START"))
			for range c.writes {
				_, _ = b.Write(bytes.Repeat([]byte("."), c.size))
			}
			_, _ = b.Write([]byte("END"))
			got := string(b.Bytes())
			if len(got) > max || !strings.HasPrefix(got, "START") || !strings.HasSuffix(got, "END") {
				t.Errorf("%d bytes: %q", len(got), got)
			}
			if cut := c.writes*c.size > max; cut != strings.Contains(got, "output cut") {
				t.Errorf("cut marker: %q", got)
			}
		})
	}
}

func TestLongLinesArePassedInPieces(t *testing.T) {
	t.Parallel()
	var got []int
	l := &lines{emit: func(b []byte) { got = append(got, len(b)) }}
	_, _ = l.Write(bytes.Repeat([]byte("x"), maxLine+5))
	_, _ = l.Write([]byte("\ny"))
	l.flush()
	if !slices.Equal(got, []int{maxLine, 6, 1}) {
		t.Errorf("lines %v", got)
	}
}

func TestJUnit(t *testing.T) {
	t.Parallel()
	r := newReport()
	long := strings.Repeat("<\x00é", 3000)
	for i := range 200 {
		name := "TestPass" + strings.Repeat("x", i%7)
		r.add(event{Action: "pass", Package: "x/a", Test: name})
	}
	r.add(event{Action: "output", Package: "x/a", Test: "TestBad", Output: long})
	r.add(event{Action: "fail", Package: "x/a", Test: "TestBad"})
	for _, max := range []int{contract.MaxJUnitBytes, 40 << 10, 1000} {
		out := r.junit(max)
		var doc struct {
			Suites []struct {
				Tests int `xml:"tests,attr"`
				Cases []struct {
					Name    string  `xml:"name,attr"`
					Failure *string `xml:"failure"`
				} `xml:"testcase"`
			} `xml:"testsuite"`
		}
		if err := xml.Unmarshal(out, &doc); err != nil || len(out) > max {
			t.Fatalf("max %d: %d bytes, %v", max, len(out), err)
		}
		if len(doc.Suites) != 1 || doc.Suites[0].Tests != 201 {
			t.Fatalf("max %d: suites %+v", max, doc.Suites)
		}
		// A failure is kept before passes are.
		if max > 1000 && (len(doc.Suites[0].Cases) == 0 || doc.Suites[0].Cases[0].Failure == nil) {
			t.Errorf("max %d: the failure is missing", max)
		}
		if max == contract.MaxJUnitBytes && len(doc.Suites[0].Cases) != 201 {
			t.Errorf("cases: %d", len(doc.Suites[0].Cases))
		}
	}
}

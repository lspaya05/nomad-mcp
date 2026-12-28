package runner

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// event is one line of go test -json.
type event struct {
	Action      string
	Package     string
	ImportPath  string // set on build events instead of Package
	Test        string
	Output      string
	Elapsed     float64
	FailedBuild string
}

// maxCaseOutput bounds the output kept for one test, package or build.
const maxCaseOutput = contract.MaxFailureBytes

type testKey struct{ pkg, test string }

type testCase struct {
	testKey
	action  string // pass, fail or skip
	elapsed float64
	output  string // empty for a pass
}

// report builds the verdict from the events. One goroutine feeds it.
type report struct {
	open      map[testKey]*bounded // output of unfinished tests, packages and builds
	running   map[string][]string  // unfinished tests of each package
	cases     []testCase
	counts    contract.Counts
	first     *contract.Failure
	failures  int // failed tests, packages and builds
	builds    map[string]string
	oomKilled bool
	// testFailed says that a test reported its own failure.
	testFailed bool
}

func newReport() *report {
	return &report{open: map[testKey]*bounded{}, running: map[string][]string{}, builds: map[string]string{}}
}

// line consumes one line of stdout and returns the text it adds to the log.
func (r *report) line(b []byte) []byte {
	var e event
	if len(b) == 0 || b[0] != '{' || json.Unmarshal(b, &e) != nil || e.Action == "" {
		return b
	}
	r.add(e)
	return []byte(e.Output)
}

func (r *report) output(k testKey, s string) {
	b := r.open[k]
	if b == nil {
		b = newBounded(maxCaseOutput)
		r.open[k] = b
	}
	b.Write([]byte(s))
}

func (r *report) take(k testKey) string {
	b := r.open[k]
	delete(r.open, k)
	if b == nil {
		return ""
	}
	return string(b.Bytes())
}

func (r *report) fail(test, message string) {
	r.failures++
	if r.first == nil {
		r.first = &contract.Failure{
			Test:    contract.OneLine(test, contract.MaxTestNameBytes),
			Message: truncate(message, contract.MaxFailureBytes),
		}
	}
}

func (r *report) add(e event) {
	// The kernel's memory killer shows up in the compiler's output, or as this
	// whole line for a test binary. A test that only mentions it does not count.
	const killed = "signal: killed"
	if e.Output == killed+"\n" || (e.Action == "build-output" && strings.Contains(e.Output, killed)) {
		r.oomKilled = true
	}
	k := testKey{e.Package, e.Test}
	switch e.Action {
	case "build-output":
		r.output(testKey{pkg: e.ImportPath}, e.Output)
	case "build-fail":
		r.builds[e.ImportPath] = r.take(testKey{pkg: e.ImportPath})
		pkg, _, _ := strings.Cut(e.ImportPath, " ")
		r.fail(pkg, r.builds[e.ImportPath])
	case "run":
		r.running[e.Package] = append(r.running[e.Package], e.Test)
	case "output":
		r.output(k, e.Output)
	case "pass", "skip", "fail":
		if e.Test != "" {
			r.testFailed = r.testFailed || e.Action == "fail"
			r.finishTest(k, e.Action, e.Elapsed)
		} else {
			r.finishPackage(e)
		}
	}
}

func (r *report) finishTest(k testKey, action string, elapsed float64) {
	if i := slices.Index(r.running[k.pkg], k.test); i >= 0 {
		r.running[k.pkg] = slices.Delete(r.running[k.pkg], i, i+1)
	}
	c := testCase{testKey: k, action: action, elapsed: elapsed}
	out := r.take(k)
	switch action {
	case "pass":
		r.counts.Passed++
	case "skip":
		r.counts.Skipped++
		c.output = out
	case "fail":
		r.counts.Failed++
		c.output = out
		r.fail(k.pkg+"."+k.test, out)
	}
	r.cases = append(r.cases, c)
}

// finishPackage records a package that failed without a failed test: a panic,
// an exit, a setup failure. A build failure was recorded already.
func (r *report) finishPackage(e event) {
	unfinished := r.running[e.Package]
	delete(r.running, e.Package)
	out := r.take(testKey{pkg: e.Package})
	if e.Action != "fail" {
		return
	}
	if e.FailedBuild != "" {
		r.cases = append(r.cases, testCase{testKey: testKey{pkg: e.Package}, action: "fail", output: r.builds[e.FailedBuild]})
		return
	}
	// A panic stops the binary, so its test never reports a result.
	for _, t := range unfinished {
		r.output(testKey{e.Package, t}, out)
		r.finishTest(testKey{e.Package, t}, "fail", 0)
	}
	failedTest := slices.ContainsFunc(r.cases, func(c testCase) bool { return c.pkg == e.Package && c.action == "fail" })
	if !failedTest {
		r.cases = append(r.cases, testCase{testKey: testKey{pkg: e.Package}, action: "fail", output: out})
		r.fail(e.Package, out)
	}
}

// truncate makes s valid UTF-8 of at most max bytes.
func truncate(s string, max int) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

type junitMessage struct {
	Text string `xml:",chardata"`
}

type junitCase struct {
	XMLName   xml.Name      `xml:"testcase"`
	Classname string        `xml:"classname,attr"`
	Name      string        `xml:"name,attr"`
	Time      float64       `xml:"time,attr"`
	Failure   *junitMessage `xml:"failure,omitempty"`
	Skipped   *junitMessage `xml:"skipped,omitempty"`
}

// junit renders the cases within max bytes. Failures and skips go in first, so
// that only passes are lost when the report does not fit.
func (r *report) junit(max int) []byte {
	const head, tail = xml.Header + "<testsuites>\n", "</testsuites>\n"
	const perSuite = 256
	suites := map[string]*bytes.Buffer{}
	totals := map[string][3]int{} // tests, failures, skipped
	var names []string
	for _, c := range r.cases {
		t, ok := totals[c.pkg]
		if !ok {
			names = append(names, c.pkg)
		}
		t[0]++
		switch c.action {
		case "fail":
			t[1]++
		case "skip":
			t[2]++
		}
		totals[c.pkg] = t
	}
	size := len(head) + len(tail) + len(names)*perSuite
	for _, passes := range []bool{false, true} {
		for _, c := range r.cases {
			if (c.action == "pass") != passes {
				continue
			}
			j := junitCase{Classname: c.pkg, Name: c.test, Time: c.elapsed}
			if j.Name == "" {
				j.Name = "package"
			}
			switch c.action {
			case "fail":
				j.Failure = &junitMessage{truncate(c.output, maxCaseOutput)}
			case "skip":
				j.Skipped = &junitMessage{truncate(c.output, 1<<10)}
			}
			b, err := xml.Marshal(j)
			if err != nil || size+len(b)+len(c.pkg)+1 > max {
				continue
			}
			size += len(b) + 1
			if suites[c.pkg] == nil {
				suites[c.pkg] = &bytes.Buffer{}
			}
			suites[c.pkg].Write(append(b, '\n'))
		}
	}

	out := bytes.NewBufferString(head)
	for _, name := range names {
		t := totals[name]
		s := struct {
			XMLName  xml.Name `xml:"testsuite"`
			Name     string   `xml:"name,attr"`
			Tests    int      `xml:"tests,attr"`
			Failures int      `xml:"failures,attr"`
			Skipped  int      `xml:"skipped,attr"`
			Cases    []byte   `xml:",innerxml"`
		}{Name: name, Tests: t[0], Failures: t[1], Skipped: t[2]}
		if b := suites[name]; b != nil {
			s.Cases = append([]byte("\n"), b.Bytes()...)
		}
		if b, err := xml.Marshal(s); err == nil && out.Len()+len(b)+len(tail) < max {
			out.Write(append(b, '\n'))
		}
	}
	out.WriteString(tail)
	return out.Bytes()
}

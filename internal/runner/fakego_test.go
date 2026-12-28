package runner

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// The test binary stands in for the go command when fakeGoEnv is set.
const (
	fakeGoEnv   = "FAKE_GO"      // the scenario
	fakePingEnv = "FAKE_GO_PING" // URL of the test's server
)

func TestMain(m *testing.M) {
	if scenario := os.Getenv(fakeGoEnv); scenario != "" {
		os.Exit(fakeGo(scenario))
	}
	os.Exit(m.Run())
}

// ev prints one go test -json line, as recorded from go 1.26.
func ev(action, pkg, test, output string) {
	e := map[string]any{"Action": action, "Package": pkg}
	if test != "" {
		e["Test"] = test
	}
	if output != "" {
		e["Output"] = output
	}
	b, _ := json.Marshal(e)
	fmt.Println(string(b))
}

func passTest(pkg, name string) {
	ev("run", pkg, name, "")
	ev("output", pkg, name, "=== RUN   "+name+"\n")
	ev("pass", pkg, name, "")
}

func fakeGo(scenario string) int {
	if want := []string{"test", "-json", "-timeout=0", "./..."}; !slices.Equal(os.Args[1:], want) && scenario != "grandchild" {
		fmt.Fprintln(os.Stderr, "unexpected arguments", os.Args[1:])
		return 90
	}
	ping := func(path string) {
		if res, err := http.Get(os.Getenv(fakePingEnv) + path); err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	}
	if scenario == "grandchild" {
		ping("/hold") // returns only if the process is left alive
		return 0
	}
	if b, err := os.ReadFile("go.mod"); err != nil || !strings.HasPrefix(string(b), "module x") {
		fmt.Fprintln(os.Stderr, "not run in the unpacked snapshot")
		return 91
	}
	ping("/started")

	switch scenario {
	case "pass":
		fmt.Fprintln(os.Stderr, "go: downloading example.com/dep v1.0.0")
		passTest("x/a", "TestOne")
		passTest("x/a", "TestTwo")
		ev("run", "x/a", "TestLater", "")
		ev("output", "x/a", "TestLater", "    a_test.go:4: later\n")
		ev("skip", "x/a", "TestLater", "")
		ev("output", "x/a", "", "ok  \tx/a\t0.1s\n")
		ev("pass", "x/a", "", "")
		return 0
	case "fail":
		passTest("x/a", "TestOne")
		ev("run", "x/a", "TestSub", "")
		ev("run", "x/a", "TestSub/child", "")
		ev("output", "x/a", "TestSub/child", "    a_test.go:5: boom <&>\n")
		ev("output", "x/a", "TestSub/child", "--- FAIL: TestSub/child (0.00s)\n")
		ev("fail", "x/a", "TestSub/child", "")
		ev("output", "x/a", "TestSub", "--- FAIL: TestSub (0.00s)\n")
		ev("fail", "x/a", "TestSub", "")
		ev("fail", "x/a", "", "")
		return 1
	case "build":
		fmt.Println(`{"ImportPath":"x/broken [x/broken.test]","Action":"build-output","Output":"broken/a_test.go:3:27: undefined: y\n"}`)
		fmt.Println(`{"ImportPath":"x/broken [x/broken.test]","Action":"build-fail"}`)
		ev("output", "x/broken", "", "FAIL\tx/broken [build failed]\n")
		fmt.Println(`{"Action":"fail","Package":"x/broken","FailedBuild":"x/broken [x/broken.test]"}`)
		passTest("x/a", "TestOne")
		ev("pass", "x/a", "", "")
		return 1
	case "exit": // a test calls os.Exit, so it never reports
		ev("run", "x/a", "TestExit", "")
		ev("output", "x/a", "TestExit", "=== RUN   TestExit\n")
		ev("output", "x/a", "", "exit status 3\n")
		ev("fail", "x/a", "", "")
		return 1
	case "setup":
		ev("output", "x/a", "", "FAIL\tx/a [setup failed]\n")
		ev("fail", "x/a", "", "")
		return 1
	case "oom":
		ev("run", "x/a", "TestBig", "")
		ev("output", "x/a", "", "signal: killed\n")
		ev("fail", "x/a", "", "")
		return 1
	case "compiler oom":
		fmt.Println(`{"ImportPath":"x/big","Action":"build-output","Output":"compile: signal: killed\n"}`)
		fmt.Println(`{"ImportPath":"x/big","Action":"build-fail"}`)
		ev("fail", "x/big", "", "")
		return 1
	case "killed mentioned": // a test talks about it, another package is broken
		ev("run", "x/a", "TestProc", "")
		ev("output", "x/a", "TestProc", "    a_test.go:9: helper: signal: killed\n")
		ev("pass", "x/a", "TestProc", "")
		ev("pass", "x/a", "", "")
		fmt.Println(`{"ImportPath":"x/broken","Action":"build-output","Output":"broken/a.go:3: undefined: y\n"}`)
		fmt.Println(`{"ImportPath":"x/broken","Action":"build-fail"}`)
		fmt.Println(`{"Action":"fail","Package":"x/broken","FailedBuild":"x/broken"}`)
		return 1
	case "tool":
		fmt.Fprintln(os.Stderr, "go: downloading example.com/dep v1.0.0")
		fmt.Fprintln(os.Stderr, "go: go.mod requires go >= 9.9")
		return 1
	case "environment":
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "NOMAD_") || strings.Contains(kv, testToken) {
				fmt.Fprintln(os.Stderr, "leaked", kv)
				return 92
			}
		}
		if os.Getenv("KEPT") != "yes" {
			return 93
		}
		passTest("x/a", "TestEnv")
		ev("pass", "x/a", "", "")
		return 0
	case "hang":
		ev("run", "x/a", "TestHang", "")
		ev("output", "x/a", "TestHang", "=== RUN   TestHang\n")
		// A test binary that go started, holding the same pipes.
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), fakeGoEnv+"=grandchild")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			return 94
		}
		_ = child.Wait()
		return 95
	}
	return 99
}

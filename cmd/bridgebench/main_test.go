package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// The test binary stands in for a bridge when fakeEnv is set.
const fakeEnv = "BRIDGEBENCH_FAKE"

func TestMain(m *testing.M) {
	switch os.Getenv(fakeEnv) {
	case "":
		os.Exit(m.Run())
	case "broken":
		fmt.Fprintln(os.Stderr, "no credential")
		os.Exit(1)
	}
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err == nil {
		fmt.Println(`{"jsonrpc":"2.0","id":1,"result":{}}`)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func fake(t *testing.T, mode string) func() *exec.Cmd {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return func() *exec.Cmd {
		cmd := exec.Command(self)
		cmd.Env = append(os.Environ(), fakeEnv+"="+mode)
		return cmd
	}
}

func TestMeasure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("no process counters")
	}
	r, err := measure(fake(t, "ok"), 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.n != 2 || r.startMax < r.startMedian || r.startMedian <= 0 || r.memory < 1<<20 || r.cpu < 0 {
		t.Errorf("%+v", r)
	}
}

func TestMeasureReportsAFailedStart(t *testing.T) {
	t.Parallel()
	_, err := measure(fake(t, "broken"), 1, 0)
	if err == nil || !strings.Contains(err.Error(), "no credential") {
		t.Errorf("err = %v", err)
	}
}

func TestBadArguments(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"-bridge", "x", "-n", "0"}, {"-bridge", "x", "-n", "one"}, {"-bridge", "x", "extra"}} {
		if err := run(args, io.Discard); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
}

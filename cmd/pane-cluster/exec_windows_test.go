package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// A client stops a server by killing the process it started, which is the
// launcher. The program behind it must end too, although its stdin stays open.
func TestKillingTheLauncherKillsTheProgram(t *testing.T) {
	t.Parallel()
	root := layout(t, "v1.0.0")
	cmd := exec.CommandContext(t.Context(), filepath.Join(root, "bin", "pane-cluster.exe"), "wait")
	cmd.Env = append(os.Environ(), asProgram+"=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	// Opened while it runs, so the handle cannot mean a later process.
	child, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(child)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// The limit only turns a failure into a report.
	event, err := windows.WaitForSingleObject(child, uint32((20 * time.Second).Milliseconds()))
	if err != nil || event != windows.WAIT_OBJECT_0 {
		_ = windows.TerminateProcess(child, 1)
		t.Errorf("the program outlived its launcher: %v %v", event, err)
	}
	_ = cmd.Wait()
}

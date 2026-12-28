//go:build !windows

package main

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

const asBridge = "PANE_CLUSTER_TEST_BRIDGE"

// TestMain lets the test binary run as the real program.
func TestMain(m *testing.M) {
	if os.Getenv(asBridge) != "" {
		main()
	}
	os.Exit(m.Run())
}

// A SIGTERM during an upload must not leave the snapshot behind.
func TestSIGTERMRemovesSnapshot(t *testing.T) {
	t.Parallel()
	uploading := make(chan struct{})
	hub := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(uploading)
		<-r.Context().Done()
	}))
	defer hub.Close()
	work, temp, token := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "token")
	if out, err := exec.CommandContext(t.Context(), "git", "-C", work, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The deadline only turns a hang into a failure.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "bridge", "--hub", hub.URL, "--credential-file", token)
	cmd.Env = append(os.Environ(), asBridge+"=1", "TMPDIR="+temp, "PANE_SESSION_ID=p", "PANE_WORKSPACE_PATH="+work)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	send := func(line string) {
		if _, err := io.WriteString(stdin, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if _, err := bufio.NewReader(stdout).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"run","arguments":{"request_id":"a","template":"go","profile":"small"}}}`)
	<-uploading
	if left, err := os.ReadDir(temp); err != nil || len(left) != 1 {
		t.Fatalf("expected the archive during the upload: %v, %v", left, err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait() // the exit code does not matter
	if ctx.Err() != nil {
		t.Fatal("the bridge did not exit")
	}
	if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
}

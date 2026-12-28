package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

func fakeScheduler() (hub.Scheduler, error) { return fakes.NewScheduler(), nil }

func runCommand(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut strings.Builder
	code = run(t.Context(), args, &out, &errOut, fakeScheduler)
	return code, out.String(), errOut.String()
}

func TestClientCommands(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	code, token, _ := runCommand(t, "client", "add", "-data", dir, "laptop")
	if code != 0 || len(strings.TrimSpace(token)) != 43 {
		t.Fatalf("add = %d %q", code, token)
	}
	if code, out, _ := runCommand(t, "client", "add", "-data", dir, "laptop"); code != 1 || out != "" {
		t.Errorf("second add = %d %q", code, out)
	}
	if code, _, _ := runCommand(t, "client", "revoke", "-data", dir, "laptop"); code != 0 {
		t.Errorf("revoke = %d", code)
	}
	if code, _, _ := runCommand(t, "client", "revoke", "-data", dir, "laptop"); code != 1 {
		t.Errorf("second revoke = %d", code)
	}
}

func TestUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"spawn"}, {"client"}, {"client", "add"}, {"serve", "extra", "-data", "x"}, {"serve", "-nope"}} {
		if code, _, stderr := runCommand(t, args...); code != 2 || !strings.Contains(stderr, "usage") {
			t.Errorf("%q = %d %q", args, code, stderr)
		}
	}
}

func TestDefaultListenIsLoopback(t *testing.T) {
	t.Parallel()
	host, _, err := net.SplitHostPort(defaultListen)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		t.Fatalf("default %q is not loopback", defaultListen)
	}
}

func writePolicy(t *testing.T, dir string) {
	t.Helper()
	policy := `{"templates":["go"],"profiles":["small"],"max_concurrent_per_client":1,"max_queued":1}`
	if err := os.WriteFile(filepath.Join(dir, "policy.json"), []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestServeWithoutSchedulerFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writePolicy(t, dir)
	var stderr strings.Builder
	if code := run(t.Context(), []string{"serve", "-data", dir}, io.Discard, &stderr, newScheduler); code != 1 ||
		!strings.Contains(stderr.String(), "no scheduler") {
		t.Fatalf("serve = %d %q", code, stderr.String())
	}
}

func TestShutdownEndsAPendingWait(t *testing.T) {
	t.Parallel()
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiting := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	server := hub.NewServer("", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(waiting)
		select {
		case <-r.Context().Done(): // as a status wait does
		case <-release:
		}
	}))
	done := make(chan error, 1)
	go func() { done <- serveUntil(ctx, server, listener) }()
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), "GET", "http://"+listener.Addr().String(), nil)
		if err != nil {
			t.Error(err)
			return
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	<-waiting
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second): // only reached when broken
		t.Error("shutdown sat out the wait")
	}
}

func TestServe(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writePolicy(t, dir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	logs, logWriter := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"serve", "-data", dir, "-listen", "127.0.0.1:0"}, io.Discard, logWriter, fakeScheduler)
		logWriter.Close()
	}()
	lines := bufio.NewScanner(logs)
	if !lines.Scan() {
		t.Fatal("no log line")
	}
	addr := regexp.MustCompile(`addr=(\S+)`).FindStringSubmatch(lines.Text())
	if addr == nil {
		t.Fatalf("no address in %q", lines.Text())
	}
	go io.Copy(io.Discard, logs)

	req, err := http.NewRequestWithContext(t.Context(), "GET", "http://"+addr[1]+"/v1/runs/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d", resp.StatusCode)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Errorf("serve = %d", code)
	}
}

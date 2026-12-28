// Command bridgebench measures idle bridges: startup time, memory and CPU. It
// starts real "pane-cluster bridge" processes that never contact a hub.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// settle is how long the bridges get to finish starting before idle CPU is
	// counted.
	settle       = 2 * time.Second
	startTimeout = 20 * time.Second

	initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"bridgebench","version":"1"}}}`
)

// sample is what one process has used so far.
type sample struct {
	memory int64 // resident bytes
	cpu    time.Duration
}

type result struct {
	n                     int
	startMedian, startMax time.Duration
	memory                int64         // all bridges together
	cpu                   time.Duration // all bridges together, while idle
	idle                  time.Duration
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "bridgebench:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	f := flag.NewFlagSet("bridgebench", flag.ContinueOnError)
	bin := f.String("bridge", "", "path of the pane-cluster binary")
	counts := f.String("n", "1,10", "numbers of bridges to measure, separated by commas")
	idle := f.Duration("idle", 20*time.Second, "how long to watch the idle bridges")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *bin == "" || f.NArg() != 0 {
		return errors.New("usage: bridgebench -bridge PATH [-n 1,10] [-idle 20s]")
	}
	path, err := filepath.Abs(*bin)
	if err != nil {
		return err
	}
	var numbers []int
	for s := range strings.SplitSeq(*counts, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 1 {
			return fmt.Errorf("-n: %q is not a positive number", s)
		}
		numbers = append(numbers, n)
	}

	dir, err := os.MkdirTemp("", "bridgebench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("bench\n"), 0o600); err != nil {
		return err
	}
	if err := restrict(token); err != nil {
		return err
	}
	command := func() *exec.Cmd {
		// The hub address is never used: an idle bridge makes no request.
		cmd := exec.Command(path, "bridge", "--hub", "https://127.0.0.1:1", "--credential-file", token)
		cmd.Env = append(os.Environ(), "PANE_SESSION_ID=bench", "PANE_WORKSPACE_PATH="+dir)
		return cmd
	}

	fmt.Fprintln(out, "bridges  start median  start max  memory total  per bridge  idle CPU total")
	for _, n := range numbers {
		r, err := measure(command, n, *idle)
		if err != nil {
			return err
		}
		const mib = 1 << 20
		fmt.Fprintf(out, "%7d  %12s  %9s  %8.1f MiB  %6.1f MiB  %13.2f%%\n",
			r.n, r.startMedian.Round(time.Millisecond), r.startMax.Round(time.Millisecond),
			float64(r.memory)/mib, float64(r.memory)/mib/float64(r.n), 100*r.cpu.Seconds()/max(r.idle.Seconds(), 1e-9))
	}
	return nil
}

type process struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr strings.Builder
	start  time.Duration
}

// measure starts n bridges at once, initializes each and watches them idle.
func measure(command func() *exec.Cmd, n int, idle time.Duration) (r result, err error) {
	var all []*process
	defer func() {
		for _, p := range all {
			p.stdin.Close()
			_ = p.cmd.Process.Kill()
			_ = p.cmd.Wait()
		}
	}()

	started := make(chan error, n)
	for range n {
		p := &process{cmd: command()}
		p.cmd.Stderr = &p.stderr
		if p.stdin, err = p.cmd.StdinPipe(); err != nil {
			return r, err
		}
		stdout, err := p.cmd.StdoutPipe()
		if err != nil {
			return r, err
		}
		begin := time.Now()
		if err := p.cmd.Start(); err != nil {
			return r, err
		}
		all = append(all, p)
		go func() {
			_, err := io.WriteString(p.stdin, initialize+"\n")
			if err == nil {
				_, err = bufio.NewReader(stdout).ReadString('\n')
			}
			p.start = time.Since(begin)
			started <- err
		}()
	}
	timeout := time.After(startTimeout)
	for range n {
		select {
		case err := <-started:
			if err != nil {
				return r, fmt.Errorf("a bridge did not answer: %w%s", err, stderrOf(all))
			}
		case <-timeout:
			return r, fmt.Errorf("a bridge did not answer within %s", startTimeout)
		}
	}

	time.Sleep(min(settle, idle))
	before, err := sampleAll(all)
	if err != nil {
		return r, err
	}
	begin := time.Now()
	time.Sleep(idle)
	after, err := sampleAll(all)
	if err != nil {
		return r, err
	}

	var starts []time.Duration
	for _, p := range all {
		starts = append(starts, p.start)
	}
	slices.Sort(starts)
	return result{
		n: n, startMedian: starts[n/2], startMax: starts[n-1],
		memory: after.memory, cpu: after.cpu - before.cpu, idle: time.Since(begin),
	}, nil
}

// stderrOf ends the processes, so that their output is complete, and returns it.
func stderrOf(all []*process) string {
	var b strings.Builder
	for _, p := range all {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
		if s := strings.TrimSpace(p.stderr.String()); s != "" {
			b.WriteString("\n" + s)
		}
	}
	return b.String()
}

func sampleAll(all []*process) (total sample, err error) {
	for _, p := range all {
		s, err := read(p.cmd.Process.Pid)
		if err != nil {
			return total, fmt.Errorf("process %d: %w", p.cmd.Process.Pid, err)
		}
		total.memory += s.memory
		total.cpu += s.cpu
	}
	return total, nil
}

package bridge_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/bridge"
	"github.com/lspaya05/nomad-mcp/internal/fakes"
)

var sha = strings.Repeat("ab", 20)

// pane is a hand-written stand-in for runpane, answering in the shapes of its
// contract. Fields hold what a test changes.
type pane struct {
	mu    sync.Mutex
	calls []string
	name  string

	preflight                        string
	hasRevision                      int // exit code
	item                             map[string]any
	createLost                       bool
	listed                           int // panes of the proof's name
	overview                         int // appearances
	machine, machineState            string
	head                             string
	submitOK, replied, ready         bool
	reportAfter, overviewsSinceReply int

	missing         bool
	staleReport     bool
	shell, agentTab string
	panelType       string
	personOpened    bool // the listed tab is the person's
	onRepos         func()
}

func healthy() *pane {
	return &pane{
		preflight: `{"ok":true,"command":{"name":"machines save"}}`,
		item: map[string]any{
			"ok": true, "paneId": "pane-1", "panelId": "panel-1", "readiness": map[string]any{"ok": true},
			"worktreePath": "/home/someone/wt",
			"association":  map[string]any{"sessionId": "sess-1", "ok": true, "machine": "box"},
		},
		listed: 1, overview: 1, machine: "box", machineState: "online", head: sha,
		submitOK: true, replied: true, ready: true,
	}
}

func (p *pane) association() map[string]any { return p.item["association"].(map[string]any) }

func answer(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}

func (p *pane) Run(_ context.Context, args ...string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	line := strings.Join(args, " ")
	p.calls = append(p.calls, line)
	line = strings.Replace(line, "workspace Linux-Box.local ", "workspace box ", 1)
	after := func(flag string) string { return args[slices.Index(args, flag)+1] }
	switch {
	case strings.HasPrefix(line, "agent-context --command machines save"):
		return []byte(p.preflight), nil
	case strings.HasPrefix(line, "workspace box repos list"):
		if hook := p.onRepos; hook != nil {
			p.onRepos = nil
			p.mu.Unlock()
			hook()
			p.mu.Lock()
		}
		return answer(map[string]any{"ok": true, "repos": []any{map[string]any{"id": 1, "name": "app", "path": "/home/someone/my app"}}}), nil
	case strings.Contains(line, "cat-file"):
		var err error
		if p.hasRevision != 0 {
			err = errors.New("exit")
		}
		return answer(map[string]any{"ok": p.hasRevision == 0, "exitCode": p.hasRevision, "stdout": "", "shell": p.shell}), err
	case strings.HasPrefix(line, "workspace box panes create"):
		p.name = after("--name")
		if p.createLost {
			return nil, errors.New("connection lost")
		}
		return answer(map[string]any{"ok": p.item["ok"], "items": []any{p.item}}), nil
	case strings.HasPrefix(line, "workspace box panes list"):
		panes := []any{map[string]any{"paneId": "other", "name": "unrelated", "worktreePath": "/x"}}
		for range p.listed {
			panes = append(panes, map[string]any{"paneId": "pane-1", "name": p.name, "worktreePath": "/home/someone/wt"})
		}
		return answer(map[string]any{"ok": true, "panes": panes}), nil
	case strings.HasPrefix(line, "sessions overview --session sess-1"):
		entry := map[string]any{"paneId": "pane-1", "machine": map[string]any{"label": p.machine, "state": p.machineState}, "missing": p.missing}
		if i := slices.IndexFunc(p.calls, func(c string) bool { return strings.Contains(c, "panels submit") }); i >= 0 {
			if p.overviewsSinceReply++; p.overviewsSinceReply > p.reportAfter {
				_, summary, _ := strings.Cut(p.calls[i], "--summary ")
				summary, _, _ = strings.Cut(summary, " ")
				if p.staleReport {
					summary = "proof-exit-earlier"
				}
				entry["report"] = map[string]any{"state": "done", "summary": summary}
			}
		}
		panes := []any{map[string]any{"paneId": "other"}}
		for range p.overview {
			panes = append(panes, entry)
		}
		return answer(map[string]any{"ok": true, "panes": panes}), nil
	case strings.Contains(line, "rev-parse HEAD"):
		return answer(map[string]any{"ok": true, "exitCode": 0, "stdout": p.head + "\n"}), nil
	case strings.HasPrefix(line, "workspace box panels list"):
		panels := []any{}
		if p.panelType != "" && p.personOpened {
			panels = append(panels, map[string]any{"panelId": "panel-1", "agentType": p.panelType})
		} else if p.panelType != "" {
			panels = append(panels, map[string]any{"panelId": "panel-1", "agentType": p.panelType,
				"openedBy": map[string]any{"source": "agent"}})
		}
		return answer(map[string]any{"ok": true, "panels": panels, "agentTab": p.agentTab}), nil
	case strings.HasPrefix(line, "workspace box panels submit"):
		return answer(map[string]any{"ok": p.submitOK, "panelId": "panel-1"}), nil
	case strings.HasPrefix(line, "workspace box panels wait"):
		matched := p.ready
		if slices.Contains(args, "text") {
			matched = p.replied
		}
		return answer(map[string]any{"ok": matched, "matched": matched}), nil
	}
	return answer(map[string]any{"ok": false, "error": map[string]any{"code": "UNEXPECTED", "message": line}}), errors.New("exit")
}

func (p *pane) count(part string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, c := range p.calls {
		if strings.Contains(c, part) {
			n++
		}
	}
	return n
}

func config(t *testing.T, p *pane) (bridge.ProveConfig, *fakes.Clock) {
	clk := fakes.NewClock()
	return bridge.ProveConfig{
		Machine: "box", Repo: "app", Agent: "claude", Revision: sha, Branch: "feature/x", SessionID: "sess-1",
		StateDir: t.TempDir(), OutDir: filepath.Join(t.TempDir(), "out"), Nonce: "n1",
		Runpane: p, Clock: clk, Log: io.Discard,
	}, clk
}

func TestProvePasses(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		hasRevision int
		base        string
	}{
		"machine has the commit": {0, sha},
		"machine must fetch it":  {128, "origin/feature/x"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := healthy()
			p.hasRevision, p.reportAfter = tc.hasRevision, 2
			cfg, clk := config(t, p)
			done := make(chan error, 1)
			go func() { done <- bridge.Prove(t.Context(), cfg) }()
			for polls := 1; polls <= p.reportAfter; polls++ {
				if err := clk.AwaitWaiters(t.Context(), 1); err != nil {
					t.Fatal(err)
				}
				clk.Advance(time.Minute)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}

			create := "workspace box panes create --repo app --name " + p.name + " --base-branch " + tc.base +
				" --agent claude --wait-ready --source agent --yes --json"
			if !slices.Contains(p.calls, create) {
				t.Errorf("no call %q in %q", create, p.calls)
			}
			if !slices.Contains(p.calls, "workspace box exec --json -- git -C '/home/someone/wt' rev-parse HEAD") {
				t.Errorf("HEAD was not read: %q", p.calls)
			}
			submit := p.calls[slices.IndexFunc(p.calls, func(c string) bool { return strings.Contains(c, "panels submit") })]
			if strings.Contains(submit, "REPLY-n1") || strings.ContainsAny(submit, "\"%!\n") {
				t.Errorf("unsafe or self-matching text: %q", submit)
			}
			assertSanitized(t, cfg.OutDir)

			// A rerun finds the same pane and checks it again.
			if err := bridge.Prove(t.Context(), cfg); err != nil {
				t.Fatalf("rerun: %v", err)
			}
			if n := p.count("panes create"); n != 1 {
				t.Errorf("%d panes created", n)
			}
		})
	}
}

func assertSanitized(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) < 6 {
		t.Fatalf("fixtures: %d, %v", len(files), err)
	}
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []string{"sess-1", "pane-1", "panel-1", `"box"`, "someone", "my app", sha} {
			if strings.Contains(string(data), private) {
				t.Errorf("%s holds %q: %s", f.Name(), private, data)
			}
		}
	}
}

func TestProveStopsBeforeSendingText(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*pane)
		want   string
	}{
		"create failed":         {func(p *pane) { p.item["ok"] = false; p.item["error"] = map[string]any{"message": "boom"} }, "boom"},
		"not ready":             {func(p *pane) { p.item["readiness"], p.ready = map[string]any{"ok": false}, false }, "not ready"},
		"no readiness":          {func(p *pane) { delete(p.item, "readiness"); p.ready = false }, "not ready"},
		"no association":        {func(p *pane) { delete(p.item, "association") }, "no association"},
		"association failed":    {func(p *pane) { p.association()["ok"] = false }, "association failed"},
		"association code":      {func(p *pane) { p.association()["code"] = "ERR_OLD" }, "ERR_OLD"},
		"other session":         {func(p *pane) { p.association()["sessionId"] = "sess-2" }, "sess-2"},
		"other machine":         {func(p *pane) { p.association()["machine"] = "laptop" }, "laptop"},
		"missing from overview": {func(p *pane) { p.overview = 0 }, "0 times"},
		"twice in overview":     {func(p *pane) { p.overview = 2 }, "2 times"},
		"overview machine":      {func(p *pane) { p.machine = "laptop" }, "online"},
		"pane marked missing":   {func(p *pane) { p.missing = true }, "online"},
		"machine unreachable":   {func(p *pane) { p.machineState = "unreachable" }, "online"},
		"wrong head":            {func(p *pane) { p.head = strings.Repeat("c", 40) }, "HEAD"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := healthy()
			tc.change(p)
			cfg, _ := config(t, p)
			// Twice: a rerun must not slip past the check or create again.
			for attempt := range 2 {
				err := bridge.Prove(t.Context(), cfg)
				if err == nil || !strings.HasPrefix(err.Error(), "pane pane-1 on box: ") {
					t.Fatalf("attempt %d: err = %v", attempt, err)
				}
				if attempt == 0 && !strings.Contains(err.Error(), tc.want) {
					t.Errorf("err = %v, want %q", err, tc.want)
				}
			}
			if p.count("panels submit") != 0 || p.count("panes create") != 1 {
				t.Errorf("calls = %q", p.calls)
			}
		})
	}
}

func TestProveTalkFailures(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*pane)
		want   string
	}{
		"input":                    {func(p *pane) { p.submitOK = false }, "terminal input"},
		"reply":                    {func(p *pane) { p.replied = false }, "reply"},
		"report":                   {func(p *pane) { p.reportAfter = 1000 }, "exit report"},
		"report of an earlier run": {func(p *pane) { p.staleReport = true }, "exit report"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := healthy()
			tc.change(p)
			cfg, clk := config(t, p)
			done := make(chan error, 1)
			go func() { done <- bridge.Prove(t.Context(), cfg) }()
			// Only the report is waited for; keep time moving until the end.
			ctx, cancel := context.WithCancel(t.Context())
			go func() {
				for clk.AwaitWaiters(ctx, 1) == nil {
					clk.Advance(time.Minute)
				}
			}()
			err := <-done
			cancel()
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "pane-1") {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestProveNeverCreatesTwiceAfterALostAnswer(t *testing.T) {
	t.Parallel()
	for listed, want := range map[int]string{0: "0 panes", 1: "create answer", 2: "2 panes"} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			p := healthy()
			p.createLost, p.listed = true, listed
			cfg, _ := config(t, p)
			if err := bridge.Prove(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "uncertain") {
				t.Fatalf("err = %v", err)
			}
			if err := bridge.Prove(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("rerun: err = %v, want %q", err, want)
			}
			if p.count("panes create") != 1 || p.count("panels submit") != 0 {
				t.Errorf("calls = %q", p.calls)
			}
		})
	}
}

func TestProveRefusesEarly(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*bridge.ProveConfig, *pane)
		want   string
	}{
		"no session":  {func(c *bridge.ProveConfig, _ *pane) { c.SessionID = "" }, "PANE_ORCHESTRATION_SESSION_ID"},
		"agent":       {func(c *bridge.ProveConfig, _ *pane) { c.Agent = "cursor" }, "--agent"},
		"short SHA":   {func(c *bridge.ProveConfig, _ *pane) { c.Revision = "abc1234" }, "--revision"},
		"machine":     {func(c *bridge.ProveConfig, _ *pane) { c.Machine = "" }, "--machine"},
		"repo":        {func(c *bridge.ProveConfig, _ *pane) { c.Repo = "-x" }, "--repo"},
		"branch":      {func(c *bridge.ProveConfig, _ *pane) { c.Branch = "a b" }, "--branch"},
		"old Pane":    {func(_ *bridge.ProveConfig, p *pane) { p.preflight = `{"ok":false,"code":"unknown_command"}` }, "update Pane"},
		"wrong reply": {func(_ *bridge.ProveConfig, p *pane) { p.preflight = `{}` }, "update Pane"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := healthy()
			cfg, _ := config(t, p)
			tc.change(&cfg, p)
			if err := bridge.Prove(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if p.count("panes create") != 0 {
				t.Error("a pane was created")
			}
		})
	}
}

func TestProveDoesNotLaunchAgainUnderAnotherSpelling(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*bridge.ProveConfig){
		"machine": func(c *bridge.ProveConfig) { c.Machine = "Box" },
		"repo":    func(c *bridge.ProveConfig) { c.Repo = "1" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := healthy()
			p.association()["code"] = "ERR_OLD"
			cfg, _ := config(t, p)
			if err := bridge.Prove(t.Context(), cfg); err == nil {
				t.Fatal("first run passed")
			}
			change(&cfg)
			err := bridge.Prove(t.Context(), cfg)
			if err == nil || !strings.HasPrefix(err.Error(), "archive that pane and delete the record file ") ||
				!strings.Contains(err.Error(), "--machine box --repo app (pane pane-1)") || !strings.Contains(err.Error(), ".json") {
				t.Errorf("err = %v", err)
			}
			if p.count("panes create") != 1 {
				t.Errorf("calls = %q", p.calls)
			}
		})
	}
}

// Of two runs that both find no launch record, only one may create.
func TestProveConcurrentRunsLaunchOnce(t *testing.T) {
	t.Parallel()
	p := healthy()
	p.submitOK = false
	cfg, _ := config(t, p)
	p.onRepos = func() { _ = bridge.Prove(t.Context(), cfg) }
	if err := bridge.Prove(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "record the launch") {
		t.Errorf("err = %v", err)
	}
	if n := p.count("panes create"); n != 1 {
		t.Errorf("%d panes created", n)
	}
}

// Pane names a saved label "Linux Box.local" while the command takes the name typed.
func TestProveMatchesMachineAsPaneDoes(t *testing.T) {
	t.Parallel()
	p := healthy()
	p.machine = "linux_box"
	p.association()["machine"] = "Linux Box"
	p.submitOK = false
	cfg, _ := config(t, p)
	cfg.Machine = "Linux-Box.local"
	if err := bridge.Prove(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "terminal input") {
		t.Errorf("err = %v, want to get as far as terminal input", err)
	}
}

func TestProveSlowSetup(t *testing.T) {
	t.Parallel()
	p := healthy()
	delete(p.item, "panelId")
	delete(p.item, "readiness")
	p.item["agentTab"], p.agentTab = "pending", "pending"
	cfg, _ := config(t, p)
	var log strings.Builder
	cfg.Log = &log
	for range 2 {
		if err := bridge.Prove(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "setup is still running") {
			t.Fatalf("err = %v", err)
		}
	}
	p.agentTab = "failed"
	if err := bridge.Prove(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "never started the agent") {
		t.Errorf("err = %v", err)
	}
	if p.count("panels submit") != 0 {
		t.Fatal("text was sent without a tab")
	}
	p.agentTab, p.panelType = "", "claude"
	if err := bridge.Prove(t.Context(), cfg); err != nil {
		t.Fatalf("after setup: %v", err)
	}
	if p.count("panes create") != 1 || !strings.Contains(log.String(), "`runpane reply` is not tested") {
		t.Errorf("calls = %q, log = %s", p.calls, log.String())
	}
}

func TestProveRefusesCmdShellBeforeCreating(t *testing.T) {
	t.Parallel()
	for _, shell := range []string{"cmd", "CMD.exe"} {
		p := healthy()
		p.shell = shell
		cfg, _ := config(t, p)
		if err := bridge.Prove(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "cmd.exe") {
			t.Errorf("%s: err = %v", shell, err)
		}
		if p.count("panes create") != 0 {
			t.Errorf("%s: a pane was created", shell)
		}
	}
}

// A tab the person opened with the same agent is not the proof's.
func TestProveLeavesThePersonsTabAlone(t *testing.T) {
	t.Parallel()
	p := healthy()
	delete(p.item, "panelId")
	delete(p.item, "readiness")
	p.item["agentTab"] = "pending"
	cfg, _ := config(t, p)
	_ = bridge.Prove(t.Context(), cfg)
	p.agentTab, p.panelType, p.personOpened = "", "claude", true
	if err := bridge.Prove(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "has no tab") {
		t.Errorf("err = %v", err)
	}
	if p.count("panels submit") != 0 {
		t.Fatal("text was sent to the person's tab")
	}
}

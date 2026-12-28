package e2e_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
)

// world is a stand-in for Pane on the lead's machine and one worker machine,
// answering runpane commands in the shapes of its contract. Next to the run's
// Panes it always has terminals that belong to someone else.
type world struct {
	mu    sync.Mutex
	panes map[string]*paneState
	next  int

	// creates counts the Panes made for each name.
	creates map[string]int
	// violations are commands that touched a terminal they must not.
	violations []string

	// Faults a test turns on.
	head        string // what a new worktree checks out; empty for the base asked for
	association string // an association error code for new Panes
	unreachable bool
	closeFails  bool
	setup       bool   // new Panes have no agent tab until finishSetup
	onCreate    func() // runs after a create took effect, before it answers
	late        string // state of a lateCreations entry for every unknown name
}

type paneState struct {
	id, name, head string
	ours           bool // made by a create
	pending        bool // setup runs, so there is no agent tab yet
	panels         map[string]*panelState
}

type panelState struct {
	agent   string
	running bool
	inputs  []string
	report  string
}

var shas = strings.Repeat("ab", 20)

func newWorld() *world {
	w := &world{panes: map[string]*paneState{}, creates: map[string]int{}}
	// Someone else's work on the same machine.
	w.panes["pane-other"] = &paneState{id: "pane-other", name: "unrelated", head: shas, panels: map[string]*panelState{
		"panel-other": {agent: "codex", running: true},
	}}
	return w
}

func reply(v map[string]any) ([]byte, error) {
	data, err := json.Marshal(v)
	return data, err
}

func (w *world) Run(_ context.Context, args ...string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	line := strings.Join(args, " ")
	flag := func(name string) string {
		if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	if strings.HasPrefix(line, "agent-context ") {
		return reply(obj{"ok": true, "command": obj{"name": "machines save"}})
	}
	if strings.HasPrefix(line, "sessions overview ") {
		var panes []any
		for _, id := range slices.Sorted(maps.Keys(w.panes)) {
			p := w.panes[id]
			if !p.ours || (w.association != "") {
				continue
			}
			state := "online"
			if w.unreachable {
				state = "offline"
			}
			entry := obj{"paneId": p.id, "machine": obj{"label": "box", "state": state}}
			var panels []any
			for panelID, panel := range p.panels {
				if panel.report != "" {
					panels = append(panels, obj{"panelId": panelID, "report": obj{"state": panel.report, "summary": "s"}})
				}
			}
			entry["panels"] = panels
			panes = append(panes, entry)
		}
		return reply(obj{"ok": true, "panes": panes})
	}
	if w.unreachable {
		return nil, errors.New("machine unreachable")
	}
	switch {
	case strings.HasPrefix(line, "workspace box repos list"):
		return reply(obj{"ok": true, "repos": []any{obj{"id": 1, "name": "app", "path": "/w/app"}}})
	case strings.Contains(line, "cat-file"):
		return reply(obj{"ok": true, "exitCode": 0, "stdout": ""})
	case strings.Contains(line, "rev-parse HEAD"):
		for _, p := range w.panes {
			if strings.Contains(line, "'/w/"+p.id+"'") {
				return reply(obj{"ok": true, "exitCode": 0, "stdout": p.head + "\n"})
			}
		}
	case strings.HasPrefix(line, "workspace box panes create "):
		return w.create(flag("--name"), flag("--base-branch"), flag("--agent"))
	case strings.HasPrefix(line, "workspace box panes list "):
		var panes []any
		for _, id := range slices.Sorted(maps.Keys(w.panes)) {
			p := w.panes[id]
			panes = append(panes, obj{"paneId": p.id, "name": p.name, "worktreePath": "/w/" + p.id})
		}
		out := obj{"ok": true, "panes": panes}
		if w.late != "" {
			var late []any
			for name := range w.creates {
				late = append(late, obj{"name": name, "state": w.late})
			}
			out["lateCreations"] = late
		}
		return reply(out)
	case strings.HasPrefix(line, "workspace box panels list "):
		p, ok := w.panes[flag("--pane")]
		if !ok {
			break
		}
		panels := []any{}
		for _, id := range slices.Sorted(maps.Keys(p.panels)) {
			panel := p.panels[id]
			panels = append(panels, obj{"panelId": id, "agentType": panel.agent, "running": panel.running})
		}
		return reply(obj{"ok": true, "panels": panels})
	case strings.HasPrefix(line, "workspace box panels wait "):
		return reply(obj{"ok": true, "matched": true})
	case strings.HasPrefix(line, "workspace box panels submit "):
		p, panel := w.panel(flag("--panel"))
		if panel == nil || !p.ours {
			w.violations = append(w.violations, line)
			break
		}
		data, err := os.ReadFile(flag("--input-file"))
		if err != nil {
			return nil, err
		}
		panel.inputs = append(panel.inputs, string(data))
		return reply(obj{"ok": true})
	case strings.HasPrefix(line, "workspace box panels close "):
		p, panel := w.panel(flag("--panel"))
		if panel == nil {
			return reply(obj{"ok": true, "alreadyClosed": true})
		}
		if !p.ours || panel.agent == "" {
			w.violations = append(w.violations, line)
			break
		}
		if w.closeFails {
			return nil, errors.New("close timed out")
		}
		delete(p.panels, flag("--panel"))
		return reply(obj{"ok": true, "closed": true})
	}
	return []byte(`{"ok":false,"error":{"code":"UNEXPECTED","message":"unexpected"}}`), errors.New("exit")
}

// create makes a Pane with the agent's tab and a shell that is not the agent's.
func (w *world) create(name, base, agent string) ([]byte, error) {
	w.next++
	id, panelID := fmt.Sprintf("pane-%d", w.next), fmt.Sprintf("panel-%d", w.next)
	head := w.head
	if head == "" {
		head = base
	}
	p := &paneState{id: id, name: name, head: head, ours: true, panels: map[string]*panelState{
		"shell-" + id: {running: true},
	}}
	item := obj{"ok": true, "paneId": id, "readiness": obj{"ok": true},
		"association": obj{"sessionId": "lead", "ok": true, "machine": "box"}}
	if w.setup {
		item["agentTab"], p.pending = "pending", true
	} else {
		p.panels[panelID] = &panelState{agent: agent, running: true}
		item["panelId"] = panelID
	}
	if w.association != "" {
		item["association"] = obj{"sessionId": "lead", "ok": false, "machine": "box", "code": w.association}
	}
	w.panes[id] = p
	w.creates[name]++
	if hook := w.onCreate; hook != nil {
		w.onCreate = nil
		w.mu.Unlock()
		hook()
		w.mu.Lock()
	}
	return reply(obj{"ok": true, "items": []any{item}})
}

func (w *world) panel(id string) (*paneState, *panelState) {
	for _, p := range w.panes {
		if panel, ok := p.panels[id]; ok {
			return p, panel
		}
	}
	return nil, nil
}

func (w *world) set(f func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f()
}

// agentTabs returns the running agent tabs of Panes made for a run.
func (w *world) agentTabs() []*panelState {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.agentTabsLocked()
}

func (w *world) agentTabsLocked() (tabs []*panelState) {
	for _, p := range w.panes {
		for _, panel := range p.panels {
			if p.ours && panel.agent != "" && panel.running {
				tabs = append(tabs, panel)
			}
		}
	}
	return tabs
}

func (w *world) report(state string) {
	for _, tab := range w.agentTabs() {
		w.set(func() { tab.report = state })
	}
}

// finishSetup gives Panes made during setup their agent tab.
func (w *world) finishSetup() {
	w.set(func() {
		w.setup = false
		for _, p := range w.panes {
			if p.pending {
				p.pending = false
				p.panels["panel-"+strings.TrimPrefix(p.id, "pane-")] = &panelState{agent: "codex", running: true}
			}
		}
	})
}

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
// answering runpane commands as Pane v2.4.294 does. Next to the run's Panes it
// always has terminals that belong to someone else. Each rule names the source
// it follows:
//
//	ipc   main/src/ipc/runpane.ts
//	cli   packages/runpane/src/localControl.ts
//	orch  main/src/services/orchestrationSessionManager.ts
//	term  main/src/services/terminalPanelManager.ts
type world struct {
	mu    sync.Mutex
	panes map[string]*paneState
	next  int

	// creates counts the Panes made for each name, sends the task files that
	// reached each tab's input.
	creates map[string]int
	sends   map[string]int
	// violations are commands that touched a terminal they must not.
	violations []string

	// Faults a test turns on.
	head        string // what a new worktree checks out; empty for the base asked for
	association string // an association error code for new Panes
	unreachable bool
	closeFails  bool
	setup       bool   // setup outlasts the create, so the agent has no tab until finishSetup
	late        bool   // the Pane does not exist yet when the create gives up waiting
	noJoin      bool   // the CLI ends after the daemon made the Pane and before it records the member
	onCreate    func() // runs after the daemon made the Pane, before the CLI has its answer
	lateState   string // state of a lateCreations entry for every unknown name
	queued      []func()
	// ended reports whether a run is over; its task must not be sent then.
	ended func(run string) bool
}

type paneState struct {
	id, name, head string
	ours           bool // made by a create
	member         bool // recorded in the lead's Session
	pending        bool // setup runs, so there is no agent tab yet
	agentFailed    bool // the agent's tab could not be started
	panels         map[string]*panelState
}

// panelState is a tab. The zero value of the three flags is a running one.
type panelState struct {
	agent string
	// uninitialized: Pane has no terminal for the tab, as after an app restart.
	uninitialized bool
	exited        bool // the agent quit to its shell
	paused        bool
	inputs        []string
	report        string
	// openedBy is ipc panelOpener: set for a tab Pane starts or an agent opens
	// with "--source agent", and for none that the person opens in the app.
	openedBy string
	person   bool // opened by the person
}

// running is ipc panelToSummary: initialized and the launched command not exited.
func (p *panelState) running() bool { return !p.uninitialized && !p.exited }

var shas = strings.Repeat("ab", 20)

// leadPanel is the lead's tab, $PANE_PANEL_ID of the create.
const leadPanel = "panel-lead"

// personOpens is the person opening a tab with the run's agent in each of its
// Panes. It sorts ahead of Pane's own tab.
func (w *world) personOpens() {
	w.set(func() {
		for _, p := range w.panes {
			if p.ours {
				if p.panels["0-person-"+p.id] == nil {
					p.panels["0-person-"+p.id] = &panelState{agent: "codex", person: true}
				}
			}
		}
	})
}

func newWorld() *world {
	w := &world{panes: map[string]*paneState{}, creates: map[string]int{}, sends: map[string]int{}}
	// Someone else's work on the same machine.
	w.panes["pane-other"] = &paneState{id: "pane-other", name: "unrelated", head: shas, panels: map[string]*panelState{
		"panel-other": {agent: "codex"},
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
	// The overview is read from this computer's own store, so it answers while
	// the other machine does not: a member there is listed as unreachable, with
	// no tabs (orch readRemotePaneOverview). Only members are listed.
	if strings.HasPrefix(line, "sessions overview ") {
		panes := []any{}
		for _, id := range slices.Sorted(maps.Keys(w.panes)) {
			p := w.panes[id]
			if !p.member {
				continue
			}
			panels := []any{}
			state := "online"
			if w.unreachable {
				state = "unreachable"
			} else {
				for panelID, panel := range p.panels {
					entry := obj{"panelId": panelID, "initialized": !panel.uninitialized}
					if panel.report != "" {
						entry["report"] = obj{"state": panel.report, "summary": "s"}
					}
					panels = append(panels, entry)
				}
			}
			panes = append(panes, obj{"paneId": p.id, "name": p.name, "missing": false,
				"machine": obj{"id": "m1", "label": "box", "state": state}, "panels": panels})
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
	// ipc runpane:panes:list: every unarchived Pane, and the creations that
	// outlasted their caller's wait and have no Pane yet.
	case strings.HasPrefix(line, "workspace box panes list "):
		var panes []any
		for _, id := range slices.Sorted(maps.Keys(w.panes)) {
			p := w.panes[id]
			panes = append(panes, obj{"id": p.id, "paneId": p.id, "name": p.name, "worktreePath": "/w/" + p.id})
		}
		out := obj{"ok": true, "panes": panes}
		var late []any
		if w.lateState != "" {
			for name := range w.creates {
				late = append(late, obj{"name": name, "repoId": 1, "state": w.lateState})
			}
		}
		if late != nil {
			out["lateCreations"] = late
		}
		return reply(out)
	// ipc runpane:panels:list: agentTab is at the top, and only while the Pane
	// has no agent tab (missingAgentTabs). The dock shell is marked.
	case strings.HasPrefix(line, "workspace box panels list "):
		p, ok := w.panes[flag("--pane")]
		if !ok {
			break
		}
		panels := []any{}
		for _, id := range slices.Sorted(maps.Keys(p.panels)) {
			panel := p.panels[id]
			entry := obj{"panelId": id, "initialized": !panel.uninitialized, "running": panel.running()}
			if panel.openedBy != "" {
				entry["openedBy"] = obj{"source": "agent", "panelId": panel.openedBy}
			}
			if panel.agent != "" {
				entry["agentType"] = panel.agent
			} else {
				entry["dock"] = true
			}
			if panel.paused {
				entry["paused"] = obj{"at": "2026-01-01T00:00:00Z", "by": "user"}
			}
			panels = append(panels, entry)
		}
		out := obj{"ok": true, "panels": panels}
		// ipc panels:list settles a failed start once the Pane has any agent tab.
		for _, panel := range p.panels {
			p.agentFailed = p.agentFailed && panel.agent == ""
		}
		switch {
		case p.pending:
			out["agentTab"], out["agentTabReason"] = "pending", "This Pane is still being set up."
		case p.agentFailed:
			out["agentTab"], out["agentTabReason"] = "failed", "The agent was not started: setup failed"
		}
		return reply(out)
	case strings.HasPrefix(line, "workspace box panels wait "):
		return reply(obj{"ok": true, "matched": true})
	// ipc runpane:panels:submit refuses a terminal that is not initialized.
	case strings.HasPrefix(line, "workspace box panels submit "):
		p, panel := w.panel(flag("--panel"))
		if panel == nil {
			break
		}
		if !p.ours || panel.person {
			w.violations = append(w.violations, line)
			break
		}
		if panel.uninitialized {
			break
		}
		if w.ended != nil && w.ended(p.name) {
			w.violations = append(w.violations, "task sent for an ended run: "+line)
		}
		data, err := os.ReadFile(flag("--input-file"))
		if err != nil {
			return nil, err
		}
		panel.inputs = append(panel.inputs, string(data))
		w.sends[flag("--panel")]++
		return reply(obj{"ok": true})
	// ipc runpane:panels:close removes the tab once its PTY is torn down. The
	// processes are reaped afterwards (term finishDestroyTerminal), which no
	// runpane command shows.
	case strings.HasPrefix(line, "workspace box panels close "):
		p, panel := w.panel(flag("--panel"))
		if panel == nil {
			return reply(obj{"ok": true, "closed": false, "alreadyClosed": true})
		}
		if !p.ours || panel.agent == "" || panel.person {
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

// create is ipc createPaneItem as cli runPanesCreate sees it from another
// machine. The CLI records the member only once the daemon has answered, and
// only for an item with a Pane (cli joinRemoteMembers).
func (w *world) create(name, base, agent string) ([]byte, error) {
	w.next++
	id, panelID := fmt.Sprintf("pane-%d", w.next), fmt.Sprintf("panel-%d", w.next)
	head := w.head
	if head == "" {
		head = base
	}
	// The dock shell is not the agent's tab.
	p := &paneState{id: id, name: name, head: head, ours: true, panels: map[string]*panelState{"shell-" + id: {}}}
	w.creates[name]++
	if w.late {
		// ipc createLateItem: no Pane ID. The Pane appears later, by itself.
		p.pending = true
		w.queued = append(w.queued, func() { w.panes[id] = p })
		w.lateState = "pending"
		return reply(obj{"ok": false, "items": []any{obj{"ok": false, "index": 0, "name": name, "agentTab": "pending",
			"error": obj{"code": "ERR_PANE_CREATE_TIMEOUT", "message": "still being created"}}}})
	}
	item := obj{"ok": true, "paneId": id, "pinned": false}
	if w.setup {
		// ipc createPaneItem, setup still running: no tab ID, no readiness.
		p.pending, item["agentTab"] = true, "pending"
	} else {
		p.panels[panelID] = &panelState{agent: agent, openedBy: leadPanel}
		item["panelId"], item["readiness"] = panelID, obj{"ok": true}
	}
	w.panes[id] = p
	if hook := w.onCreate; hook != nil {
		w.onCreate = nil
		w.mu.Unlock()
		hook()
		w.mu.Lock()
	}
	if w.noJoin {
		return nil, errors.New("signal: killed")
	}
	if w.association != "" {
		item["association"] = obj{"sessionId": "lead", "ok": false, "machine": "box", "code": w.association}
	} else {
		p.member = true
		item["association"] = obj{"sessionId": "lead", "ok": true, "machine": "box"}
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

// restartApp is Pane restarting: no tab has a terminal until it is resumed, and
// what it knew about tabs still coming is gone, so those never come (ipc
// missingAgentTabs, launchAgentAfterSetup).
func (w *world) restartApp(initialized bool) {
	w.set(func() {
		for _, p := range w.panes {
			if p.ours {
				if !initialized {
					p.pending, p.agentFailed = false, false
				}
				for _, panel := range p.panels {
					panel.uninitialized = !initialized
				}
			}
		}
	})
}

// archiveStranded is the person archiving Panes that have no agent tab of Pane's and
// none coming.
func (w *world) archiveStranded() {
	w.set(func() {
		for id, p := range w.panes {
			has := p.pending
			for _, panel := range p.panels {
				has = has || panel.openedBy != ""
			}
			if p.ours && !has {
				delete(w.panes, id)
			}
		}
	})
}

// agentTabs returns the agent tabs of Panes made for a run that have an agent,
// or could get one back.
func (w *world) agentTabs() []*panelState {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.agentTabsLocked()
}

func (w *world) agentTabsLocked() (tabs []*panelState) {
	for _, id := range slices.Sorted(maps.Keys(w.panes)) {
		p := w.panes[id]
		for _, panel := range p.panels {
			if p.ours && panel.agent != "" && !panel.exited && !panel.person {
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

// finishSetup makes the late Panes and gives Panes made during setup their agent
// tab (ipc launchAgentAfterSetup).
func (w *world) finishSetup() {
	w.set(func() {
		w.setup, w.late = false, false
		for _, f := range w.queued {
			f()
		}
		w.queued, w.lateState = nil, ""
		for _, p := range w.panes {
			if p.pending {
				p.pending = false
				p.panels["panel-"+strings.TrimPrefix(p.id, "pane-")] = &panelState{agent: "codex", openedBy: leadPanel}
			}
		}
	})
}

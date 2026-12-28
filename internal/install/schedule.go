package install

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	taskName = "pane-cluster-update"
	service  = taskName + ".service"
	timer    = taskName + ".timer"
)

func (e *Env) unitDir() string {
	return filepath.Join(e.dir("XDG_CONFIG_HOME", ".config"), "systemd", "user")
}

// units are the systemd user service and timer. %% keeps systemd from reading a
// '%' in the path as a specifier.
func (e *Env) units() map[string]string {
	launcher := strings.ReplaceAll(strings.ReplaceAll(e.Launcher(), "%", "%%"), "$", "$$")
	return map[string]string{
		service: `[Unit]
Description=Update pane-cluster to the version the hub pinned

[Service]
Type=oneshot
ExecStart="` + launcher + `" update
`,
		timer: `[Unit]
Description=Check for a pinned pane-cluster version

[Timer]
OnStartupSec=5min
OnUnitActiveSec=1h
RandomizedDelaySec=5min

[Install]
WantedBy=timers.target
`,
	}
}

func (e *Env) run(ctx context.Context, name string, args ...string) error {
	out, err := e.Command(ctx, name, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// schedule runs update hourly: a systemd user timer on Linux, a scheduled task of
// this user on Windows. A unit or task that exists and is not ours is an error.
func (e *Env) schedule(ctx context.Context, rec *record) error {
	if rec.Schedule {
		return nil
	}
	if e.windows() {
		if _, err := e.Command(ctx, "schtasks", "/Query", "/TN", taskName); err == nil {
			return fmt.Errorf("a scheduled task named %s already exists", taskName)
		}
		if err := e.run(ctx, "schtasks", "/Create", "/TN", taskName, "/SC", "HOURLY",
			"/TR", `"`+e.Launcher()+`" update`); err != nil {
			return err
		}
	} else {
		units := e.units()
		for name, content := range units {
			old, exists, err := readOptional(filepath.Join(e.unitDir(), name))
			if err != nil {
				return err
			}
			if exists && string(old) != content {
				return fmt.Errorf("%s already exists with other content", filepath.Join(e.unitDir(), name))
			}
		}
		for name, content := range units {
			if err := e.writeIfChanged(filepath.Join(e.unitDir(), name), []byte(content)); err != nil {
				return err
			}
		}
		if err := e.run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		if err := e.run(ctx, "systemctl", "--user", "enable", "--now", timer); err != nil {
			return err
		}
	}
	rec.Schedule = true
	return e.writeRecord(*rec)
}

func (e *Env) unschedule(ctx context.Context) error {
	if e.windows() {
		if _, err := e.Command(ctx, "schtasks", "/Query", "/TN", taskName); err != nil {
			return nil // already gone
		}
		return e.run(ctx, "schtasks", "/Delete", "/TN", taskName, "/F")
	}
	if _, err := os.Stat(filepath.Join(e.unitDir(), timer)); err == nil {
		if err := e.run(ctx, "systemctl", "--user", "disable", "--now", timer); err != nil {
			return err
		}
	}
	for name := range e.units() {
		if err := os.Remove(filepath.Join(e.unitDir(), name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return e.run(ctx, "systemctl", "--user", "daemon-reload")
}

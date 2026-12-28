# Live test, phases 1 and 2

Nothing below has been run. Do the [setup](../README.md#setup) first, then work down. Record what you saw beside each box; if a step differs from "Expect", stop and keep the output. Sanitize before committing any of it: no machine names, tailnet names, addresses, tokens or real Pane output.

`PI`, `WORKER`, `REPO`, `SHA`, `BRANCH`, `RUN` and `NODE` are placeholders. `nomad` commands assume the `NOMAD_*` variables from setup step 4, on the Pi.

## Before you start

- [ ] Pane on the Pi, this PC and the worker is a release after v2.4.293 that includes remote reports. On the Pi: `runpane agent-context --command "machines save" --json`. Expect `"ok": true`. If not, stop. Undo: none.
- [ ] `tailscale serve status` on the Pi shows 443, 8091, 44301 and 8444. Undo of 8444: `sudo tailscale serve --https=8444 off`.
- [ ] `systemctl is-active nomad pane-cluster-hub` on the Pi and `systemctl is-active nomad` on the worker print `active`. Undo: `sudo systemctl disable --now pane-cluster-hub nomad`.
- [ ] `nomad node status` lists the worker as `ready`; `nomad job status -namespace=pane-cluster` lists `go-small` and `go-large`. Undo: `nomad job stop -namespace=pane-cluster -purge go-small` (and `go-large`).
- [ ] A device on the tailnet without a certificate cannot use Nomad: `curl -k https://PI_TAILNET_IP:4646/v1/nodes` from the worker fails to connect.

## Phase 1: does a lead Session own a Pane on another machine?

Run from a terminal of a lead Session on the Pi. `--repo` is a repository saved on the worker, `--revision` a full commit SHA on `--branch`.

```sh
pane-cluster prove --machine WORKER --repo REPO --agent claude --revision SHA --branch BRANCH --out prove-claude
pane-cluster prove --machine WORKER --repo REPO --agent codex  --revision SHA --branch BRANCH --out prove-codex
```

- [ ] Expect for each, in this order: `ownership verified, HEAD is SHA`, `terminal input delivered`, `reply read from the agent's screen; ...`, `exit report received`, `proof passed; pane ID in PATH is left open on WORKER`. Exit code 0.
- [ ] The Pane appears once in the Session's overview, on the worker.
- [ ] Running the same command again prints `found the pane of an earlier launch` and creates no second Pane.
- [ ] Review `prove-claude` and `prove-codex` for names before saving any as fixtures.

Undo, for each: `runpane workspace WORKER panes archive --pane PANE_ID --yes`, then delete the record file in `~/.config/pane-cluster/prove/` and the `--out` folder.

If Session context is missing, phase 1 fails: stop. `spawn` is not built until it passes.

`runpane reply` is not part of this proof (Pane gives no message ID across machines).

## Phase 2: remote tests

Use a small Go module in a Pane worktree, with the bridge registered for both clients. Ask the agent to call the tools; the replies below are the tools' text. Undo for the whole phase: discard the test edits in that worktree (`git status` first), and cancel any run still going.

### Both clients

- [ ] Claude Code: `/mcp` lists `pane-cluster` with `run`, `status`, `result`, `cancel`.
- [ ] Codex lists the same four tools, and `run` works there, which shows `env_vars` and `tool_timeout_sec` are right.
- [ ] A lead Session and a worker Pane can each run, and neither can see the other's run: `status` on it says `NOT_FOUND: run not found`.
- [ ] A second client credential gets the same `NOT_FOUND` for it.

### The verdicts

- [ ] **Uncommitted change.** Edit a test so that it logs a marker, without committing. `run` with `request_id` `live-1`, template `go`, profile `small`. Expect `run RUN queued` (or `running`), with `snapshot left out N files` if secrets-like files exist. `status` with `wait_ms` 30000 until `run RUN passed`. `result` shows `tests: N passed, 0 failed, 0 skipped` and `more: cursor log:0`; the log holds the marker.
- [ ] **Failing test.** `run RUN failed`; `result` shows the counts, `first failure: PACKAGE.TestName` and its message.
- [ ] **Broken runner.** Set `go 1.999` in `go.mod`. `run RUN infra_error`; `reason: go test exited 1 without a test result: ...`. This must read differently from the failing test.
- [ ] **16384 MB job.** Profile `large`. `run RUN passed`, and `nomad alloc status ALLOC` shows 16 GiB.
- [ ] **No capacity.** `nomad node eligibility -disable NODE`, then `run`. `status` shows `queued` and `reason: no capacity: ...`. Undo: `nomad node eligibility -enable NODE`; the run then starts.
- [ ] **One job per request.** Repeat `run` with `live-1` and unchanged files: `(existing)`, and `nomad job status -namespace=pane-cluster go-small` shows one child for it. Change a file and repeat: `REQUEST_CONFLICT: request_id was used by run RUN with different inputs`.
- [ ] **Cancel.** Run a test that sleeps 10 minutes, then `cancel`. Expect `run RUN canceling`, then `canceled` only after `docker ps` on the worker shows no runner container.
- [ ] **Time limit.** A test that sleeps 31 minutes ends `infra_error`, `tests did not finish within 30m0s`.

### Things only a real cluster can show

- [ ] **ACL policy is enough.** `journalctl -u pane-cluster-hub` has no `Permission denied` after all of the above.
- [ ] **Identity file.** A passing run shows the non-root container user can read it. A test that sleeps 20 minutes and then passes shows Nomad renewed it (it lives 15 minutes).
- [ ] **The container reaches the hub** by its tailnet name. Any passing run shows it; otherwise the reason names the download.
- [ ] **`max_run_duration`.** Register a throwaway copy of the job with `max_run_duration = "1m"` and run a 5 minute test: `reason: the run exceeded its time limit`. Undo: register `jobs/go.nomad.hcl` again (setup step 7).
- [ ] **Docker `init`.** A test that starts `sleep 3600` and passes leaves no container and no `sleep` process on the worker.
- [ ] **Image.** It builds on the worker, and a job pulls it by digest from the local registry. Undo: `docker rm -f pane-cluster-registry`.
- [ ] **Failed image pull.** Stop the registry, remove the image (`docker image rm`), run: `infra_error`, `image pull failed: ...`. Undo: start the registry and push again.
- [ ] **Out of memory.** A test that allocates past the profile's memory ends `infra_error` and says so.
- [ ] **Unreachable worker.** At the worker's own keyboard, `sudo tailscale down` during a run: `status` stays `running`, and no second job starts. Undo: `sudo tailscale up`.
- [ ] **Hub restart and crash.** During a run, `sudo systemctl restart pane-cluster-hub`, and in another `sudo systemctl kill -s SIGKILL pane-cluster-hub` (systemd restarts it). Both runs still end correctly, with one job each. A power cut is untested; try it only if you accept the risk to the Pi's storage.
- [ ] **Slow link.** `sudo tc qdisc add dev tailscale0 root tbf rate 5mbit burst 32kbit latency 400ms` on the worker, then run a snapshot near 64 MiB. It passes, and the hub's timeouts do not cut it. Undo: `sudo tc qdisc del dev tailscale0 root`.
- [ ] **Relayed link.** `tailscale ping PI` says whether the path goes through a relay (`via DERP`). If it does, check that a large snapshot still arrives: it needs about 4.5 Mbit/s.
- [ ] **tailscale serve** passes a large upload and the `Authorization` header (any run does the second).

### Bridge behavior not covered offline

- [ ] **Stop during an upload.** `kill -TERM` the bridge on Linux, and Ctrl+C one run by hand on Windows, while it uploads. It exits at once.
- [ ] **Windows symlinks and junctions.** `go test -v -run Snapshot ./internal/bridge` on Windows: see whether the symlink tests ran or skipped. In a test worktree, `mklink /J link C:\some\folder` and run: nothing under `link` is uploaded. Undo: `rmdir link` (removes the junction only).
- [ ] **Windows-only code** (credential ACL check, batch-file command line): CI runs its tests, but no one has broken it on purpose to see them fail.
- [ ] **A credential file others can read** is refused on each machine. Undo: restore its access (setup step 9).

### Cost of idle bridges

```sh
go build -o bin/ ./cmd/pane-cluster ./cmd/bridgebench
bin/bridgebench -bridge bin/pane-cluster
```

- [ ] Expect a table with rows for 1 and 10 bridges in under a minute. Record it, on the Pi and the worker, and on Windows (add `.exe`; not tried there by hand). Undo: delete `bin/`.

## Removing everything

Pi: `sudo tailscale serve --https=8444 off`; `sudo systemctl disable --now pane-cluster-hub nomad`; remove the two unit files, `/etc/pane-cluster-hub`, `/var/lib/pane-cluster-hub`, `/etc/nomad.d`, `/opt/nomad`, the binaries and the `pane-cluster` user. Worker: `sudo systemctl disable --now nomad`; `docker rm -f pane-cluster-registry`; remove the images, `/etc/nomad.d`, `/opt/nomad`. Clients: remove the MCP registration and the token file, and revoke each credential before removing the hub's data. Deleting `~/nomad-ca` and the data directory cannot be undone.

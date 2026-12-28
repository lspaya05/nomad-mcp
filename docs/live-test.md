# Live test

Nothing below has been run. Do the [setup](manual-setup.md#setup) first, then work down. Record what you saw beside each box; if a step differs from "Expect", stop and keep the output. Sanitize before committing any of it: no machine names, tailnet names, addresses, tokens or real Pane output.

Placeholders beyond the [setup's](manual-setup.md#setup):

| Placeholder | Meaning |
|---|---|
| `MACHINE` | the worker as `runpane workspace list` on the Pi names it |
| `REPO` | a repository saved in Pane on the worker |
| `SHA`, `BRANCH` | a full commit SHA of `REPO` and the branch that holds it |
| `PANE_ID` | the Pane that `prove` names in its last line |
| `RUN` | the run ID in a tool's reply |
| `NODE` | the worker's ID in `nomad node status` |
| `CHILD` | a job ID such as `go-large/dispatch-...`, from `nomad job status -namespace=pane-cluster go-large` |
| `ALLOC` | an allocation ID, from `nomad job status -namespace=pane-cluster CHILD` |

`nomad` commands run on the Pi, in `~/nomad-mcp`, after `. ~/nomad-ca/env.sh` and with the management token read into the shell (setup step 4). `docker` commands run on the worker, with `sudo`.

## Before you start

- [ ] Pane on the Pi, the worker and the Windows PC is a release after v2.4.293 that includes remote reports. On the Pi: `runpane agent-context --command "machines save" --json`. Expect `"ok": true`. If not, stop. Undo: none.
- [ ] The worker runs Pane and `runpane workspace list` on the Pi shows it (`MACHINE`), with `REPO` saved there. Setup steps 9 and 10 are done on every machine that will run a bridge. Undo: none.
- [ ] `tailscale serve status` on the Pi shows 443, 8091, 44301 and 8444. Undo of 8444: `sudo tailscale serve --https=8444 off`.
- [ ] `systemctl is-active nomad pane-cluster-hub` on the Pi and `systemctl is-active nomad` on the worker print `active`. Undo: `sudo systemctl disable --now pane-cluster-hub nomad`.
- [ ] `nomad node status` lists the worker as `ready`; `nomad job status -namespace=pane-cluster` lists `go-small` and `go-large`. Undo: `nomad job stop -namespace=pane-cluster -purge go-small` (and `go-large`).
- [ ] A Nomad client without a certificate cannot join. With no run going, on the worker and **without** `sudo`, so that it leaves the real client's cgroups alone:

```sh
mkdir /tmp/nomad-notls && cat > /tmp/nomad-notls/client.hcl <<'EOF'
name      = "no-tls-probe"
data_dir  = "/tmp/nomad-notls/data"
bind_addr = "127.0.0.1"
advertise {
  http = "127.0.0.1"
  rpc  = "127.0.0.1"
  serf = "127.0.0.1"
}
ports {
  http = 14646
  rpc  = 14647
  serf = 14648
}
client {
  enabled = true
  servers = ["PI_TAILNET_IP:4647"]
}
EOF
timeout 90 nomad agent -config /tmp/nomad-notls/client.hcl
```

  Expect its log to show it trying the server and failing (an RPC or registration error), and on the Pi `nomad node status` never lists `no-tls-probe`. If it is listed, mTLS is not in force: stop. If the probe exits before it tries the server, this check has shown nothing. It stops itself after 90 seconds. Undo: `rm -rf /tmp/nomad-notls`.

## Phase 1: does a lead Session own a Pane on another machine?

Run from a terminal of a lead Session on the Pi. `--repo` is a repository saved on the worker, `--revision` a full commit SHA on `--branch`.

```sh
pane-cluster prove --machine MACHINE --repo REPO --agent claude --revision SHA --branch BRANCH --out prove-claude
pane-cluster prove --machine MACHINE --repo REPO --agent codex  --revision SHA --branch BRANCH --out prove-codex
```

- [ ] Expect for each, in this order: `ownership verified, HEAD is SHA`, `terminal input delivered`, `reply read from the agent's screen; ...`, `exit report received`, `proof passed; pane ID in PATH is left open on MACHINE`. Exit code 0.
- [ ] The Pane appears once in the Session's overview, on the worker.
- [ ] Running the same command again prints `found the pane of an earlier launch` and creates no second Pane.
- [ ] Review `prove-claude` and `prove-codex` for names before saving any as fixtures.

Undo, for each: `runpane workspace MACHINE panes archive --pane PANE_ID --yes`, then delete the record file in `~/.config/pane-cluster/prove/` and the `--out` folder.

If Session context is missing, phase 1 fails: stop. `spawn` stays off until both pass.

`runpane reply` is not part of this proof (Pane gives no message ID across machines).

## Phase 2: remote tests

Use a small Go module in a Pane worktree on a machine set up with steps 9 and 10, with the bridge registered for both clients. Ask the agent to call the tools; the replies below are the tools' text. Undo for the whole phase: discard the test edits in that worktree (`git status` first), and cancel any run still going.

### Both clients

- [ ] Claude Code: `/mcp` lists `cluster` with `run`, `status`, `result`, `cancel`.
- [ ] Codex lists the same four tools, and `run` works there, which shows `env_vars` and `tool_timeout_sec` are right.
- [ ] A lead Session and a worker Pane can each run, and neither can see the other's run: `status` on it says `NOT_FOUND: run not found`.
- [ ] A second client credential gets the same `NOT_FOUND` for it.

### The verdicts

- [ ] **Uncommitted change.** Edit a test so that it logs a marker, without committing. `run` with `request_id` `live-1`, template `go`, profile `small`. Expect `run RUN queued` (or `running`), with `snapshot left out N files` if secrets-like files exist. `status` with `wait_ms` 30000 until `run RUN passed`. `result` shows `tests: N passed, 0 failed, 0 skipped` and `more: cursor log:0`; the log holds the marker.
- [ ] **Failing test.** `run RUN failed`; `result` shows the counts, `first failure: PACKAGE.TestName` and its message.
- [ ] **Broken runner.** Set `go 1.999` in `go.mod`. `run RUN infra_error`; `reason: go test exited 1 without a test result: ...`. This must read differently from the failing test.
- [ ] **16384 MB job.** Profile `large`. `run RUN passed`, and `nomad alloc status -namespace=pane-cluster ALLOC` shows 16 GiB.
- [ ] **No capacity.** `nomad node eligibility -disable NODE`, then `run`. `status` shows `queued` and `reason: no capacity: ...`. Undo: `nomad node eligibility -enable NODE`; the run then starts.
- [ ] **One job per request.** Repeat `run` with `live-1` and unchanged files: `(existing)`, and `nomad job status -namespace=pane-cluster go-small` shows one child for it. Change a file and repeat: `REQUEST_CONFLICT: request_id was used by run RUN with different inputs`.
- [ ] **Cancel.** Run a test that sleeps 10 minutes, then `cancel`. Expect `run RUN canceling`, then `canceled` only after `docker ps` on the worker shows no runner container.
- [ ] **Time limit.** A test that sleeps 31 minutes ends `infra_error`, `tests did not finish within 30m0s`.

### Things only a real cluster can show

- [ ] **ACL policy is enough.** `journalctl -u pane-cluster-hub` has no `Permission denied` after all of the above.
- [ ] **Identity file.** A passing run shows the non-root container user can read it. A test that sleeps 20 minutes and then passes shows Nomad renewed it (it lives 15 minutes).
- [ ] **The container reaches the hub** by its tailnet name. Any passing run shows it; otherwise the reason names the download.
- [ ] **`max_run_duration`.** Register a throwaway copy of the job with `max_run_duration = "1m"` and run a 5 minute test: `reason: the run exceeded its time limit`. The copy: `sed 's/max_run_duration = "45m"/max_run_duration = "1m"/' jobs/go.nomad.hcl > /tmp/short.nomad.hcl`, set `IMAGE` as in setup step 7, then `nomad job run -var profile=small -var image="$IMAGE" /tmp/short.nomad.hcl`. Undo: register `jobs/go.nomad.hcl` again (step 7) and `rm /tmp/short.nomad.hcl`.
- [ ] **Docker `init`.** A test that starts `sleep 3600` and passes leaves no container and no `sleep` process on the worker.
- [ ] **Image.** It builds on the worker, and a job pulls it by digest from the local registry. Undo: none needed.
- [ ] **Failed image pull.** `sudo docker stop pane-cluster-registry`, then `sudo docker image rm -f $(sudo docker image inspect --format '{{.Id}}' 127.0.0.1:5000/pane-cluster/go-runner)`, and run: `infra_error`, `image pull failed: ...`. Undo: `sudo docker start pane-cluster-registry`; the next run pulls the image again.
- [ ] **Out of memory.** A test that allocates past the profile's memory ends `infra_error` and says so.
- [ ] **Unreachable worker.** At the worker's own keyboard, `sudo tailscale down` during a run: `status` stays `running`, and no second job starts. Undo: `sudo tailscale up`.
- [ ] **Hub restart and crash.** During a run, `sudo systemctl restart pane-cluster-hub`, and in another `sudo systemctl kill -s SIGKILL pane-cluster-hub` (systemd restarts it). Both runs still end correctly, with one job each. A power cut is untested; try it only if you accept the risk to the Pi's storage.
- [ ] **Slow link.** The snapshot travels from the Pi, and `tc` slows only what a machine sends, so run it on the Pi. **It also slows every other tailnet service on the Pi, Pane included, until removed.** `sudo tc qdisc add dev tailscale0 root tbf rate 5mbit burst 32kbit latency 400ms`. In the test worktree, `head -c 60000000 /dev/urandom > big.bin`, then run. It passes after about two minutes of download, and the hub's timeouts do not cut it. Undo: `sudo tc qdisc del dev tailscale0 root` and `rm big.bin`.
- [ ] **Relayed link.** `tailscale ping PI_NAME.TAILNET.ts.net`, run on the worker, says whether the path goes through a relay (`via DERP`). If it does, check that a large snapshot still arrives: it needs about 4.5 Mbit/s.
- [ ] **tailscale serve** passes a large upload and the `Authorization` header (any run does the second).

### Bridge behavior not covered offline

- [ ] **Stop during an upload.** With a `big.bin` as above in the worktree of the bridge you stop (away from the Pi, so the upload takes a while), `kill -TERM` the bridge on Linux, and Ctrl+C one run by hand on Windows, while it uploads. It exits at once. Undo: `rm big.bin`.
- [ ] **Windows symlinks and junctions.** In a clone on Windows, `go test -v -run Snapshot ./internal/bridge`: see whether `TestSnapshotExcludesLinks` ran or skipped. If Windows blocks the test binary, leave this open. In a test worktree, `cmd /c mklink /J link C:\some\folder` and run: nothing under `link` is uploaded. Undo: `cmd /c rmdir link` (removes the junction only).
- [ ] **Windows-only code** (credential ACL check, batch-file command line): CI runs its tests, but no one has broken it on purpose to see them fail.
- [ ] **A credential file others can read** is refused on each machine: `chmod 644 ~/.config/pane-cluster/token`, or in PowerShell `icacls "$env:USERPROFILE\.config\pane-cluster\token" /grant "*S-1-1-0:R"`, then restart the agent. Undo: `chmod 600`, or `icacls ... /remove "*S-1-1-0"`.

### Cost of idle bridges

- [ ] Build and run `bridgebench` as in the [Benchmark](manual-setup.md#benchmark), on the Pi, the worker and Windows (not tried there by hand). Expect a table with rows for 1 and 10 bridges in under a minute. Record it. Undo: delete `bin/bench`.

## Phase 4: packaging and updates

Needs the signing key and two published releases, `v0.1.0` and `v0.2.0` (see [Releases](manual-setup.md#releases)). Use a test client credential. Keep a copy of `~/.claude.json` and `~/.codex/config.toml` from before.

- [ ] **Release workflow.** It creates a draft with six programs and `manifest.json`, and your rebuild of the same commit gives an identical manifest. Undo: delete the draft.
- [ ] **First install,** on the Linux worker and the Windows PC: `release verify` passes, `install` asks for the token, both clients list `cluster`, a `run` works. `diff` against your copies shows only the `cluster` entry (or the old `pane-cluster` one replaced); Pane's entry and Pane's tools still work. Undo: `pane-cluster uninstall`.
- [ ] **Install again.** No file under the [listed places](manual-setup.md#first-install) changes.
- [ ] **Smart App Control** on the Windows PC: note whether the unsigned programs run at all.
- [ ] **Scheduled update.** Pin `v0.2.0` with a tab running `v0.1.0`. Within the hour (`systemctl --user list-timers`, or Task Scheduler) `hosts` shows `v0.2.0`; the old tab still answers `status`, a new tab runs `v0.2.0`.
- [ ] **Rollback.** `pane-cluster rollback`, then wait for a check: it stays on `v0.1.0`.
- [ ] **Tampered download.** Point a pin at a wrong digest: `update` refuses and nothing changes. Undo: pin the right one.
- [ ] **Power cut during an update** is tested only with a killed process. Try it only if you accept the risk.
- [ ] **Hub upgrade.** With an older bridge still running, upgrade the hub: the bridge keeps working, `hosts` marks it, and `hub.db.v1.bak` exists if the schema changed.
- [ ] **Uninstall** with a tab open keeps that version; after closing it, a second run leaves only the `*.pane-cluster.bak` files.

## Two-line setup

Needs a published release, with the runner image public, and machines where the setup above was **not** done: `hub` refuses a Nomad it did not install. The programs it runs are only tested against fakes, so expect to find wrong flags or output formats here.

- [ ] **First line, on the Pi.** It lists what it will create and asks once, at the terminal although the script is on stdin. It ends with two lines to paste, and `sudo pane-cluster-hub doctor` shows only `ok`. `tailscale serve status` shows 443, 8091 and 44301 unchanged, and Pane still works. Note whether `nomad acl bootstrap` took the token file, and whether the Pi reached its own name on 8444 to join itself.
- [ ] **Refusals.** With Nomad installed by hand, HTTPS off in the tailnet, or another route on 8444, it stops, says why and changes nothing.
- [ ] **Run the first line again.** It changes nothing.
- [ ] **Second line, on the Linux worker.** It asks for your password, offers Docker if missing, shows the memory kept for Pane, and `nomad node status` on the Pi lists the worker `ready`. After a new login, `pane-cluster doctor` shows only `ok`. A `run` passes, which shows the job pulled the image from `ghcr.io` and the container reached the Pi.
- [ ] **A code works once** and not after 15 minutes: paste the line again, and an old one.
- [ ] **Windows,** from the PowerShell line: it installs, offers to join as a client when the code is a worker's, and `pane-cluster doctor` works in a new window. Note what Smart App Control does.
- [ ] **Updates** run while you are logged out on the Pi (`systemctl --user list-timers`).
- [ ] **Certificates:** with the clock of a test hub set 11 months ahead, `doctor` warns on the Pi and the worker, a `run` reply says so, the setup line renews the hub and `invite --worker` renews the worker.
- [ ] **Hub upgrade:** with a second release out, the setup line copies the database while the hub runs, the hub and jobs move to it, clients keep working, and the older line is refused. Cut it off once (Ctrl-C, then again with a reboot): a hub keeps running and the same line finishes.
- [ ] **Uninstall** on the worker, then on the Pi: services, the 8444 route and the programs are gone, other routes and Docker stay, and the history and certificates stay until you say otherwise.

## Phase 3: spawn

Only after both phase 1 proofs passed, and after [turning spawn on](manual-setup.md#turning-spawn-on). Run from a lead Session on the Pi. Use a throwaway task and branch. Undo for the whole phase: `cancel` any run, archive the worker's proof Panes, set `enabled` to `false` and restart the hub, and `nomad job stop -namespace=pane-cluster -purge reserve-small` (and `reserve-large`).

- [ ] The lead's `/mcp` lists `spawn`; a worker Pane's does not. With `enabled` false, neither does.
- [ ] `spawn` for `codex`, then for `claude`: `status` reaches `step: sent` with `host`, `pane` and `tab`, one Pane appears in **All machines** and in the Session's overview at the right commit, and the agent has the task once. A task of several lines with quotes and `%` arrives unchanged, from a lead on Linux and, if you have one, on Windows.
- [ ] A commit only on a pushed branch that the worker's clone does not have yet starts there too.
- [ ] `nomad alloc status` of the reservation shows the profile's memory, and no network.
- [ ] The agent reports done: `status` shows `passed` and the reservation job is dead. The same for `failed`.
- [ ] `cancel` on a busy agent: `panels close --force` closes that tab only, its processes are gone (`pgrep -af` for the agent on the worker), the worktree stays, and only then does the reservation end.
- [ ] Close a worker's tab by hand: the run ends `infra_error` and the reservation ends.
- [ ] **Exit test.** Kill the lead's bridge right after `spawn` answers, while the worktree is being set up. Restart the agent: no second Pane appears. Either the same Pane gets the task once, or (it never joined the Session) its tab is closed without a task and the run ends `infra_error`. Note which, and whether killing the bridge also ended its `runpane` call.
- [ ] `nomad node drain -enable -yes NODE` under a live worker: `status` says `reservation lost`, the worker keeps running, no second job starts. `cancel` releases it and the node stays drained. Undo: `nomad node drain -disable NODE`.
- [ ] `nomad job stop` the reservation's child under a live worker: the node turns ineligible (`nomad node status`) and turns eligible again once the worker ends. This also shows the node token is enough.
- [ ] `tailscale down` on the worker during a run: nothing is created or closed. After `up`, the run carries on. Do the same, then `cancel`, then `spawn release` to see the operator's way out.

- [ ] **On a hub that setup made,** [turn spawn on](manual-setup.md#on-a-hub-that-setup-made). `nomad node meta apply` marks the worker so that a reservation is placed there, and the mark is still in `nomad node status -verbose` after the worker reboots. Then run the setup line again, and later the line of a newer release: spawn stays on, and the drop-in's `ExecStart` still matches the new unit.

Only Pane's source (v2.4.294) says the following, and `spawn` relies on each:

- [ ] A Pane on another machine joins the Session only when `panes create` returns with its `paneId`. When making the worktree outlasts the create timeout (set a short `--timeout-ms` by hand on a large repository), the answer has no `paneId`, `panes list` shows it under `lateCreations` as `pending`, and the Pane never appears in `sessions overview`.
- [ ] A setup script that outlasts the create timeout still answers with `paneId`, `agentTab: pending` and an association, and the task arrives once the tab exists.
- [ ] While setup runs, `panels list` says `agentTab: pending`. Afterwards the agent's tab has `openedBy: {source: agent}`, and a tab you open in the app with the same agent has none and gets no task.
- [ ] `sessions overview` lists a member on an unreachable machine as `unreachable`, and each tab's `report` under `panels`.
- [ ] After restarting Pane on the worker, `panels list` shows the agent's tab with `initialized: false`; the run stays. Resuming it shows `initialized: true`.
- [ ] After the agent quits to its shell without a report, `panels list` shows `initialized: true, running: false` and the run ends.
- [ ] A tab paused by Pane has a `paused` mark and the run stays.
- [ ] A Pane whose agent cannot start says `agentTab: failed` in `panels list`, and the run ends.
- [ ] After `panels close --force` answers, check how long the agent's processes live on (`pgrep -af`).

## Removing everything

**Deleting `~/nomad-ca` and the hub's data directory cannot be undone.**

This lists what setup creates. **Skip anything that existed before it**, such as a Nomad already installed with its `/etc/nomad.d` and `/opt/nomad`, a `nomad.service` of your own, a clone at `~/nomad-mcp`, Docker or an image you already had.

1. Each client that used `pane-cluster install`: run `pane-cluster uninstall` (by the launcher's full path). One set up by hand: `claude mcp remove --scope user cluster`, remove the `[mcp_servers.cluster]` block from `~/.codex/config.toml`, and delete the `pane-cluster` binary (`/usr/local/bin/pane-cluster` on Linux) and the `.config/pane-cluster` folder in your home folder.
2. Pi, for each credential: `sudo -u pane-cluster pane-cluster-hub client revoke -data /var/lib/pane-cluster-hub CLIENT_NAME`.
3. Pi:

```sh
sudo tailscale serve --https=8444 off
sudo systemctl disable --now pane-cluster-hub nomad
sudo rm /etc/systemd/system/pane-cluster-hub.service /etc/systemd/system/nomad.service
sudo systemctl daemon-reload
sudo rm -rf /etc/pane-cluster-hub /var/lib/pane-cluster-hub /etc/nomad.d /opt/nomad
sudo rm /usr/local/bin/pane-cluster-hub /usr/local/bin/pane-cluster /usr/local/bin/nomad
sudo userdel pane-cluster            # also covers the spawn node token, removed with /etc/pane-cluster-hub
rm -rf ~/nomad-ca ~/nomad-mcp
```

4. Worker:

```sh
sudo systemctl disable --now nomad
sudo rm /etc/systemd/system/nomad.service && sudo systemctl daemon-reload
sudo rm -rf /etc/nomad.d /opt/nomad
sudo rm /usr/local/bin/nomad
sudo docker rm -fv pane-cluster-registry        # -v removes its stored images too
sudo docker network rm pane-registry
sudo docker image rm -f $(sudo docker images -q 127.0.0.1:5000/pane-cluster/go-runner)
sudo docker image rm registry:3.1.5@sha256:b16f50434f3fc0f545c4b340b166b0d80f229c027859729bff1407396d006586
sudo docker image rm golang:1.26.12-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe   # "No such image" is fine
rm -rf ~/nomad-mcp
```

If you changed `dns` in `/etc/docker/daemon.json`, put the file back as it was and restart Docker (setup step 6 says what that does). Docker, `unzip` and the build cache stay; `sudo docker builder prune` clears the cache, other builds' included. Delete the management token from your password manager.

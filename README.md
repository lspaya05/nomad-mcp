# Pane Cluster MCP

Run tests from a [Pane](https://github.com/greenfield-inc/Pane) worktree on your other machines through HashiCorp Nomad, from Claude Code or Codex.

**Status: not yet run on real machines.** The code is tested offline, with a fake Nomad and a fake `go` command in one process. None of the setup below has been carried out on a Pi, a worker or a tailnet. In particular, unverified: the Nomad configuration and ACL policy, the runner image build, the identity file inside the container, the container reaching the hub's tailnet name, `tailscale serve`, and both MCP clients. [docs/live-test.md](docs/live-test.md) is the checklist for finding out.

## How it works

| Piece | Where | What it does |
|---|---|---|
| `pane-cluster bridge` | beside each agent | MCP tools `run`, `status`, `result`, `cancel`, and [`spawn`](#spawn) when it is on; archives the worktree |
| `pane-cluster-hub` | the Pi | records runs, dispatches Nomad jobs, keeps snapshots and results |
| Nomad server | the Pi | schedules |
| Nomad client, Docker | the Linux worker | runs the runner image |

A run tests tracked files and untracked files that Git does not ignore, **including uncommitted edits**. Left out: symlinks, submodules and files that look like secrets (`.env` and `*.env`, `*.pem`, `*.key`, credential files and so on; `.env.example` and the like stay). The reply gives only a count of them. **A repository whose tests need such a file as a fixture runs without it.**

Tested code has ordinary network access from the worker, your tailnet included. Per-client credentials are what protect the hub from it.

## Setup

[Removing everything](docs/live-test.md#removing-everything) undoes all of it. Steps that need root use `sudo` and are marked **(root)**.

The Pi is ARM64 Debian 13. Tailscale already serves ports 443, 8091 and 44301 there; this uses 8444 and leaves those alone. Its memory cgroup controller is off, which is fine for a server and not for a worker.

Placeholders, to replace in commands and config files. Keep real values out of this repository.

| Placeholder | Meaning |
|---|---|
| `PI_TAILNET_IP`, `WORKER_TAILNET_IP` | `tailscale ip -4` on each machine |
| `PI_NAME.TAILNET.ts.net` | the Pi's DNS name, from `tailscale status --json` (MagicDNS on) |
| `PI`, `WORKER` | how you reach each machine with `ssh` and `scp`, such as `user@name` |
| `GOSSIP_KEY` | made in step 4 |
| `DIGEST` | the runner image's digest, printed in step 6 |
| `CLIENT_NAME` | your name for one bridge's credential, made in step 9 |

### 1. Get the code and build

On the Pi and on the worker, clone this repository to `~/nomad-mcp` (`git clone https://github.com/lspaya05/nomad-mcp ~/nomad-mcp && mkdir ~/nomad-mcp/bin`). The configs and job files come from there.

On a machine with Go 1.26, in a clone of this repository:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bin/arm64/pane-cluster-hub ./cmd/hub
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bin/arm64/pane-cluster ./cmd/pane-cluster
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/amd64/pane-cluster ./cmd/pane-cluster
scp bin/arm64/pane-cluster-hub bin/arm64/pane-cluster PI:nomad-mcp/bin/
scp bin/amd64/pane-cluster WORKER:nomad-mcp/bin/     # an ARM64 worker takes bin/arm64/pane-cluster
```

### 2. Install Nomad 2.1.1 (Pi and worker)

```sh
ARCH=arm64   # amd64 on an x86 worker
curl -fsSLO https://releases.hashicorp.com/nomad/2.1.1/nomad_2.1.1_linux_$ARCH.zip
curl -fsSLO https://releases.hashicorp.com/nomad/2.1.1/nomad_2.1.1_SHA256SUMS
sha256sum --ignore-missing -c nomad_2.1.1_SHA256SUMS
sudo apt-get install -y unzip                                                        # (root)
sudo unzip nomad_2.1.1_linux_$ARCH.zip nomad -d /usr/local/bin                       # (root)
sudo install -d -m 755 /etc/nomad.d/tls && sudo install -d -m 700 /opt/nomad/data    # (root)
rm nomad_2.1.1_linux_$ARCH.zip nomad_2.1.1_SHA256SUMS
```

### 3. Certificates

On the Pi:

```sh
(umask 077 && mkdir ~/nomad-ca) && cd ~/nomad-ca
nomad tls ca create
nomad tls cert create -server -region global -additional-ipaddress PI_TAILNET_IP
nomad tls cert create -client -region global
nomad tls cert create -cli -region global
sudo install -m 644 nomad-agent-ca.pem global-server-nomad.pem /etc/nomad.d/tls/   # (root)
sudo install -m 600 global-server-nomad-key.pem /etc/nomad.d/tls/                  # (root)
scp nomad-agent-ca.pem global-client-nomad.pem global-client-nomad-key.pem WORKER:
```

Then on the worker, in the home folder:

```sh
sudo install -m 644 nomad-agent-ca.pem global-client-nomad.pem /etc/nomad.d/tls/   # (root)
sudo install -m 600 global-client-nomad-key.pem /etc/nomad.d/tls/                  # (root)
rm nomad-agent-ca.pem global-client-nomad.pem global-client-nomad-key.pem
```

The CA key never leaves `~/nomad-ca`.

**These certificates stop working after 365 days** (the CA after 5 years), and then nothing connects. `openssl x509 -enddate -noout -in ~/nomad-ca/global-server-nomad.pem` shows when. To reissue, on the Pi keep the CA, remove the rest and make them again:

```sh
cd ~/nomad-ca && rm global-*-nomad.pem global-*-nomad-key.pem
```

Then repeat the three `cert create` commands and the copy commands above, the `cli.pem` and `cli-key.pem` installs of step 8, and run `sudo systemctl restart nomad` on both machines and `sudo systemctl restart pane-cluster-hub` on the Pi **(root)**.

### 4. Nomad server (Pi)

```sh
cd ~/nomad-mcp
nomad operator gossip keyring generate                                    # this is GOSSIP_KEY
sudo install -m 600 deploy/nomad-server.hcl /etc/nomad.d/nomad.hcl        # (root)
sudoedit /etc/nomad.d/nomad.hcl                                           # fill in PI_TAILNET_IP and GOSSIP_KEY (root)
sudo install -m 644 deploy/nomad.service /etc/systemd/system/             # (root)
sudo systemctl daemon-reload && sudo systemctl enable --now nomad         # (root)
```

Bootstrap ACLs, once:

```sh
cat > ~/nomad-ca/env.sh <<'EOF'
export NOMAD_ADDR=https://127.0.0.1:4646
export NOMAD_CACERT=$HOME/nomad-ca/nomad-agent-ca.pem
export NOMAD_CLIENT_CERT=$HOME/nomad-ca/global-cli-nomad.pem
export NOMAD_CLIENT_KEY=$HOME/nomad-ca/global-cli-nomad-key.pem
EOF
. ~/nomad-ca/env.sh
(umask 077 && nomad acl bootstrap > ~/nomad-ca/bootstrap.txt)
cat ~/nomad-ca/bootstrap.txt
```

The `Secret ID` shown is the management token, which can do anything to the cluster. **Store it in your password manager now**, then delete the file and clear the screen, so that nothing running as you on the Pi, agents included, finds it later:

```sh
rm ~/nomad-ca/bootstrap.txt && clear
```

**Give the token to a shell** with this line, run on its own (pasted with other lines, it would take the next one as the token). Paste the token at the prompt; it is not shown and does not reach the shell history:

```sh
read -rsp 'Nomad management token: ' NOMAD_TOKEN && export NOMAD_TOKEN && echo
```

Any later shell on the Pi that uses `nomad` needs `. ~/nomad-ca/env.sh` and then that line. `unset NOMAD_TOKEN` or close the shell when you are done.

### 5. Namespace and policy (Pi)

In the shell that has the management token (step 4):

```sh
cd ~/nomad-mcp
nomad namespace apply pane-cluster
nomad acl policy apply pane-cluster-hub jobs/pane-cluster.policy.hcl
(umask 077 && nomad acl token create -name=pane-cluster-hub -policy=pane-cluster-hub -type=client \
  | awk '/^Secret ID/ {print $4}' > ~/nomad-ca/hub.token)
```

The name `pane-cluster` is fixed in `jobs/`. `-nomad-namespace` changes it for the hub; change the two files in `jobs/` to match.

### 6. Worker: Docker, Nomad client and the runner image

The worker needs the memory cgroup controller: `grep -w memory /sys/fs/cgroup/cgroup.controllers`.

1. Install Docker Engine from Docker's or your distribution's packages **(root)**.
2. Configure and start the Nomad client. `client.reserved` in the file keeps memory free for Pane: Nomad places jobs only in what is left. The `large` profile asks for 16384 MB, so with 8192 reserved the worker needs more than 24 GB of RAM.

```sh
cd ~/nomad-mcp
sudo install -m 600 deploy/nomad-client.hcl /etc/nomad.d/nomad.hcl        # (root)
sudoedit /etc/nomad.d/nomad.hcl                                           # PI_TAILNET_IP, WORKER_TAILNET_IP (root)
sudo install -m 644 deploy/nomad.service /etc/systemd/system/             # (root)
sudo systemctl daemon-reload && sudo systemctl enable --now nomad         # (root)
```

3. Build the image into a local registry. The job names its image by digest, which needs a registry; nothing is published. The registry has no password, so it listens on the worker's loopback and sits on its own Docker network, away from the one job containers use.

```sh
sudo docker network create pane-registry                                                        # (root)
sudo docker run -d --restart=always --name pane-cluster-registry --network pane-registry \
  -p 127.0.0.1:5000:5000 \
  registry:3.1.5@sha256:b16f50434f3fc0f545c4b340b166b0d80f229c027859729bff1407396d006586        # (root)
sudo docker build -f images/go-runner/Dockerfile -t 127.0.0.1:5000/pane-cluster/go-runner .     # (root)
sudo docker push 127.0.0.1:5000/pane-cluster/go-runner                                          # (root)
sudo docker image inspect --format '{{index .RepoDigests 0}}' 127.0.0.1:5000/pane-cluster/go-runner  # (root)
```

The last command prints `127.0.0.1:5000/pane-cluster/go-runner@sha256:DIGEST`. Note the digest.

4. Check that a container can resolve the Pi's name, which the runner needs:

```sh
sudo docker run --rm --entrypoint nslookup 127.0.0.1:5000/pane-cluster/go-runner PI_NAME.TAILNET.ts.net   # (root)
```

It should print an address starting with `100.` **under `Name:`**. The `Server:` and `Address:` lines at the top are the DNS server asked, not the answer. If there is none, Docker is probably using your upstream DNS servers in place of Tailscale's (common with systemd-resolved). Add `"dns": ["100.100.100.100"]` to the object in `/etc/docker/daemon.json` (create the file as `{"dns": ["100.100.100.100"]}` if there is none), run `sudo systemctl restart docker` and check again **(root)**. This fix is untested. Know three effects first:

- Restarting Docker stops the containers running on the worker; those without a restart policy stay stopped.
- The setting changes DNS for every container on the worker that does not set its own, not only test runs.
- If the file already had a `dns` key, note its value before you change it: undoing means putting that back, and removing the key only if you added it. Restart Docker after either.

5. On the Pi, in a shell with the management token (step 4), `nomad node status` should show the worker as `ready`.

### 7. Register the jobs (Pi)

In a shell with the management token (step 4):

```sh
cd ~/nomad-mcp && . ~/nomad-ca/env.sh
IMAGE='127.0.0.1:5000/pane-cluster/go-runner@sha256:DIGEST'
nomad job run -var profile=small -var image="$IMAGE" jobs/go.nomad.hcl
nomad job run -var profile=large -var image="$IMAGE" jobs/go.nomad.hcl
nomad job status -namespace=pane-cluster      # go-small and go-large
```

Run these again after you rebuild the image.

### 8. Hub (Pi)

```sh
cd ~/nomad-mcp
sudo useradd --system --no-create-home --shell /usr/sbin/nologin pane-cluster                 # (root)
sudo install -m 755 bin/pane-cluster-hub /usr/local/bin/                                      # (root)
sudo install -d -m 755 /etc/pane-cluster-hub                                                  # (root)
sudo install -o pane-cluster -m 600 ~/nomad-ca/hub.token /etc/pane-cluster-hub/nomad.token    # (root)
sudo install -m 644 ~/nomad-ca/nomad-agent-ca.pem /etc/pane-cluster-hub/ca.pem                # (root)
sudo install -m 644 ~/nomad-ca/global-cli-nomad.pem /etc/pane-cluster-hub/cli.pem             # (root)
sudo install -o pane-cluster -m 600 ~/nomad-ca/global-cli-nomad-key.pem /etc/pane-cluster-hub/cli-key.pem   # (root)
rm ~/nomad-ca/hub.token
sudo install -d -o pane-cluster -g pane-cluster -m 700 /var/lib/pane-cluster-hub              # (root)
sudo install -o pane-cluster -m 600 deploy/policy.json /var/lib/pane-cluster-hub/policy.json  # (root)
sudo install -m 644 deploy/pane-cluster-hub.service /etc/systemd/system/                      # (root)
sudoedit /etc/systemd/system/pane-cluster-hub.service      # set PI_NAME.TAILNET.ts.net (root)
sudo systemctl daemon-reload && sudo systemctl enable --now pane-cluster-hub                  # (root)
journalctl -u pane-cluster-hub -n 20      # msg=listening addr=127.0.0.1:8780
```

The hub refuses to start and names the setting when one is missing, or when the token or key can be read by others. It takes no secret as an argument.

Publish it on the tailnet only:

```sh
sudo tailscale serve --bg --https=8444 http://127.0.0.1:8780   # (root)
tailscale serve status      # 443, 8091 and 44301 are unchanged
```

Undo with `sudo tailscale serve --https=8444 off`. Do not use `tailscale serve reset`: it removes the other routes too.

### 9. One credential per client

Being on the tailnet is never enough. Each machine that runs a bridge gets its own credential, with a `CLIENT_NAME` of lowercase letters, digits and `-`. A name is never reused, and `client revoke` also cancels the client's runs.

For the bridge on the Pi itself:

```sh
(umask 077; f=~/.config/pane-cluster/token; mkdir -p ~/.config/pane-cluster
 if [ -e "$f" ]; then echo "$f exists and is left as it is"
 elif t=$(sudo -u pane-cluster pane-cluster-hub client add -data /var/lib/pane-cluster-hub CLIENT_NAME); then
   printf '%s\n' "$t" > "$f"
 fi)   # (root)
```

Neither this nor the commands below replace a token file. To change a credential, delete the file first and use a new `CLIENT_NAME`.

For another machine, run `sudo -u pane-cluster pane-cluster-hub client add -data /var/lib/pane-cluster-hub CLIENT_NAME` on the Pi **(root)**. It prints the token once. Save it on that machine, readable only by you:

```sh
(umask 077; set -C; mkdir -p ~/.config/pane-cluster && cat > ~/.config/pane-cluster/token)   # Linux: paste, Enter, Ctrl+D
```

```powershell
$dir = "$env:USERPROFILE\.config\pane-cluster"; New-Item -ItemType Directory -Force $dir | Out-Null
if (-not (Test-Path "$dir\token")) { Set-Content "$dir\token" (Read-Host "token") -Encoding ascii }     # paste, Enter
icacls "$dir\token" /inheritance:r /grant:r "$($env:USERNAME):F"
```

### 10. Register the bridge

On each machine where an agent runs, put the binary in place.

- Pi and Linux worker: `cd ~/nomad-mcp && sudo install -m 755 bin/pane-cluster /usr/local/bin/` **(root)**
- Windows: in a clone of this repository, `go build -o "$env:USERPROFILE\.config\pane-cluster\pane-cluster.exe" ./cmd/pane-cluster`

Claude Code, which passes its whole environment on:

```sh
claude mcp add --scope user pane-cluster -- /usr/local/bin/pane-cluster bridge \
  --hub https://PI_NAME.TAILNET.ts.net:8444 --credential-file "$HOME/.config/pane-cluster/token"
```

On Windows, in PowerShell (the quotes around `--` keep PowerShell from taking it):

```powershell
$dir = "$env:USERPROFILE\.config\pane-cluster"
claude mcp add --scope user pane-cluster '--' "$dir\pane-cluster.exe" bridge --hub https://PI_NAME.TAILNET.ts.net:8444 --credential-file "$dir\token"
```

Codex passes only the variables it is told to. Add [deploy/codex-config.toml](deploy/codex-config.toml) to `~/.codex/config.toml` and set the name and both paths. Keep the paths in single quotes: in double quotes a Windows path is invalid TOML, and Codex then loads none of the file. Its `env_vars` list is `PANE_ORCHESTRATION_SESSION_ID`, `PANE_SESSION_ID`, `PANE_PANEL_ID`, `PANE_SESSION_DIR`, `PANE_WORKSPACE_PATH` and `PANE_RUNPANE_BIN`.

The bridge runs only inside Pane: a run belongs to the client credential plus the lead Session, or the Pane of a worker.

## Spawn

`spawn` starts one Pane with a new agent on a Pane worker, for independent work, while Nomad holds the profile's memory for it. **It is off by default, and nothing about it has run on real machines.** It builds on phases 1 and 2, which have not run on real machines either. Turn it on only after `pane-cluster prove` has passed for both `claude` and `codex` ([docs/live-test.md](docs/live-test.md)).

Only a lead Session has the tool: `spawn(request_id, agent, repo, revision, task, profile)`. `status` gives the host, Pane and tab, `cancel` closes that tab and keeps the worktree, and there is no `result` to read: the work is in the Pane.

| What happens | Effect |
|---|---|
| The agent runs `runpane report --state done` or `failed` | The run ends `passed` or `failed` and the capacity is released. The Pane stays open. |
| The agent quits to its shell without a report, or the tab or Pane is closed | `infra_error`, capacity released. |
| The agent never reports and keeps running | The capacity stays held until you `cancel` or close the tab. |
| Pane on the worker restarts | The capacity stays held: the tab has not ended and can be resumed. Resume it, or `cancel`. A Pane restart during worktree setup means the agent never starts: archive the Pane, and the run ends. |
| No bridge claims the reservation within 60 s | `infra_error`. There is no second reservation. |
| The Pane fails a check (wrong commit, not in this Session) | Its tab is closed without the task; `infra_error`. |
| The bridge dies | The run is frozen. A bridge of the same lead Session and credential takes over after 30 s. Nothing is created or sent twice. |
| The create answer is lost, or making the worktree (not running its setup script) outlasts Pane's create timeout of two minutes | The Pane never joins the Session, so it gets no task: its tab is closed and the run ends `infra_error`. A new `request_id` starts over. |
| Worktree setup is slow | The task is sent once the agent has its tab, however long setup takes. |
| You open another tab with the same agent in the Pane | It is never given the task or closed. |
| The agent's tab is closed before the bridge has seen it, or two tabs could be it | Nothing is touched and the capacity stays held. Archive the Pane to release it. |
| Whether the task arrived is unknown | It is never sent again. `status` says so; check the Pane. |
| The reservation is lost under a live worker | The node takes no new work until that worker is gone. Nothing replaces it. |

**Which tab is the worker.** The create answer names it. When setup is still running it cannot, and the bridge then takes the one tab marked as opened by an agent. An agent that you ask to open a tab with the same agent in that Pane leaves the same mark.

**"Released" means the tab is gone, not that every process is.** Pane reaps a closed tab's processes after `panels close` has answered, and no `runpane` command shows when it has.

**One window stays open.** A bridge checks its claim just before it asks Pane to create the Pane. If the machine then sleeps or hangs for over ten minutes before the request reaches Pane, another bridge ends the run first and the Pane appears afterwards, without a task or a reservation. Archive it.

**Only the lead's bridge watches.** While no lead Session tab is running, a finished worker keeps its capacity.

The task text is stored on the hub (its database is readable only by the hub's user) until it is sent or the run ends, and is never sent to Nomad or logged. It reaches the agent's terminal, so it is in that Pane's scrollback.

### Turning it on

1. Push the commit you want the worker to start from, unless the worker's clone already has it.
2. On the worker, add `meta { pane_worker = "true" }` to the `client` block of `/etc/nomad.d/nomad.hcl` (see [deploy/nomad-client.hcl](deploy/nomad-client.hcl)) and restart Nomad **(root)**.
3. Register the reservation jobs, in the shell of setup step 7:

```sh
nomad job run -var profile=small -var image="$IMAGE" jobs/reserve.nomad.hcl
nomad job run -var profile=large -var image="$IMAGE" jobs/reserve.nomad.hcl
```

4. Create the node token. **It can drain and purge every node**: Nomad has no smaller permission for making one node ineligible, which the hub does when a worker loses its reservation.

```sh
nomad acl policy apply pane-cluster-hub-node jobs/pane-cluster-node.policy.hcl
(umask 077 && nomad acl token create -name=pane-cluster-hub-node -policy=pane-cluster-hub-node -type=client \
  | awk '/^Secret ID/ {print $4}' > ~/nomad-ca/node.token)
sudo install -o pane-cluster -m 600 ~/nomad-ca/node.token /etc/pane-cluster-hub/nomad-node.token   # (root)
rm ~/nomad-ca/node.token
```

5. In `/var/lib/pane-cluster-hub/policy.json`, map each Pane worker's node ID (`nomad node status -verbose`) to its name in `runpane workspace list` (no spaces):

```json
"spawn": {"enabled": true, "nodes": {"NODE_ID": "MACHINE"}, "max_per_client": 1}
```

6. Add `-nomad-node-token-file /etc/pane-cluster-hub/nomad-node.token` to the service's `ExecStart`, then `sudo systemctl daemon-reload && sudo systemctl restart pane-cluster-hub` **(root)**. Restart the lead's agent so that its bridge offers the tool.

To turn it off, set `enabled` to `false` and restart the hub. No Pane is created after that: a run still waiting for one ends, or stays `pending` until you cancel it. Runs that already have a Pane carry on and finish.

The hub gives a node back once the run that lost its reservation there ends. It cannot tell your own `nomad node eligibility -disable` from its own, so it would undo yours: **use `nomad node drain` to keep a node out**, which it respects. While the run is unfinished it also excludes the node again if you re-enable it; ending the run (`cancel`, or `spawn release`) is what lifts that.

### A worker that cannot be reached

`cancel` stays `canceling` until the terminal's exit is verified. If the machine will not come back, or a client was revoked, check that no worker runs and release the run on the Pi **(root)**:

```sh
sudo -u pane-cluster pane-cluster-hub spawn release -data /var/lib/pane-cluster-hub RUN_ID
```

### Host headroom

A reservation only counts memory in Nomad's books. **Nothing limits what Pane, the agent and its builds really use**; a worker can use more than its profile and starve the test runs beside it, or the desktop. Keep `client.reserved` at least as large as Pane and the desktop need without a worker, and pick the profile for what the worker itself needs. `max_per_client` bounds workers per lead credential, not per machine.

### Windows

Workers are Linux only, with the Docker driver. Nomad's memory accounting does not depend on the driver, so a Windows worker needs a driver that can keep an idle process on a Windows client (`raw_exec`, which runs it unisolated as the Nomad user and must be enabled, or Docker with Windows containers, which Windows Home lacks), a Windows variant of the reservation job, and a way for the hub to choose it. None of that is built or tried.

## Limits

- The largest snapshot, 64 MiB, needs about 4.5 Mbit/s between the Pi and the worker: the runner gives each download 2 minutes. The bridge’s upload must finish within 5 minutes. Check the speed when Tailscale relays the connection.
- A worker cut off from the hub for more than about 3 minutes after the tests loses the result.
- Snapshots are limited per client. Logs and reports are bounded per run and by retention. Run records are never deleted.
- One hub per data directory.
- Only Go (`go test ./...`), with a 30 minute limit.

## Benchmark

Memory, startup time and idle CPU of 1 and 10 idle bridges, in under a minute, on Linux or Windows. With Go, in a clone of this repository:

```sh
go build -o bin/bench/ ./cmd/pane-cluster ./cmd/bridgebench
bin/bench/bridgebench -bridge bin/bench/pane-cluster        # -n 1 for one bridge only
```

On Windows add `.exe` to the two binaries. For a Linux machine without Go, build with `GOOS` and `GOARCH` set as in step 1 and copy both files over. Memory is the resident size, so it counts the shared binary pages in every process.

## Development

See [AGENTS.md](AGENTS.md).

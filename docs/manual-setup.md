# Manual setup and operation

Every step by hand, for people who want to see or control each one. The [README](../README.md#setup) has the two-line setup, which will do steps 1 to 10 for you once a release exists.

**None of this has been carried out on real machines.** The code is tested offline, with a fake Nomad and a fake `go` command in one process. In particular, unverified: the Nomad configuration and ACL policy, the runner image build, the identity file inside the container, the container reaching the hub's tailnet name, `tailscale serve`, and both MCP clients. [live-test.md](live-test.md) is the checklist for finding out. No release has been published and no signing key exists, so [install and update](#install-and-update) refuse to run for now; the steps from source do not need them.

- [Setup](#setup), steps 1 to 10
- [Spawn](#spawn), off by default
- [Install and update](#install-and-update)
- [Releases](#releases) and the signing key
- [Upgrading the hub](#upgrading-the-hub)
- [Limits](#limits)
- [Benchmark](#benchmark)

"The Pi" is the always-on machine that runs the Nomad server and the hub. "The worker" is the Linux machine that runs the tests.

## Setup

[Removing everything](live-test.md#removing-everything) undoes all of it. Steps that need root use `sudo` and are marked **(root)**.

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

**If `pane-cluster-hub setup` made your hub, skip to this:** run the setup line again (or `sudo pane-cluster-hub setup`) from 30 days before expiry, or any time after it, and it renews the hub's certificates and restarts Nomad and the hub. A line from a newer release renews them as part of the upgrade. A worker gets a new certificate, also after its old one has expired, from `sudo pane-cluster-hub invite --worker` and the line that prints. Every `doctor` warns from 30 days before, and so does the reply to `run`. The rest of this section is for a hub set up by hand.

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

Once a signed release exists, use [install](#install-and-update) instead of this step: it places the binary, stores the token and registers both clients. What follows is the manual way from source. The server name is `cluster`; this guide used to say `pane-cluster`, which `install` replaces.

On each machine where an agent runs, put the binary in place.

- Pi and Linux worker: `cd ~/nomad-mcp && sudo install -m 755 bin/pane-cluster /usr/local/bin/` **(root)**
- Windows: in a clone of this repository, `go build -o "$env:USERPROFILE\.config\pane-cluster\pane-cluster.exe" ./cmd/pane-cluster`

Claude Code, which passes its whole environment on:

```sh
claude mcp add --scope user cluster -- /usr/local/bin/pane-cluster bridge \
  --hub https://PI_NAME.TAILNET.ts.net:8444 --credential-file "$HOME/.config/pane-cluster/token"
```

On Windows, in PowerShell (the quotes around `--` keep PowerShell from taking it):

```powershell
$dir = "$env:USERPROFILE\.config\pane-cluster"
claude mcp add --scope user cluster '--' "$dir\pane-cluster.exe" bridge --hub https://PI_NAME.TAILNET.ts.net:8444 --credential-file "$dir\token"
```

Codex passes only the variables it is told to. Add [deploy/codex-config.toml](../deploy/codex-config.toml) to `~/.codex/config.toml` and set the name and both paths. Keep the paths in single quotes: in double quotes a Windows path is invalid TOML, and Codex then loads none of the file. Its `env_vars` list is `PANE_ORCHESTRATION_SESSION_ID`, `PANE_SESSION_ID`, `PANE_PANEL_ID`, `PANE_SESSION_DIR`, `PANE_WORKSPACE_PATH` and `PANE_RUNPANE_BIN`.

The bridge runs only inside Pane: a run belongs to the client credential plus the lead Session, or the Pane of a worker.

## Spawn

`spawn` starts one Pane with a new agent on a Pane worker, for independent work, while Nomad holds the profile's memory for it. **It is off by default, and nothing about it has run on real machines.** It builds on phases 1 and 2, which have not run on real machines either. Turn it on only after `pane-cluster prove` has passed for both `claude` and `codex` ([docs/live-test.md](live-test.md)).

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

### Turning spawn on

The numbered steps are for a hub set up by hand. If `pane-cluster-hub setup` made yours, read [the next part](#on-a-hub-that-setup-made) instead.

1. Push the commit you want the worker to start from, unless the worker's clone already has it.
2. On the worker, add `meta { pane_worker = "true" }` to the `client` block of `/etc/nomad.d/nomad.hcl` (see [deploy/nomad-client.hcl](../deploy/nomad-client.hcl)) and restart Nomad **(root)**.
3. Register the reservation jobs, in the shell of [setup step 7](#7-register-the-jobs-pi):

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

### On a hub that setup made

Setup leaves spawn off and creates no node token. The hub's files and the worker's `nomad.hcl` belong to setup and `join`, which refuse to go on when one was edited, so none of them is edited here. All of this runs on the Pi, in a clone of this repository, as root:

```sh
sudo -s                                                                  # (root)
CA=/var/lib/pane-cluster-root/ca
export NOMAD_ADDR=https://127.0.0.1:4646 NOMAD_CACERT=$CA/nomad-agent-ca.pem \
  NOMAD_CLIENT_CERT=$CA/global-cli-nomad.pem NOMAD_CLIENT_KEY=$CA/global-cli-nomad-key.pem \
  NOMAD_TOKEN=$(cat /var/lib/pane-cluster-root/management.token)

# Mark each Pane worker. NODE_ID is the full ID.
nomad node status -verbose
nomad node meta apply -node-id NODE_ID pane_worker=true

# The reservation jobs, with the image the test jobs use.
IMAGE=$(nomad job inspect -namespace=pane-cluster go-small | grep -o 'ghcr\.io/[^"]*@sha256:[0-9a-f]\{64\}' | head -n 1)
nomad job run -var profile=small -var image="$IMAGE" jobs/reserve.nomad.hcl
nomad job run -var profile=large -var image="$IMAGE" jobs/reserve.nomad.hcl

# The node token. It can drain and purge every node.
nomad acl policy apply pane-cluster-hub-node jobs/pane-cluster-node.policy.hcl
(umask 077 && nomad acl token create -name=pane-cluster-hub-node -policy=pane-cluster-hub-node -type=client \
  | awk '/^Secret ID/ {print $4}' > /etc/pane-cluster-hub/nomad-node.token)
chown pane-cluster /etc/pane-cluster-hub/nomad-node.token
```

Then set `spawn` in `/var/lib/pane-cluster-hub/policy.json` as in step 5 above; setup writes that file only when it is missing. Give the service the token with a drop-in, not by editing its unit: run `systemctl edit pane-cluster-hub` and enter an empty `ExecStart=`, then the whole `ExecStart` that `systemctl cat pane-cluster-hub` shows, with `-nomad-node-token-file /etc/pane-cluster-hub/nomad-node.token` added. Then `systemctl restart pane-cluster-hub`.

**Running the setup line again, or upgrading, leaves spawn on:** the policy, the token, the drop-in and the workers' mark are not setup's. But the drop-in's `ExecStart` replaces setup's, so after an upgrade compare the two in `systemctl cat pane-cluster-hub` and carry over anything that changed. The reservation jobs keep their old image until you register them again. If you edit the unit file or a worker's `nomad.hcl` instead, spawn also stays on, but an upgrade of the hub, or a certificate renewal of that worker, stops and names the file.

`pane-cluster-hub uninstall` does not remove the drop-in, and without `--delete-data` it keeps the policy and the node token, so a later setup starts with spawn on again. With `--delete-data` the token is deleted, and a later hub does not start while the drop-in names it. In both cases remove the drop-in yourself: `rm -r /etc/systemd/system/pane-cluster-hub.service.d`.

### A worker that cannot be reached

`cancel` stays `canceling` until the terminal's exit is verified. If the machine will not come back, or a client was revoked, check that no worker runs and release the run on the Pi **(root)**:

```sh
sudo -u pane-cluster pane-cluster-hub spawn release -data /var/lib/pane-cluster-hub RUN_ID
```

### Host headroom

A reservation only counts memory in Nomad's books. **Nothing limits what Pane, the agent and its builds really use**; a worker can use more than its profile and starve the test runs beside it, or the desktop. Keep `client.reserved` at least as large as Pane and the desktop need without a worker, and pick the profile for what the worker itself needs. `max_per_client` bounds workers per lead credential, not per machine.

### Windows

Workers are Linux only, with the Docker driver. Nomad's memory accounting does not depend on the driver, so a Windows worker needs a driver that can keep an idle process on a Windows client (`raw_exec`, which runs it unisolated as the Nomad user and must be enabled, or Docker with Windows containers, which Windows Home lacks), a Windows variant of the reservation job, and a way for the hub to choose it. None of that is built or tried.

## Install and update

This needs a published release and a build that holds its public key. Neither exists yet. Everything here is tested offline only.

### First install

The [two lines in the README](../README.md#setup) run `install.sh` or `install.ps1` from the latest release. Each downloads one program, compares it with the SHA-256 written into the script when the release was built, and runs it. The program then checks the signed manifest against its built-in key, and its own bytes against the manifest, before it changes anything or spends a code. **Nothing checks the script itself: that first step trusts GitHub over HTTPS.**

What they run, if you want to read about it first:

| Command | Does |
|---|---|
| `pane-cluster-hub setup` | steps 2 to 8 and 10 on the Pi, after listing what it will create and asking once. It refuses, changing nothing, if there is a Nomad it did not install, port 8444 is in use, or the tailnet has HTTPS certificates off. Running it again continues after a failure |
| `pane-cluster-hub invite [--worker]` | makes a client credential, and for a worker its Nomad certificate, and prints a line with a code that works once, within 15 minutes |
| `pane-cluster join CODE` | installs and registers the bridge and turns on updates; for a worker also sets up Docker (asking first) and the Nomad client, keeping a quarter of the memory (4 to 8 GB) for Pane |

The runner image comes from GitHub's registry by the digest in the signed manifest, not from a registry on the worker. `hub` puts the CA key and the management token in `/var/lib/pane-cluster-root`, which only root reads. The certificates last a year; [renewing them](#3-certificates) is running the setup line again for the hub, and `invite --worker` for a worker. A file or service that setup did not write, or that was changed since, is never overwritten or removed. **Removing a worker does not revoke its certificate**: until it expires, a copy of its key could join Nomad again from your tailnet.

`pane-cluster uninstall` and `sudo pane-cluster-hub uninstall` undo them. An uninstall that keeps the run history and certificates keeps the hub program too, so that `sudo pane-cluster-hub uninstall --delete-data` can delete them later. Docker and the runner image stay.

#### Checking the release yourself

To run nothing that you have not verified, skip the scripts. First do [step 9](#9-one-credential-per-client) on the Pi (`client add`); `install` asks for the token it prints and stores it. Download into one empty folder, from the release: `manifest.json`, `manifest.json.sig` and the `pane-cluster_OS_ARCH` file for this machine.

**Check the download before running it.** The program verifies the release with its own built-in key, which says nothing about a program someone else gave you. In a clone of this repository, with the public key you keep:

```sh
go run ./cmd/release verify -dir FOLDER -public-key PUBLIC_KEY
```

It prints `checked NAME` for each program: the one you are about to run must be among them.

Then, in that folder:

```sh
chmod +x pane-cluster_linux_amd64        # Linux
./pane-cluster_linux_amd64 install --hub https://PI_NAME.TAILNET.ts.net:8444 --schedule
```

```powershell
.\pane-cluster_windows_arm64.exe install --hub https://PI_NAME.TAILNET.ts.net:8444 --schedule
```

Paste the token at the prompt (or pipe it in; it is never an argument). Close Claude Code first: it rewrites its settings file while running, and `install` stops if the file changes under it.

`install` does this, and running it again changes nothing:

| What | Linux | Windows |
|---|---|---|
| versions and launcher | `~/.local/share/pane-cluster/` | `%LOCALAPPDATA%\pane-cluster\` |
| token, readable only by you | `~/.config/pane-cluster/token` | the same under `%USERPROFILE%` |
| `cluster` server, Claude Code | `~/.claude.json` | the same |
| `cluster` server, Codex | `~/.codex/config.toml` | the same |
| skill | `~/.claude/skills/pane-cluster/`, `~/.agents/skills/pane-cluster/` | the same |
| `--schedule` | systemd user timer `pane-cluster-update` | scheduled task `pane-cluster-update` |

`CLAUDE_CONFIG_DIR`, `CODEX_HOME` and `XDG_DATA_HOME` are followed. A client is registered only if it is there. In its config only the `cluster` entry changes (and an old `pane-cluster` entry that runs this bridge is replaced); the rest stays byte for byte, and the previous file is kept beside it as `*.pane-cluster.bak`. A file that cannot be parsed, or a `cluster` server that is something else, stops the install before it writes anything. Settings you add to our entry and edits to the skill survive.

Then restart the agents. The launcher starts whichever version is current, so client configs never change again.

With `--schedule`, the check runs hourly. On Linux a user timer runs only while you are logged in, unless you `loginctl enable-linger`, which a headless machine needs. On Windows it runs only while you are logged on, and may flash a console window.

### Pinning and updating

The Pi decides which version each client runs. Nothing moves until you pin:

```sh
sudo -u pane-cluster pane-cluster-hub pin set -data /var/lib/pane-cluster-hub CLIENT_NAME v0.2.0 MANIFEST_SHA256   # (root)
sudo -u pane-cluster pane-cluster-hub hosts -data /var/lib/pane-cluster-hub                                        # (root)
```

`MANIFEST_SHA256` is what `release sign` printed (or `sha256sum manifest.json`). `hosts` lists each client with its pinned and installed version and marks it stale when they differ, when it has never called, or when a bridge with an older protocol called in the last 7 days. `pin clear` removes a pin.

On the host, `pane-cluster update` (run it by the launcher's full path, which `install` prints) asks for the pin, downloads that release, checks the signature, the pinned digest, the size and hash, the platform and the protocol, runs the new program once, and switches the launcher in one rename. Running tabs keep their version, which stays on disk while they run; the previous version is kept too. A downgrade happens only if the pin says so. An offline host catches up at its next check.

`pane-cluster rollback` goes back to the previous version. `update` then leaves it there until the pin names another version.

`pane-cluster uninstall` removes the schedule, our config entries, the unchanged skill files, the token if `install` stored it, and the programs. A version that a tab is running stays; close the tabs and run it again. The `*.pane-cluster.bak` files stay.

**Windows binaries have no Authenticode signature**, so Smart App Control or SmartScreen may block them; `install` and `update` then fail when they try the new program, and the old version stays. There is no supported way around this yet. Leave the protection on and use another machine.

## Releases

A release is the binaries for Linux ARM64 and x64 and Windows x64 and ARM64 (the hub: Linux only), `manifest.json` with the version, protocol, sizes and SHA-256 of each, and `manifest.json.sig`. The signature is made **offline**: the private key never reaches GitHub.

### The signing key

Do this once, on a machine you trust, to a file outside any repository:

```sh
go run ./cmd/release keygen -key /path/outside/the/repo/pane-cluster-signing.key
```

It prints the public key. Put that in `publicKeys` in `internal/release/release.go` through a pull request. Keep the key file on encrypted or removable storage, with a second copy somewhere safe such as your password manager. Without it you cannot release; anyone with it can sign releases.

**Rotating it:** make a new key, add its public key to `publicKeys` beside the old one, and release that signed with the **old** key. Once every host runs it, sign with the new key. Remove the old public key only when no host keeps a version signed with it, two releases later, or rollback to that version is refused.

**If it is stolen,** remove its public key, make a new one, and install the new release by hand on every host, checking it first as above: the installed programs still trust the old key. Until then the hub's pinned digest is what stops a forged release.

### Making a release

1. On GitHub: Actions → Release → Run workflow, with a version such as `v0.1.0`. It pushes the runner image to `ghcr.io` and creates a **draft** with the unsigned files. A new GitHub package can be private: make `pane-cluster-go-runner` public once, or workers cannot pull it.
2. Rebuild the same commit yourself and compare. The builds are reproducible, so with the same Go version the manifest is identical:

```sh
git checkout COMMIT
IMAGE=$(gh release download v0.1.0 -p manifest.json -O - | jq -er .runner_image)
GOTOOLCHAIN=go1.26.12 go run ./cmd/release build -version v0.1.0 -runner-image "$IMAGE" -out dist
for f in manifest.json install.sh install.ps1; do
  gh release download v0.1.0 -p $f -O - | diff - dist/$f
done
```

If `diff` prints anything, do not sign. The runner image is the one thing you cannot rebuild to the same digest: your signature vouches for what the workflow built. `IMAGE` must start with `ghcr.io/lspaya05/pane-cluster-go-runner@sha256:`.

3. Sign your own build's manifest, which is the same bytes, and publish:

```sh
go run ./cmd/release sign -key /path/to/pane-cluster-signing.key -dir dist
gh release upload v0.1.0 dist/manifest.json.sig
gh release edit v0.1.0 --draft=false
```

4. [Upgrade the hub](#upgrading-the-hub), then pin hosts.

## Upgrading the hub

**If `pane-cluster-hub setup` made your hub, paste the [setup line](../README.md#setup) again once a newer release is out.** It asks, copies the database to `/var/lib/pane-cluster-root/before-VERSION` while the hub runs, replaces the program, the units and the test jobs, and restarts the hub last. Certificates, tokens, clients, run history and the Nomad server's config stay as they are; it says so when the new release would have written another config. If it fails or is cut off, a hub keeps running, a failure says whether it is the old or the new one, and pasting the same line again finishes. If the new hub does not stay running, it says so and does not put the old one back, because the new one may have changed the database. A line from a release older than one already begun is refused; to go back, follow [Going back](#going-back). The commands below the next section are for a hub set up by hand.

### Going back

For a hub that setup made. **This puts the database back as it was before the upgrade: runs, clients and invites recorded since are lost.** It does not work if the newer release also moved Nomad to another version. Set the two versions, then paste the rest as one command: it stops at the first step that fails.

```sh
NEW=v0.2.0   # the release the hub moved to
OLD=v0.1.0   # the release to go back to
sudo test -f /var/lib/pane-cluster-root/before-$NEW/hub.db &&
sudo systemctl stop pane-cluster-hub &&
sudo rm -f /var/lib/pane-cluster-hub/hub.db-wal /var/lib/pane-cluster-hub/hub.db-shm &&
sudo install -m 600 -o pane-cluster -g pane-cluster /var/lib/pane-cluster-root/before-$NEW/hub.db /var/lib/pane-cluster-hub/hub.db &&
sudo sed -i "s/\"version\": \"$NEW\"/\"version\": \"$OLD\"/" /var/lib/pane-cluster-root/setup.json &&
curl -fsSL https://github.com/lspaya05/nomad-mcp/releases/download/$OLD/install.sh | sh -s -- hub
```

The last line is the older release's setup line, which puts its program, units and jobs back and starts the hub. If it fails, paste that line again.

**Upgrade the hub first.** It accepts its own protocol version and the one before (a bridge that sends none counts as version 1), so older bridges keep working while you update the hosts. A client outside that range gets `PROTOCOL_UNSUPPORTED`. Before a hub upgrade that drops a protocol, `hosts` must show no host that still needs it.

A new hub that changes the database first copies it to `hub.db.vN.bak` in the data directory (`N` is the old schema version). Take your own copy too, with the hub stopped:

```sh
sudo systemctl stop pane-cluster-hub                                                                  # (root)
sudo cp -a /var/lib/pane-cluster-hub /var/lib/pane-cluster-hub.before-upgrade                         # (root)
sudo install -m 755 pane-cluster-hub_linux_arm64 /usr/local/bin/pane-cluster-hub                      # (root)
sudo systemctl start pane-cluster-hub                                                                 # (root)
```

An older hub refuses a newer database. To go back, stop the hub, put the old binary in place, restore that copy (or `hub.db.vN.bak` as `hub.db`, deleting `hub.db-wal` and `hub.db-shm`) and start it. Runs recorded since are lost.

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

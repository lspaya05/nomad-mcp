# Pane Cluster MCP

Run tests from a [Pane](https://github.com/greenfield-inc/Pane) worktree on your other machines through HashiCorp Nomad, from Claude Code or Codex.

**Status: not yet run on real machines.** The code is tested offline, with a fake Nomad and a fake `go` command in one process. None of the setup below has been carried out on a Pi, a worker or a tailnet. In particular, unverified: the Nomad configuration and ACL policy, the runner image build, the identity file inside the container, the container reaching the hub's tailnet name, `tailscale serve`, and both MCP clients. [docs/live-test.md](docs/live-test.md) is the checklist for finding out.

## How it works

| Piece | Where | What it does |
|---|---|---|
| `pane-cluster bridge` | beside each agent | MCP tools `run`, `status`, `result`, `cancel`; archives the worktree |
| `pane-cluster-hub` | the Pi | records runs, dispatches Nomad jobs, keeps snapshots and results |
| Nomad server | the Pi | schedules |
| Nomad client, Docker | the Linux worker | runs the runner image |

A run tests tracked files and untracked files that Git does not ignore, **including uncommitted edits**. Left out: symlinks, submodules and files that look like secrets (`.env` and `*.env`, `*.pem`, `*.key`, credential files and so on; `.env.example` and the like stay). The reply gives only a count of them. **A repository whose tests need such a file as a fixture runs without it.**

Tested code has ordinary network access from the worker, your tailnet included. Per-client credentials are what protect the hub from it.

## Setup

Placeholders: `PI_TAILNET_IP` and `WORKER_TAILNET_IP` (`tailscale ip -4`), `PI_NAME.TAILNET.ts.net` (the Pi's DNS name in `tailscale status --json`). Keep real names out of this repository.

Steps marked **(root)** need `sudo`.

The Pi is ARM64 Debian 13. Tailscale already serves ports 443, 8091 and 44301 there; this uses 8444 and leaves those alone. Its memory cgroup controller is off, which is fine for a server and not for a worker.

### 1. Build

On any machine with Go 1.26, from this repository:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bin/pane-cluster-hub ./cmd/hub
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bin/pane-cluster ./cmd/pane-cluster
```

Copy both to the Pi, with the `jobs/` and `deploy/` folders.

### 2. Install Nomad 2.1.1 (Pi and worker)

```sh
ARCH=arm64   # amd64 on an x86 worker
curl -fsSLO https://releases.hashicorp.com/nomad/2.1.1/nomad_2.1.1_linux_$ARCH.zip
curl -fsSLO https://releases.hashicorp.com/nomad/2.1.1/nomad_2.1.1_SHA256SUMS
sha256sum --ignore-missing -c nomad_2.1.1_SHA256SUMS
sudo unzip nomad_2.1.1_linux_$ARCH.zip nomad -d /usr/local/bin           # (root)
sudo install -d -m 755 /etc/nomad.d/tls && sudo install -d -m 700 /opt/nomad/data   # (root)
```

### 3. Certificates (on the Pi)

```sh
(umask 077 && mkdir ~/nomad-ca) && cd ~/nomad-ca
nomad tls ca create
nomad tls cert create -server -region global -additional-ipaddress PI_TAILNET_IP
nomad tls cert create -client -region global
nomad tls cert create -cli -region global
sudo install -m 644 nomad-agent-ca.pem global-server-nomad.pem /etc/nomad.d/tls/   # (root)
sudo install -m 600 global-server-nomad-key.pem /etc/nomad.d/tls/                  # (root)
```

Copy `nomad-agent-ca.pem`, `global-client-nomad.pem` and `global-client-nomad-key.pem` to the worker's `/etc/nomad.d/tls/` over an encrypted channel (for example `tailscale file cp`), with mode 600 for the key **(root)**. The CA key never leaves `~/nomad-ca`.

### 4. Nomad server (Pi)

1. Put [deploy/nomad-server.hcl](deploy/nomad-server.hcl) at `/etc/nomad.d/nomad.hcl`, mode 600, and fill in the address and a gossip key from `nomad operator gossip keyring generate` **(root)**.
2. Put [deploy/nomad.service](deploy/nomad.service) at `/etc/systemd/system/nomad.service`, then `sudo systemctl daemon-reload && sudo systemctl enable --now nomad` **(root)**.
3. Bootstrap ACLs, once. In a shell you keep for the rest of the Pi setup:

```sh
cd ~/nomad-ca
export NOMAD_ADDR=https://127.0.0.1:4646 NOMAD_CACERT=$PWD/nomad-agent-ca.pem \
  NOMAD_CLIENT_CERT=$PWD/global-cli-nomad.pem NOMAD_CLIENT_KEY=$PWD/global-cli-nomad-key.pem
(umask 077 && nomad acl bootstrap > bootstrap.txt)
export NOMAD_TOKEN=$(awk '/^Secret ID/ {print $4}' bootstrap.txt)
```

`bootstrap.txt` holds the management token. Move it somewhere safe when you are done.

### 5. Namespace and policy (Pi)

From the folder that holds `jobs/`:

```sh
nomad namespace apply pane-cluster
nomad acl policy apply pane-cluster-hub jobs/pane-cluster.policy.hcl
(umask 077 && nomad acl token create -name=pane-cluster-hub -policy=pane-cluster-hub -type=client \
  | awk '/^Secret ID/ {print $4}' > ~/nomad-ca/hub.token)
```

The name `pane-cluster` is fixed in `jobs/`. `-nomad-namespace` changes it for the hub; change the two files in `jobs/` to match.

### 6. Worker: Docker, Nomad client and the runner image

The worker needs the memory cgroup controller: `grep -w memory /sys/fs/cgroup/cgroup.controllers`.

1. Install Docker Engine from Docker's or your distribution's packages **(root)**.
2. Put [deploy/nomad-client.hcl](deploy/nomad-client.hcl) at `/etc/nomad.d/nomad.hcl` and fill in both addresses **(root)**. `client.reserved` keeps memory free for Pane: Nomad places jobs only in what is left. The `large` profile asks for 16384 MB, so with 8192 reserved the worker needs more than 24 GB of RAM.
3. Install [deploy/nomad.service](deploy/nomad.service) and `sudo systemctl enable --now nomad` **(root)**.
4. In a clone of this repository, build the image into a registry that only this machine can reach. The job names its image by digest, which needs a registry; nothing is published.

```sh
docker run -d --restart=always --name pane-cluster-registry -p 127.0.0.1:5000:5000 registry:2   # (root)
docker build -f images/go-runner/Dockerfile -t 127.0.0.1:5000/pane-cluster/go-runner .          # (root)
docker push 127.0.0.1:5000/pane-cluster/go-runner                                               # (root)
docker image inspect --format '{{index .RepoDigests 0}}' 127.0.0.1:5000/pane-cluster/go-runner  # (root)
```

The last command prints `127.0.0.1:5000/pane-cluster/go-runner@sha256:...`. Docker commands need root unless your user is in the `docker` group, which amounts to the same.

On the Pi, `nomad node status` should show the worker as `ready`.

### 7. Register the jobs (Pi)

With the management token from step 4 and the digest from step 6:

```sh
IMAGE='127.0.0.1:5000/pane-cluster/go-runner@sha256:DIGEST'
nomad job run -var profile=small -var image="$IMAGE" jobs/go.nomad.hcl
nomad job run -var profile=large -var image="$IMAGE" jobs/go.nomad.hcl
nomad job status -namespace=pane-cluster      # go-small and go-large
```

Run these again after you rebuild the image.

### 8. Hub (Pi)

```sh
sudo useradd --system --no-create-home --shell /usr/sbin/nologin pane-cluster                 # (root)
sudo install -m 755 bin/pane-cluster-hub /usr/local/bin/                                      # (root)
sudo install -d -m 755 /etc/pane-cluster-hub                                                  # (root)
cd ~/nomad-ca
sudo install -o pane-cluster -m 600 hub.token /etc/pane-cluster-hub/nomad.token               # (root)
sudo install -m 644 nomad-agent-ca.pem /etc/pane-cluster-hub/ca.pem                           # (root)
sudo install -m 644 global-cli-nomad.pem /etc/pane-cluster-hub/cli.pem                        # (root)
sudo install -o pane-cluster -m 600 global-cli-nomad-key.pem /etc/pane-cluster-hub/cli-key.pem   # (root)
cd -
sudo install -d -o pane-cluster -g pane-cluster -m 700 /var/lib/pane-cluster-hub              # (root)
sudo install -o pane-cluster -m 600 deploy/policy.json /var/lib/pane-cluster-hub/policy.json  # (root)
rm ~/nomad-ca/hub.token
```

Put [deploy/pane-cluster-hub.service](deploy/pane-cluster-hub.service) at `/etc/systemd/system/`, set the tailnet name in it, then **(root)**:

```sh
sudo systemctl daemon-reload && sudo systemctl enable --now pane-cluster-hub
journalctl -u pane-cluster-hub -n 20      # msg=listening addr=127.0.0.1:8780
```

The hub refuses to start and names the setting when one is missing, or when the token or key can be read by others. It takes no secret as an argument.

Publish it on the tailnet only **(root)**:

```sh
sudo tailscale serve --bg --https=8444 http://127.0.0.1:8780
tailscale serve status      # 443, 8091 and 44301 are unchanged
```

Undo with `sudo tailscale serve --https=8444 off`. Do not use `tailscale serve reset`: it removes the other routes too.

### 9. One credential per client

Being on the tailnet is never enough. On the Pi, once for each machine that runs a bridge, with a name of lowercase letters, digits and `-` **(root)**:

```sh
sudo -u pane-cluster pane-cluster-hub client add -data /var/lib/pane-cluster-hub CLIENT_NAME
```

It prints the token once. Save it on that machine in a file only you can read: `chmod 600 FILE`, or on Windows `icacls FILE /inheritance:r /grant:r "%USERNAME%:F"`. A name is never reused. `client revoke` also cancels the client's runs.

### 10. Register the bridge

Install `pane-cluster` where the agent runs (on the Pi: `sudo install -m 755 bin/pane-cluster /usr/local/bin/` **(root)**).

Claude Code, which passes its whole environment on:

```sh
claude mcp add --scope user pane-cluster -- /usr/local/bin/pane-cluster bridge \
  --hub https://PI_NAME.TAILNET.ts.net:8444 --credential-file /home/USER/.config/pane-cluster/token
```

Codex passes only the variables it is told to. Add [deploy/codex-config.toml](deploy/codex-config.toml) to `~/.codex/config.toml`; its `env_vars` list is `PANE_ORCHESTRATION_SESSION_ID`, `PANE_SESSION_ID`, `PANE_PANEL_ID`, `PANE_SESSION_DIR`, `PANE_WORKSPACE_PATH` and `PANE_RUNPANE_BIN`.

The bridge runs only inside Pane: a run belongs to the client credential plus the lead Session, or the Pane of a worker.

## Limits

- The largest snapshot, 64 MiB, needs about 4.5 Mbit/s between the Pi and the worker: the runner gives each download 2 minutes. The bridge’s upload must finish within 5 minutes. Check the speed when Tailscale relays the connection.
- A worker cut off from the hub for more than about 3 minutes after the tests loses the result.
- Snapshots are limited per client. Logs and reports are bounded per run and by retention. Run records are never deleted.
- One hub per data directory.
- Only Go (`go test ./...`), with a 30 minute limit.

## Benchmark

Memory, startup time and idle CPU of 1 and 10 idle bridges, in under a minute, on Linux or Windows:

```sh
go build -o bin/ ./cmd/pane-cluster ./cmd/bridgebench
bin/bridgebench -bridge bin/pane-cluster            # -n 1 for one bridge only
```

On Windows add `.exe` to the two binaries. Memory is the resident size, so it counts the shared binary pages in every process.

## Development

See [AGENTS.md](AGENTS.md).

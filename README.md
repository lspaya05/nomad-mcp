# Pane Cluster MCP

Lets Claude Code or Codex, working in [Pane](https://github.com/greenfield-inc/Pane), run your Go tests on another of your computers.

> **Not ready to use yet.** The code is tested offline only; nothing has run on real machines. No release is published, so the [setup](#setup) lines below do not work yet.

## Why

Several agents in parallel worktrees, each running the full test suite, are too much for one laptop. If you have a stronger machine at home, the tests can run there while the agents stay where they are.

For example: you have three agents open on a laptop and a Linux desktop in the next room. One agent has changed the parser and not committed anything. You say "run the tests on the cluster". It sends its worktree as it is, the desktop runs `go test ./...` in a container, and the agent gets this back:

```text
run r-5f0c2a9e41d87b36c0e2f49a7d1b8e63 failed
tests: 412 passed, 1 failed, 0 skipped
...
```

The name and output of the first failing test follow. The agent fixes it and runs again. Nothing was pushed, and the laptop stayed free.

## How it works

```mermaid
flowchart LR
  A["Your computer<br/>agent in Pane + bridge"] -- "worktree snapshot" --> H["Always-on machine, such as a Pi<br/>hub + Nomad server"]
  H -- "job" --> W["Linux worker<br/>go test in a container"]
  W -- "result and log" --> H
  H -- "short reply" --> A
```

- The **bridge** is a small MCP server beside each agent. It packs the worktree and talks to the hub.
- The **hub** records each run and keeps its log and result.
- [Nomad](https://developer.hashicorp.com/nomad), a job scheduler, starts the test container on a worker with enough free memory. Setup installs it; you do not need to know it.

The agent gets four tools: `run`, `status`, `result` and `cancel`.

## Features

- **Tests what you have now**, uncommitted and new files included. Files that Git ignores stay behind.
- **Leaves out likely secrets.** It goes by file name: `.env`, `*.pem`, `*.key` and similar are not sent, so a test that needs one runs without it. Symlinks and submodules are left out too.
- **Short replies.** Each is at most 2 KB: counts and the first failure. The agent pages through the full log or JUnit report only if it needs to.
- **Failed tests and broken machines look different.** `failed` means a test failed or the code did not build; `infra_error` means the tests gave no trustworthy answer.
- **Safe to retry.** Repeating a request with unchanged files returns the same run instead of starting another.
- **Queues work.** Each computer has up to 2 runs active at once; more wait. A run asks for 4 GB or 16 GB of memory.
- **Stays in your tailnet.** The hub is not on the public internet, and each computer has its own credential that you can revoke.

In review, not merged yet:

- **Signed updates** ([#7](https://github.com/lspaya05/nomad-mcp/pull/7)). The hub decides which version each computer runs.
- **`spawn`** ([#6](https://github.com/lspaya05/nomad-mcp/pull/6)). Starts a new agent in a Pane on another machine. Off by default.

Limits: only Go, with a 30 minute limit per run and 64 MiB per compressed snapshot. The container has no C compiler. Tested code can reach your network from the worker, so run only code you trust. [More limits](docs/manual-setup.md#limits).

## What you need

- An always-on Linux machine for the hub. A Raspberry Pi is enough.
- A Linux computer to run the tests, with more than 4 GB of memory to spare, or 16 GB for large runs.
- [Tailscale](https://tailscale.com) signed in on each machine.
- Pane with Claude Code or Codex wherever agents run: Linux or Windows. There is no macOS build.

## Setup

**1. On the always-on machine:**

```sh
curl -fsSL https://github.com/lspaya05/nomad-mcp/releases/latest/download/install.sh | sh -s -- hub
```

It shows what it will change, asks once, sets everything up and prints the line for step 2.

**2. On the computer that will run the tests, paste that line.** It looks like this:

```sh
curl -fsSL https://github.com/lspaya05/nomad-mcp/releases/latest/download/install.sh | sh -s -- join CODE
```

Both steps also register Claude Code and Codex if they are on that machine, and ask for your password where they need root.

The first download trusts GitHub over HTTPS: the script checks the program it fetches against a hash written into it, and that program checks the signed release, but nothing checks the script. To check a signature before you run anything, [install by hand](docs/manual-setup.md#first-install).

- **Add a computer:** `sudo pane-cluster-hub invite` on the always-on machine prints a new line to paste, also for Windows. Add `--worker` if it should run tests too.
- **Check:** `pane-cluster doctor`, and `sudo pane-cluster-hub doctor` on the always-on machine.
- **Remove:** `pane-cluster uninstall`, and `sudo pane-cluster-hub uninstall` on the always-on machine, which keeps the run history and certificates unless you say otherwise.

More: [every step by hand](docs/manual-setup.md), [what is still to be proved](docs/live-test.md), [working on the code](AGENTS.md).

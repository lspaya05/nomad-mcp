---
name: pane-cluster
description: Run a repository's tests on another machine with the cluster MCP server. Use when tests are too heavy for this machine, or when the user asks to run them on the cluster.
---

# Tests on the cluster

The `cluster` MCP server tests this Pane worktree on another machine, uncommitted edits included.

1. `run` with a new `request_id`, `template` `go` and `profile` `small` (`large` needs 16 GB). Repeating a `request_id` with unchanged files returns the same run, so retrying is safe.
2. `status` with `wait_ms` 30000 until the run is `passed`, `failed`, `infra_error` or `canceled`. Do not poll faster.
3. `result` for the counts and the first failure. Page the log with its `cursor` only if you need it.

`failed` means a test failed. `infra_error` means the tests did not finish: read `reason` before blaming the code. `cancel` stops a run you no longer need.

Files that look like secrets (`.env`, `*.pem`, `*.key` and so on) are never uploaded, so tests that need one run without it.

## Starting an agent elsewhere

The server also offers `spawn` when the hub's policy turns it on, and only to a lead Session. If you do not see the tool, it is off: do the work here.

`spawn` with a new `request_id`, `agent`, `repo`, `revision`, `task` and `profile` starts one new agent in a Pane on another machine, for independent work. The revision must be pushed, unless that machine already has it. `status` gives the host, Pane and tab, and `passed` or `failed` is what that agent reported. There is no `result`: the work is in the Pane. `cancel` closes its tab and keeps the worktree.

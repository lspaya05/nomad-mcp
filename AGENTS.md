# Pane Cluster MCP

Runs tests from a Pane worktree on other machines through Nomad. The bridge (MCP over stdio) snapshots the worktree and calls the hub. The hub records runs and dispatches them. A runner inside a container tests the snapshot and uploads the result.

This repository is public. Never commit personal emails, machine names, tailnet names or credentials.

## Packages

| Path | Contents |
|---|---|
| `cmd/pane-cluster` | Bridge binary |
| `cmd/hub` | Hub binary; connects it to Nomad |
| `cmd/runner` | Program inside the runner image |
| `cmd/bridgebench` | Measures idle bridges |
| `internal/contract` | Wire types, run states, limits, validation, HTTP routes, reply text |
| `internal/bridge` | MCP side; defines `HubClient`, which it consumes |
| `internal/hub` | Server side; defines `Scheduler`, which it consumes |
| `internal/nomad` | Implements `hub.Scheduler` |
| `internal/runner` | Downloads a snapshot, tests it, uploads the result |
| `internal/secretfile` | Reads secrets from files only their user can read |
| `internal/clock` | `Clock` interface and the system clock |
| `internal/fakes` | In-memory `Scheduler`, `HubClient` and `Clock` for tests |
| `internal/version` | Build version and the `version` command |
| `internal/archtest` | Tests for the dependency rules below |
| `internal/e2e` | The whole flow in one process, with a fake Nomad and a fake `go` |
| `jobs/` | Go job template, spawn's reservation job and the hub's Nomad ACL policies |
| `images/go-runner` | Runner image |
| `deploy/` | Example configs for the Pi, the worker and Codex |
| `docs/live-test.md` | What is still to be proved on real machines |

`spawn` is off unless the hub's policy turns it on, which waits for the phase 1 proof (`pane-cluster prove`). Its code is in `spawn.go` files.

## Dependency rules

- `internal/contract` does no I/O and imports only the standard library.
- `cmd/pane-cluster` never depends on SQLite, Nomad, `internal/hub` or `internal/nomad`.
- `cmd/hub` never depends on `internal/bridge`.
- Only tests import `internal/fakes`.
- An interface lives in the package that consumes it.

## Contract rules

- Change states only in the `transitions` table, and decide endings with `FinalState`.
- An accepted runner result finishes the run at once, so the runner uploads the log and JUnit first. After a stop signal it uploads no result for interrupted tests, or the canceled run would be recorded as failed. An exit without a result is `canceled` if the run was canceling, else `infra_error`. A lost allocation never confirms a cancel.
- The hub takes the client ID from the verified credential. The scope header is only the client's claim.
- Report a run the caller does not own with `contract.NotFound()`, the same as a missing one.
- Snapshots belong to the client that uploaded them. Submitting a digest that this client did not upload is `SNAPSHOT_MISSING`.
- After a dispatch error other than `ErrDispatchRejected`, call `FindChild` before anything else.
- Send reply text from the `Render*` functions as the only content item, with no structured copy.

## Spawn rules

- Steps only move forward, and the bridge records one on the hub before it acts on it. Nothing is ever created or sent a second time, whichever bridge holds the run.
- From `creating` on, only the claim's holder, after it verified the terminal, or the operator ends a run. The hub never releases such a reservation by itself.
- No replacement reservation, ever.
- Close only the tab the run recorded. Never archive the Pane or remove its worktree.
- The task stays out of Nomad, logs, arguments and error text.
- `prove` and `spawn` share the create and verify code in `internal/bridge/prove.go`.

## Scheduling rules

- A run is bound to the first allocation seen for it. Any other is refused, also a replacement of the same child, so tests run once.
- A forgotten child confirms an exit only if it was stopped and never had an allocation.
- Nomad's `job_gc_threshold` must stay at 4h or more: the hub redispatches an uncertain run only within 30 minutes.
- Job IDs are `<template>-<profile>`. Test runs use the template `go`; `reserve` marks a spawn run.
- Secrets reach a program in files, never in arguments or job metadata.

## Commands

```
go test -count=1 ./...
go vet ./...
gofmt -l .
go test -race -count=1 ./...    # needs a C compiler
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./...
```

Keep `-count=1`: the test cache cannot see what `internal/archtest` reads through `go list`, so a cached pass proves nothing.

CI runs all of these in parallel jobs, with tests on Linux and Windows.

## Tests

- Table-driven, with `t.Parallel()`. Offline. No sleeps: use `fakes.Clock` with `AwaitWaiters` and `Advance`.
- `internal/fakes` imports `internal/hub` and `internal/bridge`, so tests there that use fakes must be in package `hub_test` or `bridge_test`.
- Go 1.26 language level. Every new dependency needs a reason in its PR.

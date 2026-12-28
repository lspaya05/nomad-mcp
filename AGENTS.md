# Pane Cluster MCP

Runs tests from a Pane worktree on other machines through Nomad. The bridge (MCP over stdio) snapshots the worktree and calls the hub. The hub records runs and dispatches them. A runner inside a container tests the snapshot and uploads the result.

This repository is public. Never commit personal emails, machine names, tailnet names or credentials.

## Packages

| Path | Contents |
|---|---|
| `cmd/pane-cluster` | Bridge binary, with `install`, `update`, `rollback`, `join`, `doctor` and `uninstall` |
| `cmd/hub` | Hub binary; connects it to Nomad. `setup`, `invite`, `doctor` and `uninstall` |
| `cmd/runner` | Program inside the runner image |
| `cmd/bridgebench` | Measures idle bridges |
| `cmd/release` | Builds a release; makes the signing key, signs and verifies |
| `internal/contract` | Wire types, run states, limits, validation, HTTP routes, reply text |
| `internal/bridge` | MCP side; defines `HubClient`, which it consumes |
| `internal/hub` | Server side; defines `Scheduler`, which it consumes |
| `internal/nomad` | Implements `hub.Scheduler` |
| `internal/release` | Manifest, signature, public keys and reproducible build |
| `internal/install` | Side-by-side versions, launcher, client configs, schedule; defines `Hub`, which it consumes |
| `internal/invite` | Join code, and sealing what it gives |
| `internal/system` | What setup and join touch: files under a root, programs, pinned Nomad |
| `internal/hubsetup` | Sets the Pi up, makes invites, removes it |
| `internal/join` | Joins a client or worker, removes it |
| `scripts/` | `install.sh` and `install.ps1`, filled in by the release build |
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
| `docs/manual-setup.md` | Every step by hand, updates and releases |
| `docs/live-test.md` | What is still to be proved on real machines |

`spawn` is off unless the hub's policy turns it on, which waits for the phase 1 proof (`pane-cluster prove`). Its code is in `spawn.go` files.

## Dependency rules

- `internal/contract` does no I/O and imports only the standard library.
- `cmd/pane-cluster` never depends on SQLite, Nomad, `internal/hub` or `internal/nomad`.
- `cmd/hub` never depends on `internal/bridge`.
- Only tests import `internal/fakes`.
- An interface lives in the package that consumes it.

## Release and install rules

- The signing key never enters the repository, CI or a repository secret. `publicKeys` stays empty until the person makes one; tests use throwaway keys.
- Only the release workflow creates releases, as drafts, started by a person.
- The layout under the install root (`bin/pane-cluster.version`, `versions/vX.Y.Z/`) must stay readable by every released launcher.
- In a client's config change only our own entry, byte for byte elsewhere. Refuse what cannot be edited that way.
- Tests use a temporary home. Never run `install` against the real one.
- A change to the wire format that an older side cannot read raises `contract.Protocol`; the hub accepts it and the one before.
- An upgrade that is cut off leaves old and new side by side, so a release must hold to these:
  - The new hub program runs with the previous release's unit, `policy.json` and jobs: a reboot or crash starts it with them.
  - New jobs and the new runner work with the previous hub, which still dispatches them.
  - Database migrations only add, and the previous hub can use the result: `invite` and `doctor` run the new program first.
  - A change to the unit's `ExecStart` does not reach a hub with spawn's drop-in, which replaces that line.
  - A release that moves Nomad to another version cannot be rolled back.

## Setup rules

- `install.sh` and `install.ps1` only detect the platform, download, compare the SHA-256 and run. Everything else is Go.
- Setup records each thing before it creates it, never touches what it did not create, and continues on a rerun.
- An upgrade never stops the hub: it records the target release, copies the database, replaces files and restarts the hub last.
- The CA key and the Nomad management token are readable by root only. The hub service never gets the CA key.
- **The join code is the one secret allowed on a command line**: it works once, is spent when `join` succeeds in reaching the hub and expires after 15 minutes. Nothing else secret goes into arguments.
- Tests give setup a temporary root and fake programs. Never run `setup` or `join` for real while developing.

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

## Project Overview

`rr` (Road Runner) is a Go CLI tool that syncs code to remote machines and executes commands. It handles the tedious parts of remote development: host fallback (LAN to VPN), file sync with rsync, distributed locking, and formatted output for test runners.

## Build & Test Commands

This project uses `rr` itself for remote execution. Tasks are defined in `.rr.yaml`. The config has `local_fallback: true`, so if no remote hosts are available, commands run locally.

```bash
# Setup (run once after cloning)
make setup              # Installs lefthook hooks + dependencies

# Build
rr build                # Build ./rr binary on remote

# Testing (use rr for remote execution with local fallback)
rr test                 # Run all unit tests
rr test-integration     # Run integration tests
rr test-all             # Run unit + integration tests in parallel
rr test-v               # Tests with verbose output
rr test-race            # Tests with race detector

# Verification
rr lint                 # Run golangci-lint
rr verify               # lint + unit tests
rr verify-all           # lint + unit + integration tests in parallel
rr ci                   # Complete CI suite

# Other useful tasks
rr coverage             # Generate coverage report
rr bench                # Run benchmarks
rr fmt                  # Format code
rr deps                 # Download/tidy dependencies

# Run single test
rr run "go test ./internal/lock/... -run TestLockAcquisition -v"

# E2E CLI validation (manual testing)
./scripts/e2e-test.sh           # Full test suite (requires working hosts)
./scripts/e2e-test.sh --quick   # Fast mode (skips sync/exec/run tests)
./scripts/e2e-test.sh --verbose # Show command output for debugging

# Make targets (auto-use rr with local fallback)
make test               # Uses rr test (falls back to local if rr unavailable)
make test-all           # Uses rr test-all (parallel unit + integration)
make verify             # Uses rr verify
make verify-all         # Uses rr verify-all (parallel lint + all tests)
make test-local         # Force local execution (skip rr)
make lint-local         # Force local lint (skip rr)
```

## Agent Environment Notes

- Never run bare `golangci-lint`. The one on PATH may be older than the pin in `.golangci-version` and built with an older Go, so it fails on this module. `rr lint` and `make lint-local` run the pinned binary.
- The local shell is zsh. An unmatched glob is an error (`no matches found: --include=*.go`), so quote globs. The runners' login shell can be zsh too: send remote scripts with `ssh host bash -s < script`.
- macOS `sed` has no `\b`. Use `perl -pi -e` for word-boundary edits.
- It's `rr version`. `rr --version` doesn't exist.
- Integration tests need Docker running plus `./scripts/ci-ssh-server.sh start`. Docker Desktop may be stopped.
- CI and the automatic CodeRabbit review only run for PRs based on `main`. A stacked PR gets neither until it's retargeted, and retargeting doesn't start CI; a push does. `./scripts/pr-wait.sh` fails fast on such a PR.

## Git Hooks (Lefthook)

Pre-commit hooks auto-run on commit: `gofmt`, `goimports`, `go vet`, `golangci-lint --fix`. Commit messages must follow Conventional Commits format (`feat:`, `fix:`, `docs:`, etc.).

## Architecture

### Package Layout

```
cmd/rr/main.go       # Entry point, sets version info, calls cli.Execute()
internal/
  cli/               # Cobra commands (run, exec, sync, setup, doctor, monitor, etc.)
  config/            # YAML config loading, validation, variable expansion
  host/              # Host selection with ordered SSH fallback, probing, caching
  sync/              # Rsync wrapper with progress parsing
  exec/              # Command execution (SSH and local), task runner
  parallel/          # Parallel and sharded runs: schedule, host sessions and lanes, summaries
  deps/              # `depends:` resolution into stages, and running them
  hook/              # Judges agents' shell commands for `rr hook`
  lock/              # Distributed locking via atomic mkdir on remote, whole hosts or slots
  require/           # `require:` tool checks, cached per host
  doctor/            # Diagnostic checks (SSH, rsync, config, hosts)
  monitor/           # Real-time TUI dashboard (Bubble Tea)
  output/            # Stream handling, test formatters (pytest, jest/vitest, go test, Playwright, node, bun)
  ui/                # TUI components (spinner, phase indicators, progress)
  setup/             # SSH key generation and deployment, project stack detection
  errors/            # Structured error types with suggestions
  logger/, tty/, util/  # RR_DEBUG logs, --tty terminal handling, shell quoting and helpers
pkg/sshutil/         # Reusable SSH client utilities
```

### Key Flows

1. **Host Selection** (`internal/host/selector.go`, `dial.go`): Tries a host's SSH aliases in order. The next one starts when one fails or hasn't shown its host key after 500ms, and only one logs in at a time, because every login costs the host. Caches connections within a session. With several hosts, `internal/cli/loadbalance.go` walks them in project `hosts:` order (alphabetical global order otherwise) and takes the first idle one, else the first with a free slot. A `local: true` host skips the dial and runs through `LocalClient` (`internal/host/local.go`), in place in the project dir.

2. **Run Command** (`internal/cli/workflow.go`, `run.go`): Decide the execution target (`internal/cli/target.go`: `--local`, local mode, or remote) -> Connect -> Acquire lock -> Check requirements -> Sync files -> Execute command -> Release lock. Locking before sync avoids syncing to a host that's busy. Each phase has spinner/progress UI in `--pretty` and emits phase events in structured mode. `--local`, local mode and fallbacks get their connection from `host.LocalRunConnection`: the global local host's (lock, setup, `require`, reported by its name, `LocalReason` set) when there is one, else a bare `IsLocal` connection (no lock, host `local`).

3. **Lock System** (`internal/lock/`): Creates a `<lock.dir>/rr.lock/` directory on the remote (default `/tmp/rr-locks/rr.lock/`) with holder info in `info.json`. The lock is per host, not per project. A heartbeat touches `info.json` every 30s, and a lock is stale when that file's mtime is older than `lock.stale`. A dead holder on this machine is reclaimed at once, unless its local-host job (`job_pgid`) is still running; such a lock is never stale. Over SSH, each command and rsync server is on record in the lock directory (`pkg/sshutil/jobs.go`): a run that takes the lock over waits for those of an ended holder, stops those of a stale one, and keeps the old run from starting more. Waiting runs queue in `rr.queue/` and the longest waiter goes next (`queue.go`). `Acquire` polls every 2s, reports the holder once (`WithWaitFunc` -> `lock` `waiting` event), and stops with `ErrInterrupted` (exit 130) when its context ends (`WithContext`). `Release` is idempotent.

   A host with `slots: N` can be shared: `rr.lock/` then has `shared` (the number) and a directory per run in `runs/`, with its own `info.json`, job records, `dir` and `slot.<n>` files. Changes happen under `rr.mutex.<n>`. Two runs never share a resolved directory, and an `exclusive` run, another `slots` value or an older rr needs the host empty. A run that takes the whole host leaves the same files as before slots. `RR_SLOT`/`RR_SLOTS` come from `internal/exec/slot.go`.

   Everything that runs on a host is a `.sh` file in `internal/lock/script`, and `internal/lock` decides which one to run. Read both packages' `doc.go` before you change the lock. A new operation on a host goes into the list in `every_step_unix_test.go`, which kills it after each of its steps.

4. **Parallel Runs** (`internal/parallel/`): `schedule.go` decides which subtask a host runs next (pinned to it first, then never timed, then longest) and does no I/O. `host_loop.go` is what a host's session does: connect, lock, run subtasks, yield to waiting runs between them (`Lock.Yield`), release as soon as it has nothing to run. A session never holds a subtask while it waits for a lock. On a host with slots it runs one lane per slot, at most 5. Subtasks spread over hosts before they double up, ones with overlapping `pull:` paths stay apart, and setup runs while no lane does. `history.go` keeps durations in `~/.rr/history`. Shards (`shards: N`, `internal/cli/sharded.go`) and `--repeat` runs become ordinary subtasks before they get here.

5. **Output Formatters** (`internal/output/formatters/`): `ParseRunOutcome` detects the test framework from the command and run log, and extracts counts, failures, and the no-tests signal once. The JSON result details and the `--pretty` failure block both render from that outcome.

## Error Handling Pattern

Always use structured errors from `internal/errors`:

```go
// Good: includes code, message, and actionable suggestion
return errors.New(errors.ErrConfigNotFound, "config file not found", "Run 'rr init' to create one")

// Good: wrap with context
return errors.WrapWithCode(err, errors.ErrSSH, "connection failed", "Check if host is reachable")
```

The code is the contract: `mapErrorCode` (`internal/cli/json.go`) turns it into the public code agents branch on (`ErrConfigNotFound` -> `CONFIG_NOT_FOUND`, `ErrHostNotFound` -> `HOST_NOT_FOUND`, `ErrDependency` -> `DEPENDENCY_MISSING`, and so on) by table lookup, never by reading the message. Pick the code that says what failed where the error is created. `ErrLock` means another run holds the lock; one the host can't create, write or remove is `ErrLockFailed`. A failed connection (`ErrSSH`) gets `SSH_TIMEOUT`, `SSH_AUTH_FAILED` or `SSH_HOST_KEY` from the `host.ProbeError` in its cause (`publicCode`), so keep that error wrapped.

## Testing Conventions

- Use `testify/assert` and `testify/require`
- Table-driven tests preferred
- Integration tests use env vars: `RR_TEST_SSH_HOST`, `RR_TEST_SSH_KEY`, `RR_TEST_SSH_USER`
- Use `./scripts/ci-ssh-server.sh` for Docker-based SSH testing
- Run `./scripts/e2e-test.sh` before PRs that touch CLI commands, flags, or output formatting

## Config Files

The tool uses two config files:

- **Global config** (`~/.rr/config.yaml`): Host definitions (SSH connections, directories, tags, env vars). Personal settings not shared with team.
- **Project config** (`.rr.yaml` in project root): Shareable settings including host references, sync rules, lock settings, tasks.

Key sections in project config: `host`/`hosts` (references to global hosts), `sync` (exclude/preserve patterns), `lock` (timeout settings), `tasks` (named commands).

## Dependencies

- **CLI**: Cobra + Viper
- **TUI**: Bubble Tea + Lip Gloss + Huh
- **SSH**: golang.org/x/crypto/ssh + kevinburke/ssh_config
- **Testing**: testify

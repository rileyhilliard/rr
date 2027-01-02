# Road Runner CLI: Architecture Plan

## TL;DR

**Road Runner** (`rr`) is a CLI tool that syncs local code to remote machines and executes commands, with smart host fallback (LAN → VPN → local), atomic locking, and beautiful output formatting. Built in **Go** for single-binary distribution, zero dependencies, and fast execution. The tool fills a gap between "just rsync && ssh" scripts and heavyweight tools like Ansible - targeting solo developers and small teams with shared build machines, home labs, or Mac Mini clusters.

---

## Problem Statement

### The Pain

Developers working with remote build machines face a fragmented workflow:

1. **Manual host management**: When working from different locations (home LAN vs. coffee shop via Tailscale), you need to remember which SSH alias works. Connection failures waste time.

2. **Repeated rsync incantations**: Complex exclude patterns, preserve rules, and delete flags are buried in shell history or scattered scripts.

3. **Concurrent access conflicts**: Two developers (or the same person in two terminals) running tests simultaneously on a shared machine causes corruption, race conditions, or misleading results.

4. **Lost output context**: When a remote test fails, you get a wall of text. Scrolling to find the actual failure is tedious. Copying paths back to your local editor requires mental translation.

5. **Tool overkill**: Ansible requires inventory files, YAML playbooks, and Python dependencies. Fabric requires Python and custom code. For "sync my code, run pytest," this is excessive.

### Who This Solves For

**Primary persona: Solo developer with a home lab**

- Has a Mac Mini or Linux box for running tests, ML training, or builds
- Works from multiple locations (home LAN, remote via Tailscale/WireGuard)
- Wants "it just works" without thinking about which host to use
- Values beautiful terminal output and fast iteration

**Secondary persona: Small team sharing a build server**

- 2-5 developers sharing a powerful machine for CI-like tasks
- Need to avoid stepping on each other's toes
- Don't want to set up a full CI system for internal dev workflows

**Non-goals (who this isn't for):**

- Large teams needing fleet management → use Ansible
- Container-native workflows → use DevPod or Tilt
- Continuous deployment → use proper CI/CD

### Why Now

The rise of Tailscale and similar mesh VPNs has made remote development practical without complex networking. Developers increasingly have "build boxes" that are sometimes local, sometimes remote. Existing tools don't handle this gracefully.

---

## Product Requirements

### Core Functionality

| Feature                   | Priority | Description                                              |
| ------------------------- | -------- | -------------------------------------------------------- |
| Smart host selection      | P0       | Try hosts in order (LAN → VPN → local fallback)          |
| File sync                 | P0       | rsync with configurable excludes and preserves           |
| Command execution         | P0       | Run arbitrary commands on selected host                  |
| Atomic locking            | P0       | One run per host, or as many as it has slots, with timeout and stale detection |
| Configuration file        | P0       | YAML config for hosts, sync rules, and tasks             |
| Streaming output          | P0       | Real-time stdout/stderr with proper TTY handling         |
| Exit code propagation     | P0       | Correct exit codes for scripting/CI integration          |
| SSH key setup helper      | P0       | Guided setup for SSH key authentication                  |
| Task definitions          | P1       | Named tasks with pre-configured commands                 |
| Output formatters         | P1       | Pluggable formatters (generic, pytest, jest, go test, Playwright, node, bun) |
| Shell completions         | P1       | Bash, zsh, fish completions                              |
| Multi-host load balancing | P2       | First idle host in priority order, then a free slot, wait when all busy |
| Parallel task execution   | P2       | Run multiple tasks concurrently on different hosts       |

---

## Developer Experience Design

### Design Principles

1. **Zero to working in 60 seconds**: First successful run should happen within a minute of install
2. **Progressive disclosure**: Simple things simple, complex things possible
3. **Errors that teach**: Every error message explains what went wrong AND how to fix it
4. **Minimal surprise**: Behave like tools developers already know
5. **Quiet success, loud failure**: Don't spam on success; be helpful on failure

### Command Structure

After reviewing several naming approaches, here's the final CLI design:

```
rr <command> [options] [arguments]

Primary Commands:
  run <cmd>         Sync files and execute a command on remote
  exec <cmd>        Execute command without syncing (when you just ran sync)
  sync              Sync files only, no command execution
  pull <patterns>   Pull files from the remote project dir to local
  <task>            Run a named task (if defined in config)
  tasks             List tasks defined in .rr.yaml

Setup & Status:
  init              Create starter config with guided prompts
  setup [host]      Set up this project, or SSH keys for a host
  host              Manage hosts in ~/.rr/config.yaml (add, list, remove)
  provision         Install tools listed under require: on remote hosts
  status            Show connectivity and selected host
  monitor           Real-time dashboard of host metrics (--once for a snapshot)
  doctor            Diagnose common issues

Maintenance:
  ps                Show which runs hold each host and which are waiting (alias: locks)
  unlock [host]     Release a stuck lock on a remote host (--all for every project host, --slot for one run)
  prune             Remove synced directories nothing needs any more
  hook              Point coding agents from local commands to rr tasks
  logs              List run logs in ~/.rr/logs (logs clean to prune them)
  update            Update rr to the latest release

Help:
  help [command]    Show help for a command
  version           Show version info
```

**Key design decisions:**

1. **Tasks are first-class citizens**: If you define a task called `test`, you run it with `rr test`, not `rr task test`. This matches `make`, `npm run`, and muscle memory.

2. **`run` vs `exec`**: `run` always syncs first (the common case). `exec` skips sync for when you're iterating quickly and just changed one file you already synced.

3. **`setup` is prominent**: New users will need this. It's not hidden under `rr config ssh-setup`.

4. **`doctor` for debugging**: When things don't work, `rr doctor` checks everything and reports issues.

### Command Naming Rationale

| Considered         | Chosen      | Why                                         |
| ------------------ | ----------- | ------------------------------------------- |
| `rr task test`     | `rr test`   | Shorter, matches make/npm patterns          |
| `rr run --no-sync` | `rr exec`   | Common enough to deserve its own command    |
| `rr hosts`         | `rr status` | Status shows hosts AND current selection    |
| `rr ssh-setup`     | `rr setup`  | More discoverable, allows future expansion  |
| `rr check`         | `rr doctor` | "Doctor" implies diagnosis and prescription |

### Reserved Command Names

These names cannot be used as task names (`ReservedTaskNames` in `internal/config/validate.go`):

```
run, exec, sync, prune, init, setup, status, monitor, doctor, help, version, completion, update, host, unlock, tasks, pull, logs, provision, ps, locks, hook
```

If a user has a task named `run`, config validation fails:

```
Can't use 'run' as a task name - that's a built-in command
  Pick a different name, like 'my-run' or 'do-run'.
```

---

## Terminal Output States

### Output Modes

Structured output is the default for every command. Workflow commands (`run`, `exec`, `sync`, tasks) write one JSON event per line to stderr and pass the command's own stdout/stderr through untouched. `--pretty` (`-p`) switches to the spinner and color UI shown in the examples below. `--machine` (`-m`) is kept for compatibility and does nothing, since structured is already the default. `--no-phases` drops the intermediate `phase` events and keeps the final `result` event.

The split lives in `internal/cli/phase_reporter.go`: `NewPhaseReporter` returns a `StructuredReporter` (JSON events via `WritePhaseEvent` in `internal/cli/json.go`) or a `PrettyReporter` (wraps `ui.PhaseDisplay`).

```
{"type":"phase","phase":"connect","status":"complete","host":"mini","duration_s":0.12,"ts":"..."}
{"type":"phase","phase":"lock","status":"complete","host":"mini","duration_s":0.05,"ts":"..."}
{"type":"phase","phase":"sync","status":"complete","host":"mini","duration_s":1.2,"ts":"..."}
{"type":"phase","phase":"exec","status":"started","details":{"command":"pytest -n auto"},"ts":"..."}
{"type":"result","status":"failed","exit_code":1,"host":"mini","duration_s":4.8,"details":{"exec_duration_s":3.3,"log_file":"~/.rr/logs/run-20260101-120000/output.log","summary":{"passed":45,"failed":2,"skipped":0,"errors":0},"failures":[...]},"ts":"..."}
```

Keys that can appear in the result `details` include `log_file`, `summary`, `failures`, `no_tests`, `piped_exit_code`, `hint`, `path_rewrites`, `remote_cwd`, `fallback`, `lock_lost` (with `lock_lost_tasks` in parallel runs), and `broken_pipe`. Parallel runs also report `hosts` (subtasks run per host) and `total` (the sum of `passed`, `failed` and `skipped`). rr omits `skipped` when zero. The `summary` counts tests across subtasks. Sync can also emit `warn` (provenance mismatch), `invalidated` (lockfile-triggered directory removal) and `pruned` (a remote dir nothing needs any more) events; parallel runs emit the same events with a top-level `host`, since they sync several hosts. Lock can emit `warn` (with `host` and `details.message`) when it steals a stale or dead-holder lock, when this run loses its lock or leaves a command shutting down after Ctrl+C, or when a parallel host drops out without its lock, `yielded` (with `host` and `details.message`, `holders`) when a parallel run lets waiting runs use a host between two subtasks, and `waiting` (with `host` and `details.message`, `holders`, `wait_timeout_s`) once when it finds the lock held; the load-balanced wait across hosts emits the same details on a `connect` `waiting` event. A local run's connect event carries `details.reason`: `local_flag` or `local_mode` on a `complete` event, or `hosts_unreachable` or `all_hosts_locked` on a `warn` event when rr fell back. Its `host` is the global config's local host when there is one (the run goes through it), and `local` otherwise. In a parallel run, a subtask moved off a host that became unavailable emits a connect `warn` event with `details.task`, `details.error`, and `details.reason`: `connection_lost` (the connection died mid-run), `connect_failed` (the host was never reached), `lock_failed` (the host can't be locked at all), `lock_lost` (another run took the lock over), `sync_failed`, or `missing_requirements` (the host lacks a tool this subtask needs, and stays in the run for the others). `details.task` is absent when no subtask was left to move. A command cut off by a dropped connection or its task's `timeout`, or skipped because the task's `setup:` failed, gets `details.error` on its result. Config problems (unknown keys, the removed `output:` section, the deprecated `--verbose`) are `config` phase events with `status: "warn"`, emitted once before anything else.

### State Indicators

In `--pretty` mode, every operation goes through clear phases with consistent visual language:

```
PHASE INDICATORS:
  ○  Pending (not started)
  ◐  In progress (animated spinner)
  ●  Complete (success)
  ✗  Failed
  ⊘  Skipped

COLORS:
  Blue     → In progress, informational
  Green    → Success
  Yellow   → Warning, skipped
  Red      → Error, failure
  Dim/Gray → Secondary info, timing
```

### Example: Successful Run

```bash
$ rr test --pretty

◐ Connecting...
● Connected to mini via mini-local                          0.1s

◐ Acquiring lock...
● Lock acquired                                             0.0s

◐ Syncing 234 files...
● Synced                                                    1.2s

━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━

$ pytest -n auto
======================== test session starts =========================
...
======================== 47 passed in 3.21s ===========================

━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━

● Done                                                      4.8s
```

### Example: Connection Fallback

```bash
$ rr test

◐ Connecting...
  ● mini (tailscale)                                        0.3s
● Connected to mini via mini (tailscale)                    0.8s

◐ Acquiring lock...
...
```

Aliases are tried in order. `mini-local` showed no host key within 500ms, so rr dialed the Tailscale alias too and logged in there. A dead LAN address costs that half second, not a full probe timeout, and the host gets one login. Alias failures that arrive before a winner is chosen are listed with a `○`.

### Example: Failed Command with Pytest Formatter

```bash
$ rr test

● Connected to mini via mini-local                          0.1s
● Lock acquired                                             0.0s
● Synced (47 files)                                         0.8s

━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━

$ pytest -n auto
...
FAILED tests/test_auth.py::test_login_expired - AssertionError
FAILED tests/test_users.py::test_duplicate - IntegrityError
...
======================== 2 failed, 45 passed in 3.21s =================

━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━

✗ 2 tests failed                                            4.1s

  tests/test_auth.py:42
    test_login_expired
    AssertionError: Expected 401, got 200

  tests/test_users.py:108
    test_duplicate
    IntegrityError: duplicate key value violates unique constraint

```

Parallel task groups print this block through `parallel.RenderSummary`. Single commands and tasks print it through `renderOutcomeFailures` (`internal/cli/runlog.go`), from the same `formatters.Outcome` that fills `details.summary` and `details.failures` in the structured result, so the two can't disagree.

### Example: Lock Contention

```bash
$ rr test

● Connected to mini via mini-local                          0.1s

◐ Waiting up to 5m0s for the lock on mini: 'pytest' held by alice@macbook (pid 4312, started 2m0s ago)
● Lock acquired                                            34.2s
● Synced (12 files changed)                                 0.3s
...
```

The lock is taken before sync so rr never overwrites files under a command that another run is still executing.

### Example: SSH Setup

`rr setup <host>` takes a configured host (it uses the first `ssh` entry) or an SSH target (an alias from `~/.ssh/config` or `user@host`), and does not edit rr's config. With no host, `rr setup` sets up the current project instead: it writes `.rr.yaml` for the detected stack and reports the remaining steps. Hosts are added with `rr host add` or `rr init`.

```bash
$ rr setup dev@192.168.1.50

Setting up SSH for 'dev@192.168.1.50'

✓ Using SSH key: ~/.ssh/id_ed25519 (ed25519)

◐ Testing SSH connection...
✗ Testing SSH connection

○ Connection works but authentication failed

? Copy SSH key to remote host? [Y/n] y

Copying SSH key to dev@192.168.1.50. Enter your password there if ssh asks for it.
dev@192.168.1.50's password:
✓ Copied SSH key
● Verifying passwordless login

✓ Setup complete! Passwordless login to 'dev@192.168.1.50' is working.

Next steps:
  rr init        - Create a config file using this host
  rr sync        - Sync files to remote
  rr run <cmd>   - Run commands remotely
```

### Example: Doctor Output

```bash
$ rr doctor

Road Runner Diagnostic Report

CONFIG
  ● Config file: .rr.yaml
  ● Schema valid
  ● 1 host configured, 2 tasks defined

SSH
  ● SSH key found: ~/.ssh/id_ed25519.pub
  ● SSH agent running with 2 keys loaded

HOSTS
  ● mini
    ● mini-local: Connected (11ms)
    ● mini: Connected (52ms)

DEPENDENCIES
  ● rsync 3.2.7 (local)

━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━

✓ Everything looks good
```

### Example: Doctor with Issues

```bash
$ rr doctor

Road Runner Diagnostic Report

CONFIG
  ● Config file: .rr.yaml
  ✗ Schema error at tasks.test.on_failure
    Invalid value "skip". Expected: continue, stop

    Fix: Change to one of the valid values

SSH
  ● SSH key found: ~/.ssh/id_ed25519.pub
  ● SSH agent not running                      (warning)
    Ignore this if your keys load from files. To use an agent: eval $(ssh-agent) && ssh-add

HOSTS
  ● mini                                       (warning)
    ✗ mini-local: Connection refused
    ● mini: Connected (52ms)

━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━

✗ 1 failure and 2 warnings found

  Run with --fix to attempt automatic fixes where possible.
```

Warnings render in the warning color; they're marked `(warning)` here. Doctor grades each check by whether a run would fail: a missing SSH agent or a host with one dead alias is a warning, the schema error is a failure, so this run exits 1. With only warnings it exits 0. Host checks cover the project's hosts (every global host outside a project), and remote checks (`--requirements`, `--path`) connect by racing aliases the way `rr run` does.

---

## Error Message Design

Every error follows this structure:

```
✗ <What failed>

  <Why it failed — technical details>

  <How to fix it — actionable steps>
```

Structured mode reports the same error as an object with `code`, `message`, `suggestion`, and `cause` when the system or a tool underneath gave one. `ErrorToJSON` (`internal/cli/json.go`) looks the code up from the internal one. A failed connection gets `SSH_TIMEOUT`, `SSH_AUTH_FAILED` or `SSH_HOST_KEY` when every address failed for that reason, and `SSH_CONNECTION_FAILED` otherwise.

### Error Examples

**Host unreachable:**

```
✗ Cannot connect to any configured hosts

  mini-local: Connection timed out after 2s
  mini: Connection refused

  Possible causes:
    • Host is offline or sleeping
    • Firewall blocking SSH (port 22)
    • Tailscale not connected

  Try:
    rr doctor          Check full diagnostic
    rr status          See host configuration
```

**Lock held:**

```
✗ Lock timeout after 5m0s: the lock on mini: <command, user, pid and age from info.json>

  Wait for it to finish or run 'rr unlock mini' if it's stuck.
```

There is no flag to force or extend a single run's lock wait. Stuck locks are released with `rr unlock`, and the wait is set by `lock.timeout` in `.rr.yaml`. Locks whose holder stopped heartbeating (older than `lock.stale`, default 90s) and locks held by a dead `rr` process on the same machine are reclaimed automatically with a warning.

**Config error:**

```
✗ task 'ci' step 3 has on_fail='skip' but it needs to be 'stop' or 'continue'

  Check your task config in .rr.yaml.
```

Validation (`internal/config/validate.go`) checks values after parsing. Unknown keys don't fail validation: the decoder records them (mapstructure's `Unused` metadata), and `Load` turns them into `config.Warning` values on the loaded config, along with removed keys and settings placed where they have no effect (`internal/config/warnings.go`). `Load` never prints. The CLI dedupes the warnings and emits them once from `PersistentPreRun`, after `--pretty` has been parsed.

**rsync not found:**

```
✗ rsync not found on remote host

  Host: mini (mini-local)
  PATH searched: /usr/bin:/usr/local/bin:/opt/homebrew/bin

  Install rsync on the remote:
    macOS:  brew install rsync
    Ubuntu: sudo apt install rsync
    Fedora: sudo dnf install rsync
```

---

## Configuration Schema

### File Location

`rr` uses two configuration files:

**Global config** (`~/.rr/config.yaml`):
- Contains host definitions (SSH connections, remote directories, tags, env vars)
- Personal settings not shared with team
- Created with `rr host add` or manually

**Project config** (`.rr.yaml`):
- Contains sync rules, tasks, output settings
- Shareable with team via version control
- Created with `rr init`

Project config is loaded from (first match wins):

1. `--config` flag
2. `.rr.yaml` in current directory
3. `.rr.yaml` in parent directories, stopping at the git top level (a `.git` dir or file) or home. If the search stops at the top level and a `.rr.yaml` exists further up, it belongs to another checkout (a worktree nested in the main checkout), and `config.Find` returns `CONFIG_NOT_FOUND` naming it instead of loading it

**Design decision**: Use `.rr.yaml` not `.road-runner.yaml`. It's shorter, matches the command name, and follows the pattern of `.npmrc`, `.nvmrc`, etc.

### Complete Schema

**Global config** (`~/.rr/config.yaml`):

```yaml
# ~/.rr/config.yaml
# Personal host definitions

version: 1

# ─────────────────────────────────────────────────────────────────────────────
# HOSTS
# Define remote machines and their connection methods
# ─────────────────────────────────────────────────────────────────────────────

hosts:
  # Host name (used in commands: rr run --host=mini)
  mini:
    # SSH connection strings, dialed at once; earlier ones are preferred
    # Can be: SSH config alias, or [user@]hostname[:port] ([::1]:2222 for IPv6).
    # A user or port here wins over ~/.ssh/config
    ssh:
      - mini-local # Preferred (LAN, usually faster)
      - mini # Fallback (Tailscale/VPN)
      - dev@192.168.1.50 # Explicit user@host also works

    # Working directory on remote (where files sync to)
    # Supports variable expansion: ${PROJECT}, ${USER}
    dir: ~/projects/${PROJECT}

    # Optional tags for filtering (used with --tag flag)
    tags: [macos, arm64, fast]

  gpu-box:
    ssh:
      - gpu.local
      - gpu-tailscale
    dir: /home/dev/projects/${PROJECT}
    tags: [linux, gpu, cuda]

    # Optional: environment variables for this host
    env:
      CUDA_VISIBLE_DEVICES: "0,1"

    # Optional: shell for rr run and rr exec, not tasks (default: $SHELL -c)
    shell: "bash -o pipefail -c"

    # Optional: commands prepended to every command on this host
    setup_commands:
      - source ~/.cargo/env

    # Optional: tools that must exist on this host (see rr provision)
    require: [nvidia-smi]

    # Optional: how many runs or subtasks may use this host at once (default: 1)
    slots: 2

# ─────────────────────────────────────────────────────────────────────────────
# DEFAULTS
# Personal default settings
# ─────────────────────────────────────────────────────────────────────────────

defaults:
  # Local execution fallback: never (default), on-unreachable, or always.
  # on-unreachable: run locally only when no host can be reached.
  # always: also run locally when every host is locked (after lock.wait_timeout
  # if the holder is on this machine). Booleans still parse: true = always.
  local_fallback: never

  # SSH probe timeout
  probe_timeout: 2s

  # Rewrite local absolute paths in commands to the remote project dir
  rewrite_paths: true

  # Days a synced directory may go unused before a sync removes it (0 = never)
  prune_idle_days: 14

# ─────────────────────────────────────────────────────────────────────────────
# LOGS
# Run log retention (single runs and parallel tasks)
# ─────────────────────────────────────────────────────────────────────────────

logs:
  dir: ~/.rr/logs
  keep_runs: 10     # per task name, plus runs of the last hour; 0 disables run-count cleanup
  keep_days: 0      # 0 = disabled
  max_size_mb: 0    # 0 = disabled
```

There is no default host setting. Host priority comes from the order of the project's `hosts:` list, or alphabetical order when the project doesn't name hosts.

**Project config** (`.rr.yaml`):

```yaml
# .rr.yaml
# Road Runner project configuration
# Docs: https://github.com/rileyhilliard/rr/blob/main/docs/configuration.md

# Schema version (for future migrations)
version: 1

# ─────────────────────────────────────────────────────────────────────────────
# HOST REFERENCES
# Reference hosts defined in ~/.rr/config.yaml
# ─────────────────────────────────────────────────────────────────────────────

# List of hosts this project can use for load balancing
# If omitted, all global hosts are available
hosts:
  - mini
  - gpu-box

# A single host applies when the hosts list is empty or omitted.
# host: mini

# Overrides defaults.local_fallback from the global config.
# With a non-never mode and no hosts listed here, rr runs locally.
local_fallback: on-unreachable

# Overrides defaults.rewrite_paths from the global config
rewrite_paths: true

# setup is prepended to tasks and ad-hoc commands (after host setup_commands).
# env applies to tasks: host env < project defaults env < task env.
# hosts is the hosts: list of every task that has none; it doesn't affect rr run.
defaults:
  hosts: [mini, gpu-box]
  setup:
    - source .venv/bin/activate
  env:
    PYTHONUNBUFFERED: "1"

# Tools every host must have before sync (checked in the requirements phase)
require: [python3, uv]

# ─────────────────────────────────────────────────────────────────────────────
# SYNC
# Configure file synchronization behavior
# ─────────────────────────────────────────────────────────────────────────────

sync:
  # Translate .gitignore into rsync filter rules (default: true)
  respect_gitignore: true

  # Patterns to exclude from sync (not sent to remote)
  # Uses rsync pattern syntax. A custom list replaces the defaults below.
  # .git, .venv and node_modules are bare patterns because in a linked
  # worktree .git is a file and node_modules may be a symlink.
  exclude:
    - .git
    - .venv
    - __pycache__/
    - "*.pyc"
    - node_modules
    - .mypy_cache/
    - .pytest_cache/
    - .ruff_cache/
    - .DS_Store
    - "*.log"
    - .claude/
    - .cursor/
    - .aider/
    - .copilot/

  # Patterns to preserve on remote (not deleted even if missing locally)
  # Useful for: virtual environments, downloaded data, build caches
  preserve:
    - .venv/
    - node_modules/
    - data/
    - .cache/

  # Extra rsync flags (optional)
  # Common additions: --compress, --info=progress2
  flags: []

  # Delete preserved remote dirs when a lockfile changes locally, so a stale
  # node_modules/.venv isn't reused. Defaults cover bun, npm, yarn, pnpm,
  # poetry and pipenv lockfiles.
  invalidations:
    - lockfile: bun.lock
      dirs: [node_modules/]

  # Linked git worktrees sync to "<repo>@<worktree>" instead of "<repo>"
  # (default: true)
  worktree_isolation: true

  # After each sync, remove the dirs on that host nothing needs any more:
  # deleted worktrees, deleted checkouts, idle ones (default: true). See rr prune.
  prune_worktrees: true

# ─────────────────────────────────────────────────────────────────────────────
# LOCK
# Who may use a host: one run at a time, or as many as the host has slots
# ─────────────────────────────────────────────────────────────────────────────

lock:
  # Enable/disable locking (default: true)
  enabled: true

  # How long to wait for a single host's lock before giving up
  timeout: 5m

  # With multiple hosts, how long to cycle through them when all are locked
  wait_timeout: 5m

  # A lock whose info.json hasn't been touched for this long is stale.
  # Holders heartbeat every 30s, so this only trips when the holder died.
  stale: 90s

  # Parent directory for the lock on the remote (lock is <dir>/rr.lock/).
  # Coordination is path-based: projects share a lock only if they use the
  # same dir on the same host. Different lock.dir values mean separate locks.
  dir: /tmp/rr-locks

# ─────────────────────────────────────────────────────────────────────────────
# TASKS
# Named command sequences (like Makefile targets)
# Run with: rr <taskname>
# ─────────────────────────────────────────────────────────────────────────────

tasks:
  # Simple task: single command
  build:
    run: make build

  # Task with description (shown in rr --help)
  test:
    description: Run all tests
    run: pytest -n auto
    timeout: 20m          # stops the command, exit 124
    replaces: [pytest]    # rr hook sends agents that run this locally to the task

  # Sharded task: the whole suite is split over the hosts, a run with args isn't
  test-web:
    run: npx vitest run {args}   # each shard gets --shard=i/N
    setup: npm ci                # once per host, before the command
    shards: 4

  # Task restricted to specific hosts
  train:
    description: Run ML training job
    hosts: [gpu-box] # Only runs on hosts with GPU
    run: python train.py
    env:
      WANDB_MODE: offline
    exclusive: true  # has the host to itself, even if it has slots

  # Multi-step task
  ci:
    description: Full CI pipeline
    steps:
      - name: lint
        run: ruff check .

      - name: typecheck
        run: mypy .

      - name: test
        run: pytest -n auto
        on_fail: continue # Keep going even if tests fail

      - name: build
        run: make build

  # Dependencies run first; a {parallel: [...]} item runs as one concurrent stage
  release:
    depends: [{parallel: [test-unit, test-integration]}, build]
    run: make release

  # Parallel group: subtasks are spread across hosts by internal/parallel
  test-all:
    parallel: [test-unit, test-integration]
    setup: uv sync        # once per host, before any subtask
    fail_fast: false
    max_parallel: 0       # 0 = unlimited

  test-unit:
    run: pytest tests/unit {args}   # {args} / {args:-default} placeholders
    pull: [coverage.xml]            # fetched pass or fail; via test-all it lands in ./test-unit/

  test-integration:
    hosts: [gpu-box]                # pins this subtask, honored in parallel runs too
    run: pytest tests/integration
```

### Schema Design Decisions

| Decision                   | Rationale                                        |
| -------------------------- | ------------------------------------------------ |
| `exclude` not `excludes`   | Matches rsync terminology, reads naturally       |
| `preserve` not `preserves` | Consistent with `exclude`                        |
| `dir` not `workdir`        | Shorter, still clear                             |
| `steps` not `commands`     | Implies ordered sequence, matches CI terminology |
| `on_fail` not `on_failure` | Shorter, common in CI configs                    |
| `stale` not `stale_after`  | Context makes it clear                           |

### Minimal Config

For the simplest case, you need at least one host in your global config:

```yaml
# ~/.rr/config.yaml
hosts:
  mini:
    ssh: [mini-local, mini]
    dir: ~/projects/${PROJECT}
```

A project config (`.rr.yaml`) is optional. Everything else has sensible defaults. This enables:

```bash
rr run "pytest"
rr run "make build"
```

### Zero-Config Mode

There is no interactive setup inside `rr run`. With no hosts in `~/.rr/config.yaml`, `config.ResolveHosts` returns a config error that points at `rr init` (no project config) or `rr host add` (project config present). The exception is local mode: if `local_fallback` is set to a non-`never` mode and there are no hosts, or the project sets `local_fallback` without listing hosts, commands run locally with no sync or lock.

---

## Technical Architecture

### Language Choice: Go

**Decision**: Build in Go, not TypeScript or Python.

**Rationale:**

| Factor                     | Go                         | TypeScript                | Python                  |
| -------------------------- | -------------------------- | ------------------------- | ----------------------- |
| Single binary distribution | ✅ Yes                     | ❌ Needs Node.js          | ❌ Needs Python         |
| Cross-compilation          | ✅ Trivial                 | ⚠️ Possible but complex   | ❌ Difficult            |
| Startup time               | ✅ ~10ms                   | ❌ ~200-500ms             | ❌ ~100-300ms           |
| SSH libraries              | ✅ golang.org/x/crypto/ssh | ⚠️ ssh2 (native bindings) | ✅ Paramiko             |
| CLI frameworks             | ✅ Cobra (excellent)       | ✅ Commander/yargs        | ✅ Click/Typer          |
| Concurrency                | ✅ Goroutines              | ⚠️ Event loop limits      | ⚠️ Threading is awkward |

The killer feature is **single binary distribution**. Users run `brew install rr` or download a binary—no runtime dependencies. This matches the "just works" philosophy.

Go's SSH library means probing, locking and command execution don't shell out to `ssh`, giving us better error handling, connection reuse, and cross-platform consistency. File transfer is the exception: `rr sync` and `rr pull` run the system `rsync`, which uses the system `ssh` with a ControlMaster socket under `/tmp/rr-ssh-<uid>` so repeated transfers reuse one connection. The socket's name is `%C` (`ssh`'s hash of the host, port, user and jump host) plus a hash of the `ssh` entry and rr's working directory. A `ProxyCommand` can pick its target from either, and two targets must never share a socket.

### System Architecture

```mermaid
flowchart TB
    subgraph cli["CLI Layer"]
        cmd[Command Parser<br/>Cobra]
        cfg[Config Loader<br/>Viper]
        comp[Completions<br/>bash/zsh/fish]
    end

    subgraph core["Core Engine"]
        host[Host Selector]
        sync[Sync Engine]
        exec[Command Executor]
        lock[Lock Manager]
        par[Parallel Orchestrator]
    end

    subgraph output["Output Layer"]
        stream[Stream Handler]
        fmt[Formatters]
        tui[TUI Components<br/>Bubble Tea]
    end

    subgraph transport["Transport Layer"]
        ssh[SSH Client<br/>golang.org/x/crypto]
        local[Local Executor]
    end

    subgraph setup["Setup & Diagnostics"]
        keys[SSH Key Manager]
        doctor[Doctor Checks]
    end

    cmd --> host
    cmd --> par
    cfg --> cmd
    comp --> cmd
    host --> lock
    lock --> sync
    host --> exec
    par --> host
    par --> lock
    par --> sync
    sync --> ssh
    exec --> ssh
    exec --> local
    ssh --> stream
    local --> stream
    stream --> fmt
    fmt --> tui
    keys --> ssh
    doctor --> ssh
    doctor --> cfg

    style cli fill:#dbeafe,stroke:#3b82f6,stroke-width:2px
    style core fill:#dcfce7,stroke:#10b981,stroke-width:2px
    style output fill:#fef3c7,stroke:#f59e0b,stroke-width:2px
    style transport fill:#fce7f3,stroke:#ec4899,stroke-width:2px
    style setup fill:#f3e8ff,stroke:#a855f7,stroke-width:2px
```

### Component Responsibilities

**CLI Layer**

- Parse commands and flags using Cobra
- Load the global and project YAML files with Viper and merge them into a `config.ResolvedConfig` (no environment-variable overrides)
- Register each task in `.rr.yaml` as a top-level Cobra command at startup, which is how task names show up in completions
- Rewrite local absolute paths in commands to the remote project dir (`pathrewrite.go`)
- Emit structured JSON phase and result events, or pretty output with `--pretty` (`phase_reporter.go`, `json.go`)
- Tee command output to a per-run log and extract test summaries from it (`runlog.go`)
- Validate inputs before passing to core
- Point coding agents from local commands to the task that replaces them (`rr hook`, decided in `internal/hook`)

**Core Engine**

- **Host Selector**: Resolve which hosts the project may use, try each host's SSH aliases in order, with one login per connection, cache the connection, handle local fallback. Multi-host load balancing (try-lock each host, idle ones first and then those with a free slot, wait when all are busy) lives in `internal/cli/loadbalance.go`.
- **Sync Engine**: Build the rsync command with excludes/preserves and `.gitignore` filters, invalidate stale install dirs, write the `.rr-source` provenance marker, remove synced dirs nothing needs any more, show progress
- **Command Executor**: Execute commands via SSH or locally, handle streaming output, run task steps
- **Lock Manager**: Acquire/release the per-host lock or a slot of it, heartbeat while held, reclaim stale and dead-holder locks, handle timeout. `internal/lock` decides who may have a host, and `internal/lock/script` has the shell scripts that change one. Start with the two packages' `doc.go` files: where things are, the files on the host, and what always has to hold for them
- **Parallel Orchestrator**: Decide which host runs which subtask next, longest first, and share hosts with other runs (`internal/parallel`)

**Output Layer**

- **Stream Handler**: Multiplex stdout/stderr, buffer lines, tee raw output to the run log, survive broken pipes
- **Formatters**: Parse output for known tools (pytest, jest/vitest, go test, Playwright, node --test, bun test), extract counts and failures
- **TUI Components**: Progress indicators, spinners, colored output using Bubble Tea

**Transport Layer**

- **SSH Client** (`pkg/sshutil`): Dial using `~/.ssh/config` settings (including ProxyCommand, and ProxyJump through the system `ssh -W`), agent and key-file auth, exec/stream/PTY/interactive/shell modes. While commands stream, one extra session per connection runs a watcher that stops them if rr dies, and each command starts with a guard that does so until the watcher is up (`watcher.go`)
- **Local Executor**: os/exec wrapper for bare local execution (`--local`, local mode and fallback with no local host); stops the command on cancel with SIGINT, then SIGKILL after 3s

**Setup & Diagnostics**

- **SSH Key Manager**: Check for keys, generate if needed, run ssh-copy-id
- **Doctor Checks**: Validate config, test connectivity to the project's hosts, check local rsync, check `require:` tools and remote rsync (`--requirements`), compare shell PATHs (`--path`), flag worktrees that share a remote dir, and `slots` that `lock.enabled: false` turns off. SSH key and agent checks are skipped when every host in scope is local. Checks are graded by whether a run would fail, and doctor exits 1 only on a failure
- **Requirements and provisioning**: `internal/require` checks `require:` tools on the remote (cached per host) before sync; `rr provision` installs missing ones with the installers in `internal/exec/provision.go`

### Package Dependencies

This diagram shows the main internal packages and their key imports. Leaf utility packages (`errors`, `util`, `logger`, `tty`) are left out:

```mermaid
flowchart TB
    subgraph entry["Entry Point"]
        cmd[cmd/rr]
    end

    subgraph cli_layer["CLI Layer"]
        cli[internal/cli]
    end

    subgraph orchestration["Orchestration"]
        parallel[parallel]
        deps[deps]
    end

    subgraph core["Core Packages"]
        host[host]
        sync[sync]
        lock[lock]
        exec[exec]
        config[config]
        require[require]
    end

    subgraph features["Feature Packages"]
        monitor[monitor]
        doctor[doctor]
        setup[setup]
        hook[hook]
        output[output]
        ui[ui]
    end

    subgraph infra["Infrastructure"]
        sshutil[pkg/sshutil]
    end

    cmd --> cli

    cli --> parallel
    cli --> deps
    cli --> host
    cli --> sync
    cli --> lock
    cli --> exec
    cli --> config
    cli --> require
    cli --> monitor
    cli --> doctor
    cli --> setup
    cli --> hook
    cli --> output

    parallel --> host
    parallel --> lock
    parallel --> sync
    parallel --> output
    deps --> exec
    deps --> host

    hook --> config
    host --> config
    host --> sshutil
    sync --> host
    lock --> host
    exec --> host
    require --> exec
    monitor --> host
    monitor --> lock
    doctor --> host
    doctor --> require
    output --> ui

    style entry fill:#1e3a8a,stroke:#60a5fa,stroke-width:2px,color:#dbeafe
    style cli_layer fill:#14532d,stroke:#34d399,stroke-width:2px,color:#dcfce7
    style orchestration fill:#3b0764,stroke:#c084fc,stroke-width:2px,color:#f3e8ff
    style core fill:#78350f,stroke:#fbbf24,stroke-width:2px,color:#fef3c7
    style features fill:#164e63,stroke:#22d3ee,stroke-width:2px,color:#cffafe
    style infra fill:#831843,stroke:#f472b6,stroke-width:2px,color:#fce7f3
```

**Key dependencies:**
- `cmd/rr` is the entry point, calls `internal/cli`
- `cli` orchestrates everything; `workflow.go` drives the connect, lock, requirements and sync phases shared by `run`, `exec`, `sync` and tasks
- `parallel` runs parallel task groups and reuses `host`, `lock` and `sync` per host worker; `parallel/logs` writes run logs for both parallel and single runs
- `deps` resolves `depends:` chains into stages and runs them through `exec`
- `host` uses `pkg/sshutil` for SSH operations
- `sync`, `lock`, `exec`, `monitor` and `doctor` all take a `host.Connection`

### The `rr run` Command Flow

This sequence diagram shows what happens when you run `rr run "make test"`. Phases 1 through 5 live in `SetupWorkflow` (`internal/cli/workflow.go`) and are shared with `exec` (which skips sync), `sync` (which skips execution) and task commands. `Run` in `internal/cli/run.go` handles the rest.

```mermaid
sequenceDiagram
    participant User
    participant CLI as cli/run.go + workflow.go
    participant Config as config
    participant Host as host/selector
    participant Lock as lock
    participant Sync as sync
    participant Exec as sshutil / exec

    User->>CLI: rr run "make test"

    rect rgb(30, 58, 138)
        Note over CLI,Config: Phase 1: Load Config
        CLI->>Config: LoadResolved() + ValidateResolved()
        Config-->>CLI: global + project config
    end

    rect rgb(20, 83, 45)
        Note over CLI,Host: Phase 2: Select Host + Connect
        CLI->>Host: Select(preferredHost)
        Host->>Host: DialAliases (in order, one login)
        Host-->>CLI: Connection (or local fallback)
    end

    rect rgb(88, 28, 135)
        Note over CLI,Lock: Phase 3: Acquire Lock
        CLI->>Lock: Acquire(conn, lockCfg, command)
        alt Lock acquired
            Lock-->>CLI: Lock handle
            CLI->>Lock: StartHeartbeat()
        else Lock held by other
            Lock->>Lock: Poll every 2s until lock.timeout
        end
    end

    rect rgb(55, 65, 81)
        Note over CLI: Phase 4: Check Requirements
        CLI->>Exec: require.CheckAll (project + host + task require:)
    end

    rect rgb(120, 53, 15)
        Note over CLI,Sync: Phase 5: Sync Files
        CLI->>Sync: SyncWithOptions(conn, projectRoot, syncCfg, opts)
        Sync-->>CLI: invalidated / warn / pruned callbacks, then synced
    end

    rect rgb(131, 24, 67)
        Note over CLI,Exec: Phase 6: Execute Command
        CLI->>CLI: RewriteLocalPaths + subdir cd + BuildRemoteCommand
        CLI->>Exec: ExecStreamContext(fullCmd)
        Exec-->>User: raw output (teed to ~/.rr/logs/run-*/output.log)
        Exec-->>CLI: exit code
    end

    CLI->>Sync: Pull (only with --pull)
    CLI->>Lock: Release()
    CLI->>CLI: attachRunOutcome (summary, failures from run log)
    CLI->>User: result event (or pretty summary) + exit code
```

**Phase summary:**
1. **Load Config** - Find and parse `.rr.yaml` (walking up from the cwd) and `~/.rr/config.yaml`, then decide the execution target once (`resolveExecTarget` in `internal/cli/target.go`). `--local` and local mode skip host selection and report a connect `complete` event with `details.reason` `local_flag` or `local_mode`; they need no hosts configured. With a local host in the global config they run on its connection (`host.LocalRunConnection`), so they lock it and skip sync as `in_place`; without one they run bare, with no lock and sync skipped as `local`
2. **Select Host** - Dial the host's SSH aliases in order and log in to the first that works
3. **Acquire Lock** - Take the per-host lock, or one slot of a host that has several, and start the 30s heartbeat
4. **Check Requirements** - Verify `require:` tools exist on the remote; fail with `DEPENDENCY_MISSING` and a pointer to `rr provision`
5. **Sync Files** - `SyncWithOptions` deletes invalidated install dirs, writes `.rr-source` before and after it rsyncs the project root (before, so that another machine's cleanup never takes the directory for an unused one mid-sync), and runs a prune pass, reporting each through `SyncOptions` callbacks. Every caller (`rr run`, `rr sync`, parallel workers) gets all of these steps
6. **Execute** - Rewrite local paths, `cd` into the matching subdirectory, run the command, stream output, capture exit code
7. **Cleanup** - Pull files if requested, release lock, extract test results from the run log, emit the result

Locking happens before sync so a run never rewrites files under another run's command. With more than one host and no `--host`/`--tag`, phases 2 and 3 are merged into `setupWorkflowLoadBalanced` (`internal/cli/loadbalance.go`): each host is connected and `lock.TryAcquire`d in priority order, and the first idle one wins. If there's none, a second pass takes the first with a free slot, except for an exclusive run. Only the host that won is synced. When no host can take the run, the `local_fallback` mode decides: `always` runs locally (after waiting `lock.wait_timeout` if a holder is on this machine), otherwise rr joins each locked host's queue and cycles through them until `lock.wait_timeout`, then errors. When no host can be reached at all, a `local_fallback` other than `never` runs locally with reason `hosts_unreachable`. A local fallback is reported loudly (a connect `warn` event, `details.fallback` in the result, repeated warning in pretty mode), and then locked by `lockPhase` like any run on the local host. Both waits take the workflow's context: Ctrl+C or SIGTERM ends them with an `ErrInterrupted` error (`INTERRUPTED`, exit 130 via `errorExitCode` in `internal/cli/root.go`), and an interrupted wait never falls back.

**Orphaned commands** (`pkg/sshutil/watcher.go`): sshd leaves a command without a PTY running when its connection goes away, and a dead rr can't signal it. So once a command's shell has reported its pid, `ExecStreamContext` puts it on the list of its connection's watcher, a `sh -c` script in a session of its own that reads the list from stdin. Every way out of `ExecStreamContext` takes the shell off again, including a cancelled command that's left to finish its cleanup. When stdin ends with shells still listed, the script finds the process groups under the ones that are still alive, sends them SIGTERM and, 3 seconds later, SIGKILL. Where the SSH server didn't give the shell a group of its own (Dropbear), it signals the processes instead. There's one watcher per connection, because parallel dependencies share a connection and sshd's `MaxSessions` counts it; if the host refuses a session, the watcher gives up its own. A `--tty` command doesn't need it (its PTY hangs up), and `ExecStream` (provisioning) isn't watched.

The watcher can't know a command before its pid has gone to rr and back, so rr could die first and leave it running (#351). A guard covers that time: `pidReporter.wrap` puts a small background process in front of every command, which checks once a second whether the login shell still has the sshd process it started with as its parent. When that's gone, the guard stops the command with the same script as the watcher. rr sends the guard's pid to the watcher, which ends it as it takes over; otherwise the guard ends with the command, or after a minute. When a canceled command is left to clean up, rr ends the guard itself. If the connection is gone before the guard is up, the command doesn't start. A guard needs a `ps` that lists parent pids, and does nothing without one.

**Path rewriting** (`internal/cli/pathrewrite.go`): unless `rewrite_paths: false`, absolute paths under the local project root in an ad-hoc command are replaced with the remote project dir (`RewriteLocalPaths`, boundary-aware, symlink-aware, tilde dirs become `$HOME` form). Task args are rewritten to `./`-relative form instead (`RewriteArgsToRelative`) because each host may use a different remote dir. Rewrites are reported in `details.path_rewrites`. `checkForeignPaths` warns about remaining `/Users/` or `/home/` paths outside the project, and rejects a command whose leading `cd` targets one of them that exists locally.

**Subdirectory mapping**: when invoked from a subdirectory of the project, ad-hoc commands `cd` into the same subdirectory on the remote (a soft `cd` that falls back to the project root, reported as `details.remote_cwd`). `--cwd` sets it explicitly and fails if it escapes the project root. Named tasks run from the project root.

**Run logs** (`internal/cli/runlog.go`): every run, exec and task tees raw output to `~/.rr/logs/<name>-<timestamp>/output.log` via `logs.OpenRunLog`, using the same directory layout and retention (`logs:` in the global config) as parallel runs. After the command finishes, `attachRunOutcome` reads back the tail of that log and calls `formatters.ParseRunOutcome` once to fill `details.summary`, `details.failures` and `details.no_tests`. While the run goes on, its directory holds a locked `.in-use` file that keeps cleanup away (`logs/inuse.go`); the system drops the lock when rr dies. `--tail N` reprints the last N log lines after the result. `rr logs` lists these directories and `rr logs clean` applies retention.

### Host Selection Flow

The host selector (`internal/host/selector.go`) resolves a host, then tries that host's SSH aliases through `DialAliases` (`internal/host/dial.go`). A host with `local: true` skips the dial: its connection carries a `LocalClient` (`internal/host/local.go`), which implements `sshutil.SSHClient` by running commands under the local shell, so the lock, requirement checks, command building and parallel workers treat it like any remote host. `Connection.InPlace()` (a local host or bare local execution) is what sync, prune and path rewriting check to skip themselves, and what switches pulls to a local copy; `config.ResolveHosts` sets a local host's `dir` to the project root. Runs rr puts on this machine by itself (`--local`, local mode, a fallback) get their connection from `host.LocalRunConnection`: the local host's connection when `config.LocalHost` finds one, with `LocalReason` set so the reason still reaches the output, or a bare `IsLocal` connection named `local` with no host config, client or lock. The selector gets the local host through `SetLocalHost`, so a fallback from an unreachable remote never carries that remote's config. `findAvailableHost` won't fall back while the local host is locked (`machineBusy`, through `host.LocalMachineConnection`).

```mermaid
flowchart TB
    start([Select Host]) --> cached{Cached connection<br/>alive?}
    cached -->|Yes| done([Return connection])
    cached -->|No| load[Resolve host<br/>--host, project hosts list, or first global host]

    load --> dial[Dial the SSH aliases in order<br/>next one after a failure or 500ms of silence<br/>probe_timeout each, default 2s]

    dial --> result{Any alias<br/>connected?}

    result -->|Yes| grace[Log in to one alias at a time]
    grace --> connected[Connected<br/>close losing dials]
    result -->|All failed| fallback{Local fallback<br/>enabled?}

    fallback -->|Yes| local[Use local execution]
    fallback -->|No| fail[Error: every alias failure<br/>aggregated with a suggestion]

    connected --> cache[Cache connection]
    local --> cache
    cache --> done

    fail --> error([Return error])

    style start fill:#1e3a8a,stroke:#60a5fa,stroke-width:2px,color:#dbeafe
    style done fill:#065f46,stroke:#10b981,stroke-width:2px,color:#d1fae5
    style error fill:#7f1d1d,stroke:#ef4444,stroke-width:2px,color:#fee2e2
    style connected fill:#065f46,stroke:#10b981,stroke-width:2px,color:#d1fae5
    style local fill:#78350f,stroke:#f59e0b,stroke-width:2px,color:#fef3c7
    style fail fill:#7f1d1d,stroke:#ef4444,stroke-width:2px,color:#fee2e2
    style cached fill:#374151,stroke:#9ca3af,stroke-width:2px,color:#e5e7eb
    style result fill:#374151,stroke:#9ca3af,stroke-width:2px,color:#e5e7eb
    style fallback fill:#374151,stroke:#9ca3af,stroke-width:2px,color:#e5e7eb
```

**Hosts that don't answer** (`internal/host/answer.go`): a host can accept SSH and then answer nothing. `Connection.Ask` and `host.Within` give each of rr's own commands `AnswerLimit` (20s) and close the connection of a host that takes longer, so later commands on it fail at once with the same error. That error wraps `sshutil.ErrNoAnswer`, and callers treat the host like one they can't reach. The user's command has no limit. The heartbeat runs beside it, so a heartbeat that times out never closes the connection.

**Login limits** (`internal/logins`): a loop around rr commands once hung a shared host, because every login runs the host's banner and login scripts. So each dial asks `logins.Default` first, by `ssh` entry. There are three rules, and no setting that turns them off:

- 20 logins within a minute are free, and further ones wait, one every 3 seconds. A host with `slots` gets that for each slot, for 5 at most: 100 a minute, then one every 0.6 seconds (`logins.WithSlots`, from `host.DialOptions.Slots`). Every login counts for everyone, and each rr goes by the allowance of its own config. Probes, `rr doctor`, `rr unlock` and `rr provision` always go by 20. Those who wait log in in the order they came (`line.go`).
- A login after which no command came back within 5 seconds is unanswered. After two in a row nobody logs in for 30 seconds, and then one rr may try. An answer clears it. A probe (`rr doctor`, `rr status`, `rr host add`) logs in without running a command, so it's never unanswered and clears nothing. After two unanswered logins it gets one login per 30 seconds of its own, which shows when a host is back.
- `rr ps`, `rr status` and `rr monitor --once` are refused with `RATE_LIMITED` after 20 looks at a host within a minute (`internal/cli/looks.go`). They only read, so an error that names a better command costs nothing. Commands that do work wait instead, since another agent may have used up the logins. Ctrl+C ends the wait (`host.DialOptions.Context`), and then neither another host nor the local fallback is tried.

The state is one empty file per login in `~/.rr/logins` (or a private directory under the temp directory), with the record in its name, so a killed rr still counts. A waiting rr has a file there too, with the time it came. The place counts only while rr holds the file's lock and has looked in the last 10 seconds, so an rr that was killed or suspended holds nobody up. Versions before `slots` ignore these files: they log in when a login is due, and the line goes on after them. If neither can be written, rr warns once and goes on without limits.

**Selection logic:**
1. Reuse the cached connection if it is for the requested host and answers a `keepalive@openssh.com` request
2. Resolve the host: `--host`, else the project's `hosts:` list (or `host:`), else all global hosts in alphabetical order
3. Dial the host's SSH aliases in order (e.g., `[mini-local, mini-tailscale]`) with `probe_timeout` each (default 2s, `--probe-timeout` overrides). The next alias starts when one fails or hasn't shown its host key after 500ms (`DefaultPreferenceGrace`), so a dead LAN address doesn't add a full timeout
4. Log in to one alias at a time, in the same order. Another one gets its turn only when a login fails or takes longer than 10s, which can be a prompt nobody has answered. Every login runs the host's banner and login scripts, so racing them would double that cost
5. If all fail and `local_fallback` is `on-unreachable` or `always`, execute locally
6. Otherwise, return one error listing every alias failure

The same `DialAliases` path backs the monitor's connection pool, so failover behaves the same in `rr run` and `rr monitor`. Choosing between hosts (as opposed to aliases of one host) is done by the load-balanced workflow described above, and for parallel tasks by `internal/parallel`.

### Lock Management

Locking prevents concurrent runs on shared remotes. The lock is a directory on the remote host (atomic mkdir) containing metadata about the lock holder. Some `mkdir` implementations (uutils coreutils, Ubuntu 26's default) can tell two racing runs they both created the directory, so a run holds the lock only once it has also created `info.json` with the shell's noclobber redirect (`set -C`), which the shell does as an exclusive create. Both commands report by exit code whether another run holds the lock or the host refused, so no second round trip can see a lock that has since been released. A run whose `mkdir` succeeded but finds another run's `info.json` waits like any other. There is one lock per host, not per project: by default only one rr command runs on a host at a time, since rr jobs usually saturate the machine. A host with `slots` can be [shared](#hosts-with-slots). The rest of this section is about a run that takes the whole host.

```mermaid
stateDiagram-v2
    [*] --> CheckDeadHolder: Acquire requested

    CheckDeadHolder --> RemoveLock: Holder has ended and none of its commands runs
    CheckDeadHolder --> CheckStale: Otherwise

    CheckStale --> StopJobs: info.json mtime older than lock.stale by the host's clock (90s if the holder has ended)
    StopJobs --> RemoveLock: What the holder left running is gone
    StopJobs --> Wait: It can't be stopped
    CheckStale --> CreateLock: Lock is fresh or absent
    CheckStale --> Wait: Another run is ahead in the queue

    RemoveLock --> CheckDeadHolder: Lock removed (warning emitted), or it changed hands meanwhile

    CreateLock --> LockAcquired: mkdir succeeds
    CreateLock --> Wait: mkdir fails, lock dir exists (held)
    CreateLock --> CreateLock: mkdir fails, no lock dir (just released), up to 3 tries
    CreateLock --> Failed: still no lock dir, or info.json can't be written

    Wait --> CheckDeadHolder: 2s elapsed
    Wait --> Timeout: lock.timeout exceeded
    Wait --> Interrupted: context cancelled (Ctrl+C, SIGTERM)

    LockAcquired --> Heartbeat: StartHeartbeat()
    Heartbeat --> Heartbeat: touch info.json every 30s
    Heartbeat --> [*]: Release() stops heartbeat, rm -rf lock dir if it's still ours
    Timeout --> [*]: Error names the holder and suggests rr unlock
    Interrupted --> [*]: ErrInterrupted, nothing ran
    Failed --> [*]: ErrLockFailed with the host's own message

    style LockAcquired fill:#dcfce7,stroke:#10b981,stroke-width:2px
    style Timeout fill:#fee2e2,stroke:#ef4444,stroke-width:2px
    style Failed fill:#fee2e2,stroke:#ef4444,stroke-width:2px
```

A timeout is `ErrLock` (`LOCK_HELD`): another run has the host, and waiting or `rr unlock` can help. A lock the host can't create, write or remove is `ErrLockFailed` (`LOCK_FAILED`), where waiting doesn't help. A lock command that never ran because the connection dropped is `ErrSSH`. In a pool, a host with either of the last two drops out like one that can't be reached: the load-balanced workflow tries the others, and a parallel worker leaves the queue to the others. With no host left, the run or its subtasks fail with the lock error.

**Lock file structure:**

```
/tmp/rr-locks/rr.lock/     # <lock.dir>/rr.lock, lock.dir defaults to /tmp/rr-locks
├── info.json              # {"user", "hostname", "started", "pid", "command", "machine_token", "dir", "jobs", "job_pgid", "job_started", "stopping"}
├── key.<random>           # the holder may start commands while this is here
├── job.<random>           # one per command: its login shell's pid and when it started
└── stopped.<pid>          # that shell was told to stop, or runs under --tty
```

- **Staleness** is judged by `info.json`'s mtime against the host's own clock, so a client whose clock is off can't take a live lock. It falls back to the `started` field when `stat` fails. The holder's heartbeat touches the file every 30s and keeps trying after an SSH failure, so a lock goes stale (default 90s) when the holder is gone, frozen, or asleep. An SSH connection's sessions are limited (10 by default), so a dependency group runs at most 7 tasks at once to leave one for the heartbeat and one for the load samples.
- **Dead-holder reclaim**: when `info.json` shows the lock came from this machine (matched by a per-machine token, not hostname alone) and its PID is no longer running, the lock is removed without waiting for the stale threshold, once none of its commands runs on the host.
- **Jobs on record** (`pkg/sshutil/jobs.go`): the holder may be gone, or only asleep, while its command runs on. So each command an SSH run starts, each rsync server, and each command that changes the project directory for a sync writes a job file into the lock directory and then checks that the run's key is still there. A run that takes over removes the key first and then reads the job files, so a command is either found or doesn't start. A command whose job file can't be written, on a full disk for example, doesn't start either, since nobody could tell then that it runs. All of it is part of the shell command that runs the job, so it costs no round trip. `CheckJobs` tells whether any job runs and `StopJobs` stops them (SIGTERM, SIGKILL after 3 seconds). A pid counts only if `ps` says its process is as old as the job file says. What a finished command left in the background isn't a job.
- **Ctrl+C during a cleanup**: if the canceled command is still running when `rr` ends, `Release` leaves the lock in place with `stopping` set. It counts as an ended holder on every machine: the next run takes it once the command is done, or stops the command after 90 seconds (`leftoverLimit`).
- **Losing the lock**: `Lock.Lost` tells a run that another one took over. A refused command returns `ErrLock`. The workflow sets `lock_lost` on the result and, for a failed command, `details.error`; a parallel worker leaves the run with `lock_lost`.
- **Removal** (`removeLockHeldBy`): taking a stale or dead lock and releasing one's own go through one command on the host. It removes the lock only if `info.json` is still what the run read before and, for a stale lock, is still old. A guard file in the lock directory (`removing.1`, created with `set -C`) lets one run do this at a time (after a removal that died and left its guard, the next one uses `removing.2`), and the directory is renamed before it's deleted. With the check and the `rm` in separate commands, two runs that found the same stale lock could both end up with the host. rr 0.31.1 and older still work that way.
- **Local jobs**: a local host's command runs in its own session, so it outlives a SIGKILLed rr. Once it starts, `LocalClient.SetOnStart` reports its pid (which is its process group) and `Lock.SetJobPGID` adds it to `jobs` in `info.json`, with the time so that a reused pid isn't taken for the job. Commands of a `depends` group run at the same time, and each is in the list. The last one is in `job_pgid` and `job_started` too, for an rr that doesn't know `jobs`. While one of those groups is alive the holder counts as alive (`IsDeadLocalHolder`) and the lock is never stale (`HasLiveLocalJob`), however old the heartbeat. `rr monitor` applies the same rule.
- **Waiting**: `Acquire` polls every 2s (`retryInterval`). `WithWaitFunc` reports the holder once, on the first failed attempt, which the workflow turns into the `lock` `waiting` event or the spinner label. `WithContext` makes the wait return `InterruptedError` (`ErrInterrupted`) when the context is done. Waiters queue (`queue.go`): each keeps a ticket file in `rr.queue/`, next to `rr.lock/`, named by the host's clock and refreshed on every poll, and only the run with the oldest live ticket tries the `mkdir`. A ticket that isn't refreshed for 20s is dropped. Its name also has the pid and a hash of the machine token, so runs on the same machine drop the ticket of a killed run right away. It holds the run's command and directory, which `rr ps` lists (`ReadUsage` in `read_usage.go`). The queue sets the order only; `rr.lock/` still decides who holds the host, so a client that ignores the queue can cut in but can't run beside the holder.
- **Release**: `Release` runs once. Runs release when the command finishes and again when the workflow closes; a second removal could delete a lock another run took in between, and later `UpdateCommand`/`SetJobPGID` writes are skipped for the same reason. All three first read `info.json` and leave a lock that names another run alone, which happens when this machine slept past `lock.stale`.
- **Non-blocking variant**: `lock.TryAcquire` returns `lock.ErrLocked` at once, also for a free lock that other runs are queued for. The load-balanced workflow uses it to move to the next host. Once every host is locked it retries with a ticket from `JoinQueue` on each (`WithTicket`).
- **Yield** (`yield.go`): gives a held host to the runs of other directories that are queued for it, then takes it back. The resuming run writes its queue ticket before it lets go, so it's behind those runs and ahead of any that arrive later. Runs of its own directory are held back meanwhile, since they would sync over its files. It waits up to an hour to get the host back, whatever `lock.timeout` says. When nobody waits, the lock is never released. On a shared host it gives up its slots only if a waiting run needs them, and comes back with one.
- **Parallel runs**: each host session takes the lock with the blocking `Acquire` before it takes a subtask, holds it while there are subtasks for the host, and calls `Yield` between them. On a shared host it takes more slots with `AddSlot` and gives them back with `DropSlot`. `UpdateCommand` runs as each subtask starts, so `rr ps`, `rr monitor` and lock errors show the current ones. The wait ends when no pending subtask may run on the host, on `fail_fast`, or on Ctrl+C. While another host of the run is at work, the wait goes on past `lock.timeout` (`WithPatience`). A session whose lock wait fails exits and runs nothing more on that host.
- **Manual release**: `rr unlock [host]` (or `--all`) releases every run on the host, stale ones too: one whose command can't be stopped stays in the way. `--slot N` releases one run of a shared host.

#### Hosts with slots

A host whose config has `slots: N` (`Host.SlotCount`) can be shared by N runs. A run takes either one slot or, with `exclusive`, the whole host. Taking the whole host works as described above and leaves the same files, so an rr that doesn't know slots can share a host as long as every client has `slots: 1`. A shared lock uses the same directory with more in it:

```
/tmp/rr-locks/
├── rr.lock/
│   ├── info.json          # the group, for older rr versions. Every sharing run touches it
│   ├── shared             # how many slots there are
│   └── runs/<dir key>/    # one per run
│       ├── info.json, key.*, job.*, stopped.*, removing.*   # as in rr.lock for a single run
│       ├── dir            # the run's directory as the host resolves it
│       ├── slot.<n>       # one per slot it has, empty
│       └── retired        # there once another run has begun to take it over
├── rr.mutex.<n>           # held for milliseconds while the above changes
└── rr.queue/              # tickets
```

- **Joining** takes the same `slots` value as the run that opened the host, a free slot, and a directory that no active run uses, contains or is inside of. `<dir key>` is a hash of the directory as `pwd -P` resolves it on the host, so one directory can't be in `runs/` twice however it's spelled. The run directory is written elsewhere and moved in with one rename, so a run is either complete or not there.
- **The mutex** keeps two commands from changing a shared lock at once. It's a file with the shell's pid, hard-linked into place, which fails if it exists. Everybody who takes it runs on the host, so a waiter checks whether the owner is alive and doesn't guess from its age. A guard left by a dead process is skipped for the next number, never deleted, and only after it's been read twice.
- **Per run**: `Lock.Dir` is the run's own directory, so the heartbeat, the lost-lock check, `UpdateCommand` and the job records work on one run. The heartbeat touches the group's `info.json` as well.
- **Taking over one run** has three steps: mark it `retired` under the mutex, stop its jobs outside it, and move it out under the mutex again. From the mark on it has lost the host, even if it wakes up. If its jobs can't be stopped it keeps its slots and its directory, and the next run tries again. If rr dies halfway, the next run carries on from the mark. The last run to go removes `rr.lock`.
- **Who may go next** (`admission.go`, `demand.go`) is a pure function of what the host says about its lock and queue (`hoststate.go`, one round trip). Runs go in the order they came. A ticket's JSON says whether its run wants a slot, at which value, or the whole host. A shared run goes when every run ahead of it wants a slot at the same value too and there are more free slots than such runs. A ticket whose directory is in use is set aside: it keeps its place and nobody waits for it. That's what keeps an exclusive run from starving and a second run of one directory from blocking the others.
- **Several hosts**: a run that needs an empty host counts on one of them, the one with the fewest runs, and its other tickets say `elsewhere`. Runs may still join those hosts. A parallel run asks each of its hosts separately and doesn't do this, so while an exclusive subtask waits, the slots on the other hosts it waits for can stay free.
- **Older versions**: the group's `info.json` has pid 0, which never looks dead, and goes stale only when no sharing run is alive. So an older rr waits until all of them are gone. Its ticket has no `real_dir` and counts as needing the whole host. If all runs went stale it removes the lock without knowing about the jobs in `runs/`.
- **Reading** (`usage.go`, `wait_text.go`): `rr ps`, `rr unlock`, `rr monitor` and the waiting messages go by the runs in `runs/` and never show the group's `info.json`. `Wait` has the reason a run can't have the host (`held`, `full`, `same_dir`, `slots_value`, `exclusive` or `line`) and every holder.
- **The slot in the command** (`internal/exec/slot.go`): `Slot.Export` puts `RR_SLOT` and `RR_SLOTS` in front of each command, before its setup, and `Slot.Env` drops them from `env:`. The logged and recorded command stays as it was.

### Sync Details

`sync.SyncWithOptions` (`internal/sync/sync.go`) wraps the rsync call with a few steps that keep the remote mirror honest:

1. **Remote directory check** (`ensureRemoteDir`): creates the host's `dir` and refuses it if it's `/`, the login user's home directory or a parent of it, because rsync's `--delete` would wipe it. It runs on the host, which is the only place that knows where the path leads, and before anything is deleted. Dry runs refuse too. A `dir` with a control character, a leading `~name`, a wildcard (`*`, `?`), a `$` or a backtick is refused before anything runs on the host. `rr host remove` runs the same check (`CheckRemoteDir`) before it deletes the `dir`.
2. **Lockfile invalidation** (`InvalidateStaleDirectories`, called by `SyncWithOptions` before rsync, so callers never run it themselves): for each `sync.invalidations` entry whose lockfile is newer than the remote dir, the listed remote dirs (usually preserved `node_modules/` or `.venv/`) are deleted so the next install starts clean. A remote dir that doesn't exist is skipped, which makes a repeat call a silent no-op.
3. **Provenance check**: the remote root holds a `.rr-source` marker (`internal/sync/marker.go`) with the source path, hostname, machine ID or clone ID, branch, HEAD and worktree of the last sync, plus what cleanup goes by: the remote dir's name, whether the project allows pruning, whether several checkouts share the dir, and when a run that didn't sync (`rr exec`) last used it. The machine ID (a hash of the hardware UUID on macOS, `/etc/machine-id` on Linux) identifies the machine, since macOS renames the hostname per network. On a machine without one, as in most slim containers, the marker gets a `clone_id` instead: a random ID kept in `<git-common-dir>/rr-clone-id`. It belongs to the clone because pruning trusts the clone's worktree list, and two containers that share a home directory can have different clones. A matching clone ID counts as the same machine; otherwise, and for older markers, the hostname decides. If it names a different tree or machine, sync emits a `source_mismatch` warning before overwriting. That sync runs rsync with `--checksum`, because two checkouts can have different files of the same size and time. The marker says `mixed` until the sync is done, so one that's cut short compares checksums again. rsync is told to protect the marker so `--delete` never removes it.
4. **rsync**: `BuildArgs` combines excludes, preserves (protected from `--delete`), extra `flags`, and, with `respect_gitignore`, explicit `+`/`-` filter rules translated from the top-level `.gitignore` so negations, and patterns anchored by a slash, behave like git's.
5. **Marker write**: `.rr-source` is written right before rsync starts and again after it succeeds.
6. **Cleanup**: with `sync.prune_worktrees` (default on), `Prune` (`internal/sync/prune.go`) looks at the dirs beside the project's own, if the host's `dir` ends in `${PROJECT}`. `remote_dirs.go` lists them with their markers in one round trip, `cleanup.go` decides which are garbage (`worktree_gone`, `source_gone`, `idle` after `defaults.prune_idle_days`, 14 by default) without touching the host, and `trash.go` moves each into `.rr-trash-<uid>` and deletes the trash in the background, so a big `node_modules` doesn't hold up the sync. When a rule can't tell, the dir stays. Dirs whose marker names another machine are left alone. `source_gone` and `idle` go by a marker from rr 0.30 or older only for an explicit `rr prune`. It runs only while the run holds the host's lock (`SyncOptions.GuardRemoval`, which comes from the lock), since a marker can't tell that another run is using its dir. On a shared host the move to the trash happens under the host's mutex, after a check of the active runs' directories (`Lock.GuardRemoval`), and a dir in use is skipped. A run registers its directory before it syncs, so one that has just joined is covered. A failed pass is a warning and never fails the sync.

**Worktree isolation** (`internal/config/expand.go`): in a linked git worktree, `${PROJECT}` expands to `<repo>@<worktree>` so each worktree syncs to its own remote dir instead of clobbering the main checkout. `sync.worktree_isolation: false` turns this off. `rr status` shows the remote dir per host, `rr doctor` warns when a worktree shares the main checkout's dir, and `rr prune [--dry-run] [--host]` runs the cleanup on every project host, taking each host exclusively. It skips busy hosts, reports them and exits 1.

**Pull** (`internal/sync/pull.go`): `rr pull <patterns>`, `--pull` on run/exec, and a task's `pull:` list rsync files back from the remote project dir, comparing contents (`--checksum`). Globs expand on the remote. Pulls after a command run whether it passed or failed, and a pull failure is reported without failing the run. The run holds the host's lock until its pull ends (`pullThenRelease` in `internal/cli/workflow.go`), so a waiting run can't sync over the files being copied; Ctrl+C or SIGTERM stops the pull and exits 130. `rr pull` takes no lock. In a parallel run, `subtaskPuller` (`internal/cli/parallel_pull.go`) pulls each subtask's files through the orchestrator's `AfterTask` hook, while its host is still locked and before that host starts a subtask whose `pull:` paths overlap, from the host and alias the subtask used, into `<dest>/<stem>/`, where `<stem>` is the subtask's log file name without `.log` (`logs.TaskLogPath`), so every pull directory is unique. It emits `pull` phase events with `details.task`, and pulls nothing once Ctrl+C has stopped the run. A run or subtask that ran in place (a local host, `--local`, a fallback) has its files on this machine already: `PullInPlace` (`internal/sync/pull_inplace.go`) copies them from the project dir with a local rsync, and a pull whose dest is the project dir is reported `skipped` with `reason: same_dir`.

### Tasks and Dependencies

Tasks from `.rr.yaml` are registered as Cobra commands at startup (`registerTasksFromConfig` in `internal/cli/root.go`), so `rr test` works like a built-in. `internal/cli/task.go` handles four shapes:

- **Single command or steps**: runs through the same `SetupWorkflow` as `rr run`, then `exec.ExecuteTask`, which runs the task's `setup:` first and doesn't run the task if that fails. `timeout` counts from there, and a task it stops exits 124. Steps stop on the first failure unless `on_fail: continue`. Extra CLI args are shell-quoted and either substituted into `{args}`/`{args:-default}` or appended; compound commands without a placeholder reject appended args.
- **`depends:`**: `internal/deps` resolves the chain into sequential stages (a `{parallel: [...]}` item is one concurrent stage), detects cycles, and runs it. `--skip-deps` and `--from <task>` trim the plan.
- **`parallel:`**: handed to `internal/parallel` (next section). Nested parallel references are flattened first.
- **`shards: N`** (`sharded.go`, `internal/config/shards.go`): with no args, the task becomes N subtasks named `<task>-<i>-of-<N>` and goes through the parallel orchestrator. Each gets `--shard=i/N`, or its numbers in place of `{shard}` and `{shards}`, which are filled in its `pull:` too. With args, `--local`, `--repeat` or `--shards 1` it runs as one command, and `--shards N` splits a run with args too. When no host can be reached, it runs whole through `RunTask`, so `local_fallback` applies. A sharded task inside a `parallel:` group is split the same way.

Loading the config copies `defaults.hosts` into every task that has no `hosts:` of its own, parallel groups excepted (`applyDefaultHosts` in `internal/config/loader.go`), so the code that places tasks only reads the task's list.

### Parallel Task Execution

`parallel.Orchestrator` (`internal/parallel/orchestrator.go`) runs a parallel group's subtasks across hosts:

- **Schedule** (`schedule.go`): one lock-protected struct owns every subtask's state (pending, running, or done) and which hosts can't run it and why. Workers `take` from it and give each task back with `finish`, `putBack` or `exclude`, so a task can't be lost or run twice. It does no I/O, which keeps every scheduling rule testable without hosts. A host gets subtasks pinned to it first, then ones with no recorded duration, then the longest. Among those, `planned` gives each pending subtask to the host that would be done with it first, going by `EstimateOn` and what each host is running, and the asking host takes the first one that falls to it. If none does, it takes the one that would be done last, so a host never idles for a faster one. Hosts that are down or waiting for their lock (`setHeldUp`) get nothing planned. `max_parallel` caps the subtasks running at once, over all hosts.
- **Sessions and lanes**: a host has one session, which owns its connection, lock, sync, setup and heartbeat, and one lane per slot the run has there. A lane runs a subtask, pulls its files and reports back. A host without `slots` has one lane. There are at most 5 per host (`maxLanes` in `hold.go`), because they share one SSH connection, sshd allows 10 sessions on it by default, and rr needs up to 5 itself.
- **Placement on hosts with slots** (`beside.go`, `hold.go`, `pull_overlap.go`): subtasks spread over hosts before a host gets a second one. A host's estimate counts from when its first lane is free. Subtasks whose `pull:` paths could overlap don't run together on a host. rr compares the text before the first wildcard, and a subtask keeps its paths until its pull is done. An exclusive subtask needs the host held whole. The session finishes the subtasks of its current kind, releases and locks again the other way. It never upgrades in place, because two runs that did would wait for each other forever.
- **Durations** (`history.go`): subtasks that passed are averaged into `~/.rr/history/<project>.json`, per subtask (`task_seconds`) and per subtask and host (`host_seconds`), and the next run reads its estimates from there. A host with no samples uses the subtask's average. Runs with forwarded args neither read nor write them. A missing or unreadable file only costs the ordering.
- **Host loop** (`host_loop.go`): a session connects, waits for work, takes its host's lock, runs subtasks until there's none for it now, and releases the lock. If one turns up later (another host dropped it, a `max_parallel` slot opened), it locks again. A session never holds a subtask while it waits for a lock. The wait ends when no pending subtask may run on that host.
- **Yielding**: after each subtask, if the host still has work, `Lock.Yield` hands it to runs of other directories that are queued for it and takes it back after them. The session has no subtask in hand meanwhile, so the other hosts can finish the run without it. On a shared host it first asks what the waiting runs need (`Lock.Demand`). For a slot, one lane gives its slot back. For an empty host, no lane starts another subtask, and the session yields when the last one is done. It takes an extra slot only while nobody waits.
- **Per-host setup**: before its first subtask a session syncs through `SyncWithOptions` (so invalidation, provenance and prune notices match a single run, tagged with the host) and runs the group's `setup:` command, then the subtask's own. `setupResults` (`setup.go`) remembers each command's outcome, so shards share one run. A setup runs only while no lane does, since it changes the directory they test in. When it comes back to the host after a yield or a release, it does both again only if the `.rr-source` marker shows that another run synced over the directory. A setup failure fails that host's subtasks.
- **Subtask commands**: each subtask gets the single-task env and setup merge (`config.MergedTaskEnv`, `config.GetMergedSetupCommands`): host `env` < `defaults.env` < task `env`, with host `setup_commands` and `defaults.setup` run after the quoted `cd` into the project dir. Subtasks on the same host share that dir, at the same time on a host with slots.
- **Host pins**: a subtask with `hosts:` only runs on those hosts. `firstWorkers` starts a worker for a pinned host even when it falls outside the first `max_parallel` hosts. If none of its hosts is available, the subtask fails with the restriction named. `--host`/`--tag` that excludes every allowed host fails before the run starts.
- **Failover**: a host that can't be reached, locked or synced is marked down in the schedule and leaves the run, and the task it had goes to the others. `OnRequeue` reports it with a `RequeueReason`, which becomes `details.reason` on the connect `warn` event. A host that's missing a tool only loses the subtasks that need it. `spareWorkers` starts hosts that had no worker yet when one is held up or drops out. A task fails only when no remaining host may run it, with the lock error if that's what stopped its host. After Ctrl+C, tasks that never started get an `ErrInterrupted` result. `fail_fast` cancels the rest on the first failure. It counts unstarted tasks as `skipped` unless rr already reported moving them to another host. Those tasks get a failed result.
- **Local target**: with `--local` or local mode, `resolveTargetHosts` gives the orchestrator the local host as its one host, so subtasks run on it with its lock, as with `--host`. With no local host there are no hosts, and `runLocal` runs subtasks here one after another, with no lock.
- **Output and logs**: `OutputManager` renders progress, stream, verbose or quiet modes. Each subtask's output is saved to `~/.rr/logs/<task>-<timestamp>/<subtask>_<index>.log` with a `summary.json`, and the structured result carries per-subtask failures, plus `no_tests: true` and a `no_tests_tasks` list when subtasks collected nothing. `reportTasks` (`internal/cli/parallel.go`) hooks into the workers through `OpenLog` and `OnTaskDone`: a log fills while its subtask runs, and an `exec` `complete` or `failed` event is emitted when it ends.

`rr run --repeat N` and `rr <task> --repeat N` use the same orchestrator to run one command N times across hosts for flake hunting.

### Agent Hook

`rr hook` is a `PreToolUse` hook for Claude Code and Codex. It reads the agent's shell command as JSON on stdin, and `hook.Decide` (`internal/hook/hook.go`) parses it with a shell parser and compares each command in it with the `replaces:` lists of the project it would run in. On a match it exits 2 with the `rr` command to use on stderr. Everything else exits 0, a command it can't parse or a config it can't load included, because it runs before every command the agent makes. `RR_LOCAL=1`, `CI`, and a project with no host to run on turn it off.

### Requirements and Provisioning

`require:` lists at project, host and task level are merged and checked in the requirements phase, after the lock and before sync (`requirementsPhase` in `internal/cli/workflow.go`). A parallel run checks them per subtask instead (`checkTaskTools` in `internal/cli/sharded.go`). `internal/require` runs the checks over SSH and caches results per host for the process lifetime. A missing tool fails the run with a pointer to `rr provision` or `--skip-requirements`. `rr provision` checks every project host (or `--host`), and with confirmation (or `--yes`, or no terminal to ask on) installs missing tools using the built-in installers in `internal/exec/provision.go`; `--check` reports without installing. It exits 1 when a host can't be checked or an install fails.

### SSH Key Setup Flow

```mermaid
sequenceDiagram
    participant User
    participant CLI as cli/setup.go
    participant KeyMgr as internal/setup
    participant SSH as host.Probe

    User->>CLI: rr setup dev@mini
    CLI->>KeyMgr: FindLocalKeys()

    alt No keys found
        KeyMgr->>User: Generate one now? [Y/n]
        User->>KeyMgr: Y
        KeyMgr->>KeyMgr: ssh-keygen -t ed25519
    end

    CLI->>KeyMgr: GetPreferredKey() (ed25519 > ecdsa > rsa)
    CLI->>SSH: Probe(target, 10s)

    alt Auth failure, or TestPasswordlessAuth fails
        CLI->>User: Copy SSH key to remote host? [Y/n]
        User->>CLI: Y
        CLI->>KeyMgr: CopyKey(target, key)
        KeyMgr->>User: ssh-copy-id password prompt
        User->>KeyMgr: ********
        KeyMgr-->>CLI: Key copied
        CLI->>KeyMgr: TestPasswordlessAuth(target)
    else Any other connection failure
        CLI->>User: Error with suggestion
    end

    CLI->>User: ✓ Setup complete
```

**Security decisions:**

1. **No passwords in config**: SSH keys only. This is a security requirement, not a convenience tradeoff.

2. **ssh-copy-id for key copying**: We shell out to ssh-copy-id rather than reimplementing. It handles edge cases (authorized_keys permissions, creating .ssh directory) correctly. When it isn't installed, `CopyKeyManual` prints the manual steps.

3. **Key generation**: New keys are always ed25519. Existing keys are picked in the order ed25519, ecdsa, rsa.

4. **Host key checking**: `pkg/sshutil` verifies host keys against `known_hosts` by default. `--no-strict-host-key-checking` turns this off for CI.

---

## Framework and Library Selection

| Component           | Library                                                                                                           | Rationale                                            |
| ------------------- | ----------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------- |
| CLI framework       | [Cobra](https://github.com/spf13/cobra)                                                                           | Industry standard, great docs, built-in completions  |
| Config management   | [Viper](https://github.com/spf13/viper)                                                                           | Pairs with Cobra, reads the YAML config files        |
| SSH                 | [golang.org/x/crypto/ssh](https://pkg.go.dev/golang.org/x/crypto/ssh)                                             | Official Go SSH implementation                       |
| SSH config parsing  | [kevinburke/ssh_config](https://github.com/kevinburke/ssh_config)                                                 | Parse ~/.ssh/config for user settings                |
| TUI/Styling         | [Bubble Tea](https://github.com/charmbracelet/bubbletea) + [Lip Gloss](https://github.com/charmbracelet/lipgloss) | Modern, handles terminal edge cases                  |
| Interactive prompts | [Huh](https://github.com/charmbracelet/huh)                                                                       | Part of Charm ecosystem, for setup wizard            |
| YAML                | [gopkg.in/yaml.v3](https://pkg.go.dev/gopkg.in/yaml.v3)                                                           | Standard Go YAML library                             |
| Testing             | [testify](https://github.com/stretchr/testify)                                                                    | Assertions and mocking                               |

---

## Project Structure

Test files are omitted. Packages with a `testing/` subdirectory hold fakes for other packages' tests.

```
rr/
├── cmd/
│   └── rr/
│       └── main.go              # Entry point, sets version info, calls cli.Execute()
├── internal/
│   ├── cli/                     # Cobra commands and workflow glue
│   │   ├── root.go              # Root command, global flags, task registration
│   │   ├── commands.go          # Command definitions (run, exec, sync, pull, unlock, ...)
│   │   ├── workflow.go          # SetupWorkflow: config, connect, lock, requirements, sync
│   │   ├── target.go            # Decides local vs remote once per run
│   │   ├── loadbalance.go       # Multi-host connect + try-lock, all-locked handling
│   │   ├── run.go               # rr run / exec execution and result reporting
│   │   ├── task.go              # Named tasks, steps, depends, args
│   │   ├── parallel.go          # Parallel task groups (wraps internal/parallel)
│   │   ├── parallel_pull.go     # Pulls each subtask's files while its host is locked
│   │   ├── sharded.go           # Tasks with shards:, split or run whole
│   │   ├── pathrewrite.go       # Local-to-remote path rewriting
│   │   ├── runlog.go            # Per-run log tee, test summary extraction, --tail
│   │   ├── phase_reporter.go    # Structured vs pretty phase reporting
│   │   ├── json.go              # JSON phase events and envelopes, error codes
│   │   ├── sync.go, pull.go, prune.go, unlock.go
│   │   ├── ps.go, ps_text.go    # rr ps: who holds each host, who waits
│   │   ├── hook.go              # rr hook (wraps internal/hook)
│   │   ├── setup.go             # rr setup <host>: SSH keys
│   │   ├── setup_project.go     # rr setup: writes .rr.yaml, next steps, setup_guide.md
│   │   ├── init.go, host.go, provision.go
│   │   ├── status.go, doctor.go, fix.go
│   │   ├── monitor.go, monitor_once.go
│   │   ├── logs.go, update.go, version.go
│   │   ├── tty.go               # --tty checks and output
│   │   └── argcheck.go, flags.go, remote_target.go, sigpipe_*.go
│   ├── config/                  # Configuration loading
│   │   ├── types.go             # Config structs and defaults
│   │   ├── loader.go            # Find, load, resolve hosts and local_fallback
│   │   ├── validate.go          # Validation, reserved task names
│   │   ├── warnings.go          # Unknown, removed and misplaced keys
│   │   ├── expand.go            # ${PROJECT}/${USER}/${HOME}, worktree naming, {args}
│   │   ├── tasks.go             # Task lookup, env/setup merging
│   │   ├── shards.go            # Per-shard and whole-suite commands of a sharded task
│   │   ├── replaces.go          # Local commands a task stands in for
│   │   └── update.go            # In-place YAML edits (e.g. add setup_commands)
│   ├── host/                    # Host selection
│   │   ├── selector.go          # Selector, caching, local fallback, tag selection
│   │   ├── dial.go              # Tries a host's aliases in order, one login at a time
│   │   ├── answer.go            # Bounds rr's own commands on a host
│   │   ├── probe.go             # Probe, categorized ProbeError
│   │   ├── local.go, local_*.go # LocalClient: runs a local host's commands
│   │   ├── cache.go             # Connection cache
│   │   └── validate.go
│   ├── sync/                    # rsync wrapper
│   │   ├── sync.go              # Sync, rsync args, .gitignore filters, invalidations
│   │   ├── marker.go            # .rr-source provenance marker
│   │   ├── prune.go             # One cleanup pass on a host
│   │   ├── remote_dirs.go       # Lists synced dirs and their markers
│   │   ├── cleanup.go           # Decides which synced dirs are garbage
│   │   ├── trash.go             # Moves dirs aside, deletes them in the background
│   │   ├── pull.go              # rsync from remote to local
│   │   ├── pull_inplace.go      # Pulls for runs that ran on this machine
│   │   └── rsync.go             # rsync discovery and version checks
│   ├── exec/                    # Command execution
│   │   ├── executor.go          # Missing-tool detection
│   │   ├── task.go              # Task/step execution, BuildRemoteCommand
│   │   ├── local.go             # Local execution
│   │   ├── subdir.go            # The subdirectory an ad-hoc command runs in
│   │   ├── tty.go               # Runs a command on a remote PTY (--tty)
│   │   ├── path.go              # Remote PATH probing
│   │   └── provision.go         # Tool installers for rr provision
│   ├── lock/                    # Lock management
│   │   ├── lock.go              # Acquire, TryAcquire, heartbeat, stale detection
│   │   ├── info.go              # info.json holder metadata
│   │   ├── queue.go, queue_info.go # Waiting runs' tickets, and reading them
│   │   ├── yield.go             # Gives a held host to waiting runs and takes it back
│   │   ├── hoststate.go         # Reads a host's lock and queue in one round trip
│   │   ├── shared.go, mutex.go  # Takes and gives up slots, one change at a time
│   │   ├── admission.go, demand.go # Whether a run may go now, and what the line needs (no I/O)
│   │   ├── usage.go, wait_text.go # Who has a host, and why a run waits for it
│   │   ├── machinetoken.go      # Per-machine token for dead-holder detection
│   │   ├── pid_unix.go, pid_windows.go
│   │   └── errors.go
│   ├── parallel/                # Parallel task orchestration
│   │   ├── orchestrator.go      # Runs the host sessions and collects results
│   │   ├── schedule.go          # Which subtask each host runs next (no I/O)
│   │   ├── beside.go, hold.go, pull_overlap.go # What may run together on a host with slots
│   │   ├── history.go           # Subtask durations from earlier runs
│   │   ├── host_loop.go         # When a host connects, locks, takes tasks, yields and leaves
│   │   ├── worker.go            # Per-host connect, lock, sync, setup, exec
│   │   ├── setup.go             # Runs each setup command once per host
│   │   ├── local_worker.go      # Runs subtasks here when there are no hosts
│   │   ├── output.go            # Progress/stream/verbose/quiet output modes
│   │   ├── stream_writer.go     # Passes a running task's output on line by line
│   │   ├── summary.go           # Result summary rendering
│   │   ├── types.go
│   │   └── logs/                # Run log directories and retention (all runs)
│   ├── hook/                    # Judges an agent's shell command against replaces: lists
│   ├── deps/                    # depends: resolution into stages and execution
│   ├── require/                 # require: checks with per-host cache
│   ├── setup/                   # SSH key setup, project detection
│   │   ├── keys.go
│   │   ├── copy.go
│   │   └── stack.go             # Detects a project's stack, suggests tasks
│   ├── doctor/                  # Diagnostics (config, ssh, hosts, deps, path, requirements, worktree)
│   ├── monitor/                 # Host monitoring dashboard
│   │   ├── model.go             # Bubble Tea model and state
│   │   ├── view.go              # List view, header, help overlay
│   │   ├── card.go              # Host card rendering
│   │   ├── detail.go            # Expanded single-host view
│   │   ├── collector.go         # Parallel SSH fetcher + parsers
│   │   ├── command.go           # Batched remote metric commands
│   │   ├── snapshot.go          # One-shot (--once) collection
│   │   ├── pool.go              # Persistent SSH connection pool
│   │   ├── alerts.go            # Threshold alert state machine
│   │   ├── history.go           # Ring buffers for sparklines
│   │   └── graphs.go            # Braille sparkline rendering
│   ├── output/                  # Output handling
│   │   ├── stream.go            # StreamHandler, line buffering, log tee
│   │   ├── formatter.go         # Formatter interface, Generic/Passthrough formatters
│   │   └── formatters/
│   │       ├── detect.go        # Framework detection, no-tests rules
│   │       ├── outcome.go       # ParseRunOutcome: counts, failures, totals
│   │       ├── runs.go          # Adds up several runs in one log
│   │       ├── pytest.go, jest.go, gotest.go
│   │       └── playwright.go, nodetest*.go, buntest.go
│   ├── ui/                      # TUI components (spinners, progress, phase display, host picker)
│   ├── errors/                  # Structured errors with codes and suggestions
│   ├── logger/                  # Minimal logging interface (RR_DEBUG)
│   ├── tty/                     # Raw mode and window size of the local terminal for --tty
│   └── util/                    # Shell quoting, string helpers, machine ID
├── pkg/                         # Potentially reusable packages
│   └── sshutil/                 # SSH client, ~/.ssh/config parsing, ProxyCommand/ProxyJump, orphan watcher
├── configs/
│   └── schema.json              # JSON Schema for .rr.yaml (editor support, not used at runtime)
├── completions/                 # Generated shell completions (bash, zsh, fish, powershell)
├── scripts/                     # install.sh, e2e-test.sh, ci-ssh-server.sh, completions
├── tests/integration/           # Integration tests (need an SSH host)
├── docs/
│   ├── configuration.md
│   ├── troubleshooting.md
│   ├── ssh-setup.md
│   └── examples/
├── .goreleaser.yaml
├── go.mod
└── README.md
```

---

## Output Formatter Architecture

Formatters turn raw test-runner output into counts and structured failures. Live output is never rewritten by a test formatter: structured mode passes stdout/stderr through raw, and `--pretty` only applies `GenericFormatter` (error-line highlighting). Test parsing happens after the command exits, against the saved output.

```mermaid
flowchart LR
    subgraph input["Raw Output"]
        stdout[stdout stream]
        stderr[stderr stream]
    end

    subgraph live["Live"]
        stream[StreamHandler]
        term[Terminal<br/>raw, or Generic in --pretty]
        log[Run log<br/>~/.rr/logs/.../output.log]
    end

    subgraph post["After exit"]
        detect[detectFormatter<br/>score or signature lines]
        parse[Replay lines through<br/>the runner's formatter]
        extract[Counts, failures,<br/>no-tests evidence]
    end

    subgraph result["Result"]
        details[details.summary<br/>details.failures<br/>details.no_tests]
        block[--pretty failure block]
    end

    stdout --> stream
    stderr --> stream
    stream --> term
    stream --> log
    log --> detect
    detect --> parse
    parse --> extract
    extract --> details
    extract --> block

    style input fill:#fef3c7,stroke:#f59e0b,stroke-width:2px
    style live fill:#dbeafe,stroke:#3b82f6,stroke-width:2px
    style post fill:#f3e8ff,stroke:#a855f7,stroke-width:2px
    style result fill:#dcfce7,stroke:#10b981,stroke-width:2px
```

For single commands and tasks, `attachRunOutcome` (`internal/cli/runlog.go`) reads the tail of the run log and calls `formatters.ParseRunOutcome` once. The returned `Outcome` (summary, failures with file, line and full message, no-tests evidence, piped exit code) feeds both the JSON `details`, where failure messages are truncated, and the `--pretty` failure block (`renderOutcomeFailures`). For parallel groups, each subtask's captured output goes through `formatters.ParseRunOutcome` once (`parseTaskOutcomes` in `internal/cli/parallel.go`). `failureEntries` in `runlog.go` builds the JSON failure list for single and parallel runs. In pretty mode, `parallel.RenderSummary` renders the parallel failures.

### Formatter Interface

From `internal/output/formatter.go`:

```go
type Formatter interface {
    // Name returns the formatter identifier.
    Name() string

    // ProcessLine transforms a single line of output.
    ProcessLine(line string) string

    // Summary generates a final summary after command completion.
    Summary(exitCode int) string
}

// Optional: formatters that track test results.
type TestSummaryProvider interface {
    GetTestFailures() []TestFailure
    GetTestCounts() (passed, failed, skipped, errors int)
}

// Optional: positive evidence that the runner collected zero tests.
type NoTestsReporter interface {
    RanNothing() bool
}

type TestFailure struct {
    TestName string
    File     string
    Line     int
    Message  string
}
```

The pytest, jest (also matches vitest), go test, Playwright, node --test and bun test formatters in `internal/output/formatters/` implement all three.

### Auto-Detection Logic

`internal/output/formatters/detect.go` recognizes runners in two ways:

- **By score**: pytest, go test and jest score both the command string and the output with `Detect`. The highest score wins, if it's at least 50.
- **By signature**: Playwright, `node --test` and `bun test` print lines no other runner prints (`Signature`), and count when the log has them. Without such lines the command has to name them (`NamedIn`), and a scored runner goes first. When a log has several runners' output, the one that printed last wins.

A log can hold several runs, of one runner or of different ones. `findRuns` (`run_boundaries.go`) splits it at each runner's start and closing totals, and `selectRuns` (`run_commands.go`) picks the ones that the command or a script line in the log names. Each is parsed on its own and the counts are added up. A report printed between another run's start and its totals belongs to a test and is left out. When a run has no totals, or the log has a report that nothing names, the summary is `incomplete`.

The exported helper built on it is `ParseRunOutcome` (`outcome.go`). Parallel runs parse each subtask once, as it ends, for its `exec` event and the result, and pass the outcomes to `parallel.RenderSummary`. `no_tests` needs positive evidence in the output (for example pytest's `no tests ran`), and commands using flags meant to run nothing (`--collect-only`, `--listTests`, ...) are exempt. `--passWithNoTests` isn't: it only tolerates a run without tests. With a test-name filter, `node --test` prints each file without a selected test as a passing test. The parser leaves out the ones whose name is a path node looks for by default or was given in the command (`nodetest_files.go`). A name that starts with several words, such as `my cart.test.js`, also has to be a file in the local project. Node prints both the same way, so a test titled exactly like such a file is left out too.

---

## Distribution Strategy

### Release Artifacts

GoReleaser (`.goreleaser.yaml`) builds linux, darwin and windows for amd64 and arm64 with `CGO_ENABLED=0`. Each release produces:

- `rr_<os>_<arch>.tar.gz` archives (`.zip` on Windows), each with the binary, README, LICENSE and `completions/`
- `checksums.txt`
- A Homebrew cask pushed to `rileyhilliard/homebrew-tap`

### Installation Methods

```bash
# Homebrew (macOS/Linux) - recommended
brew install rileyhilliard/tap/rr

# Go install
go install github.com/rileyhilliard/rr/cmd/rr@latest

# Install script (macOS/Linux)
curl -sSL https://raw.githubusercontent.com/rileyhilliard/rr/main/scripts/install.sh | bash

# Manual: download rr_<os>_<arch>.tar.gz from the GitHub releases page
```

### Shell Completions

Pre-generated completions ship in `completions/` (built by `scripts/generate-completions.sh`), and `rr completion` generates them on demand:

```bash
# After install, add to shell config:
# Bash
echo 'eval "$(rr completion bash)"' >> ~/.bashrc

# Zsh
echo 'eval "$(rr completion zsh)"' >> ~/.zshrc

# Fish
rr completion fish > ~/.config/fish/completions/rr.fish

# PowerShell
rr completion powershell | Out-String | Invoke-Expression
```

Completions include:

- All commands and subcommands
- Task names from the current directory's config (tasks are registered as commands at startup)
- Flag names

Host names and flag values are not completed; there are no custom completion functions.

---

## Success Metrics

### Adoption Metrics

| Metric            | Target (6 months)          | Measurement                |
| ----------------- | -------------------------- | -------------------------- |
| GitHub stars      | 500+                       | GitHub API                 |
| Weekly downloads  | 200+                       | GitHub releases + Homebrew |
| Active issues/PRs | >10 open, <1 week response | GitHub                     |

### Quality Metrics

| Metric            | Target                     | Measurement     |
| ----------------- | -------------------------- | --------------- |
| Test coverage     | >80%                       | Go coverage     |
| Time to first run | <60 seconds                | User testing    |
| Connection probe  | <500ms for reachable hosts | Instrumentation |
| Sync performance  | Within 10% of raw rsync    | Benchmarks      |

### User Experience Metrics

| Metric                  | Target                  | Measurement     |
| ----------------------- | ----------------------- | --------------- |
| Config creation         | <2 minutes              | User testing    |
| Setup wizard completion | >90% success rate       | Analytics       |
| Error self-resolution   | >80% via error messages | Support tickets |

---

## Host Monitoring (btop-style Dashboard)

### Overview

The `rr monitor` command opens a real-time terminal dashboard showing system metrics across the project's hosts, or every configured host outside a project. Think btop/htop, but for your fleet of worker machines. This gives you instant visibility into which hosts are idle, which are under load, and where to send your next job.

### Why This Matters

When you have multiple remote machines (home lab, shared build servers, GPU boxes), choosing where to run a job isn't always obvious:

- Is the GPU box already running someone's training job?
- Which machine has RAM headroom for a memory-hungry test suite?
- Is network throughput bottlenecked on the VPN connection?

Currently you'd SSH into each machine and run htop manually. `rr monitor` surfaces this info in one view.

### Command Interface

```
rr monitor [flags]

FLAGS
      --hosts string      Filter to specific hosts (comma-separated)
      --interval string   Refresh interval (dashboard: monitor.interval or 1s, --json: 5s)
      --json              Write a JSON line per reading (no TUI)
      --for string        How long to watch with --json (default: 30m)
      --once              Print a single fleet snapshot and exit (no TUI)
```

**Examples:**

```bash
# Monitor the project's hosts
rr monitor

# Monitor specific hosts
rr monitor --hosts=mini,gpu-box

# Faster refresh for real-time watching
rr monitor --interval=500ms

# Follow the hosts from a script or an agent
rr monitor --json --interval 5s --for 10m

# One look
rr monitor --once
rr monitor --once --json
rr monitor --once --json --hosts=gpu-box
```

Without a terminal, `rr monitor` is an error that names `--json` and `--once --json`. The dashboard's interval floor is 500ms for both the flag and the config value, so a typo can't turn it into an SSH hammer. A watch reads every 2 seconds at most, because a reading samples for one.

### Collection Architecture

```mermaid
flowchart TB
    subgraph tui["TUI Layer (Bubble Tea)"]
        model["Model<br/>internal/monitor/model.go"]
        view["View<br/>card.go / detail.go / view.go"]
        alerts["Alert tracker<br/>alerts.go"]
    end

    subgraph collect["Collector (internal/monitor)"]
        collector["Collector<br/>collector.go"]
        pool["Pool<br/>pool.go (persistent SSH)"]
        command["Batched command<br/>command.go"]
        history["History ring buffers<br/>history.go"]
    end

    subgraph transport["Transport"]
        dial["host.DialAliases<br/>internal/host/dial.go"]
        ssh["SSH sessions<br/>2 per host per tick"]
    end

    model -->|tick| collector
    collector --> pool
    pool --> dial
    dial --> ssh
    collector --> command
    command --> ssh
    ssh -->|streamed HostResult| model
    model --> history
    model --> alerts
    history --> view
    alerts --> view
```

**Per tick, per host: two SSH sessions on one connection.**

1. **Latency probe** (`echo 1`) measures real network round-trip. Keeping it separate means the reported latency is network time, not collection time.
2. **Batched metrics command** collects everything else in a single exec: CPU, load, memory, network counters, GPU, process list, disk usage, disk I/O counters, CPU temperature, system info, and the rr lock: the heartbeat and `info.json` of each run that has the host, with its slots. The lock check is the final section of the same command rather than a separate round trip.

**Connection pool** (`pool.go`): connections stay open between refreshes. When a host has multiple SSH aliases, the pool tries them in order through `host.DialAliases` and keeps the first that works. That dial path is shared with `rr run`/`rr exec` host selection, so failover behaves identically in both. Collection rounds can overlap, so only one dial per host runs at a time and later rounds wait for it.

When a round times out, the pool closes the connection it used and the next round dials a new one. A host that loses power leaves a connection that looks open, and SSH calls on it would block until the OS gives up. If another round has finished on the connection in the meantime, only the slow round's session is closed; a second timeout with no reply in between closes the connection. Overlapping rounds that share a failed dial or a lost connection report it once, so it counts as one failure toward the backoff.

**Streaming results:** `Collector.CollectStreaming` returns a channel. The model consumes one `hostResultMsg` at a time and re-renders, so a fast host shows up immediately instead of waiting on the slowest host in the fleet.

**Backoff:** after 3 consecutive failures a host enters a 30s backoff and is skipped by the next collection passes. The card shows the countdown. A single success clears it.

**Platform detection** happens once per connection (`uname -s`) and selects the Linux or macOS variant of the batched command.

### Watch Mode (`--json`)

`rr monitor --json` (`internal/cli/monitor_watch.go`, `Collector.Watch` in `internal/monitor/watch.go`) follows the hosts for scripts and agents. It exists so that nobody loops around `--once`, which logs in to every host again each time: a watch keeps one connection per host.

Every host is sampled with the snapshot command below, independently of the others. A line is written when it's due, whatever the hosts do. A sample that isn't back by then is marked `late` and goes into the next line, and the host gets no new sample until that one has been written. The interval is never a sample's time limit, since a cancelled sample closes the connection. The last line gives the reason the watch ended.

### Snapshot Mode (`--once`)

`rr monitor --once` takes one look: no TUI, no alt screen, single exit.

The design problem is that CPU percent, per-core usage, disk I/O and network throughput are all *rates*, computed from the delta between two counter readings. The dashboard gets its second reading for free on the next tick. A one-shot run has no next tick, so a naive snapshot reports zeros.

`BuildSnapshotCommand` solves this without a second round trip: it emits a priming read of the delta sources, waits at least 1s on the remote, then emits exactly the sections `BuildMetricsCommand` produces. The parsers apply unchanged after dropping the prime prefix. Linux primes `/proc/stat`, `/proc/net/dev` and `/proc/diskstats`; macOS only primes `netstat -ibn`, since `top` takes its own two samples. On Linux the wait is a `sleep`; on macOS it's `top`'s sampling gap, which runs longer on a busy host, so both `netstat` reads carry a monotonic clock reading and rates divide by the measured time. Snapshot mode uses the same two-session shape as a tick (latency probe plus the batched command); the remote sleep is what buys the second sample, so the per-host timeout is extended by it.

Output is a human-readable table by default (HOST, STATUS, CPU, RAM, GPU, DISK, LATENCY, LOCK) and a snake_case JSON document with `--json`. In the JSON, a host's `lock` describes the longest-running run, with every run in `runs`. `slots` and `used_slots` are counts, and a run's `held_slots` lists its slot numbers. For a shared host the LOCK column says how many slots are in use. The command exits non-zero only when *every* host failed: a partially reachable fleet is still a useful answer.

### Dashboard Layout

The list view stacks host cards in a scrollable viewport with a header (host counts, refresh age, sort order, alert badge) and a footer with key hints. Pressing `Enter` opens the detail view for the selected host: full-size CPU/GPU/RAM/latency/network graphs, a per-core heat strip, a disk section, a process table, and system info.

**Card contents (online host):** host name and connection alias, CPU with braille sparkline and load averages, GPU section when detected, latency sparkline, RAM sparkline, top processes by CPU, network rates, and a DISK line with root filesystem usage. A shared host's card says how many slots are in use and lists its runs as far as they fit. The detail view has all of them.

### Responsive Behavior

Width drives the layout mode:

| Width | Mode | Layout |
|-------|------|--------|
| <80 cols | Minimal | Single column, compact metric lines |
| 80-120 cols | Compact | Single column, single-row inline graphs |
| 120-160 cols | Standard | Full cards, multi-column grid |
| 160+ cols | Wide | Full cards, multi-column grid |

In Standard and Wide, the column count is computed rather than fixed: `width / (minCardWidth + perCardOverhead)`, where `minCardWidth` is 55 and the overhead is 3 (borders plus margin). Columns are added only while every card keeps at least 55 columns of content, and the count is capped at 4 so an ultrawide terminal doesn't degrade into a wall of unreadable slivers.

Height drives detail density:

- `<24` rows: no footer
- `24-39` rows: standard cards, 2-row braille graphs, 1 top process
- `>=40` rows: 4-row braille graphs and the top 3 processes per card

### Color Palette

The dashboard uses the shared Electric Synthwave palette from `internal/ui/colors.go`, with its own severity mapping defined in the monitor theme block there and re-exported by `internal/monitor/styles.go`.

```text
Background:     #0A0A0F (deep void)
Surface:        #12121A (card backgrounds)
Border:         #2A2A4A (glass border, purple tint)

Text:
  Primary:      #FFFFFF
  Secondary:    #B4B4D0 (lavender gray)
  Muted:        #6B6B8D (purple-gray)

Metric severity (monitor-specific):
  Healthy:      #00FFFF (neon cyan)
  Warning:      #BF40FF (neon purple)
  Critical:     #FF2E97 (neon pink)

Accents:
  Primary:      #FF2E97 (neon pink, selection)
  Secondary:    #BF40FF (neon purple)
  Graphs:       #00FFFF (neon cyan)
```

The severity ramp is deliberately *not* the CLI's green/amber/red. Success/warning/error semantics belong to command output; the dashboard maps intensity instead, so a hot host reads as hot without implying something is broken.

### Metrics Collected

| Metric | Linux source | macOS source | Notes |
|--------|--------------|--------------|-------|
| CPU % | `/proc/stat` delta | `top -l 2 -s 1`, second sample | Linux is delta-based, so the first sample has no baseline. `top`'s first sample includes its own start-up and reads too high |
| Per-core CPU % | `/proc/stat` per-cpu lines | not collected | Drives the detail-view heat strip |
| CPU temperature | `/sys/class/hwmon/*/temp1_input` | not collected | Shown in the detail CPU header |
| Load average | `/proc/loadavg` | `top -l 2 -s 1` | 1m/5m/15m |
| CPU cores | `/proc/stat` cpu lines | `sysctl -n hw.ncpu` | |
| RAM used/total | `/proc/meminfo` | `vm_stat` + `sysctl hw.memsize` | |
| GPU | `nvidia-smi --query-gpu=...` | `ioreg -r -c AGXAccelerator` | Absent GPU tooling fails silently; the section is skipped. Several NVIDIA GPUs are combined into one entry: mean utilization, summed memory and power, hottest temperature, named `4x <model>` (or `4 GPUs` when models differ) |
| Network throughput | `/proc/net/dev` delta | `netstat -ibn` delta | Aggregated across non-loopback interfaces |
| Disk usage | `df -P -k /` | `df -P -k /` | Root filesystem only |
| Disk I/O rates | `/proc/diskstats` delta | not collected | |
| Processes | `ps aux --sort=-%cpu` | `ps aux -r` | Top 16 collected; cards show 1-3, detail shows 10 |
| System info | `/proc/uptime` + `uname -r` | `sysctl kern.boottime` + `uname -r` | Uptime, kernel, OS |
| Lock status | `stat` and `cat` of `<lockdir>/info.json`, or of each `<lockdir>/runs/*/info.json` on a shared host | same | Final section of the batched command. Staleness goes by the file's mtime against the host's clock, as in locking, or by `started` when `stat` fails |

**First-sample handling:** Linux CPU percent has no meaning without a previous `/proc/stat` reading. Rather than report a fake `0.0%`, the collector sets `FirstSample` and the UI renders a dim "warming up" until the second tick. The same flag surfaces in `--once --json` as `cpu.percent_unavailable`.

### Configuration

All monitor settings live in the project config (`.rr.yaml`), not the global host file.

```yaml
monitor:
  # Refresh interval. --interval overrides this. Minimum 500ms.
  interval: 1s

  # Per-host connect + collect timeout.
  timeout: 8s

  # Severity coloring for headers, bars and graphs.
  thresholds:
    cpu:
      warning: 70
      critical: 90
    ram:
      warning: 70
      critical: 90
    gpu:
      warning: 70
      critical: 90

  # Hosts to hide from the dashboard. Still usable for run/sync.
  # A host named explicitly via --hosts wins over this list.
  exclude:
    - staging-server

  # Threshold alerting.
  alerts:
    enabled: false
    bell: true
    flash: true
    cooldown: 60s
    on_alert: ""
```

**Interval precedence:** `--interval` flag > `monitor.interval` > 1s.

**Thresholds** drive both the numeric header colors and the sparkline/bar coloring. Unset values fall back to 70/90. Disk uses a fixed 80/95 pair instead, because `df` capacity sits high in normal operation and would otherwise alarm constantly.

**Exclusion** is applied after `--hosts` filtering, and `--hosts` wins: `rr monitor --hosts=staging-server` shows an excluded host on demand. If exclusion empties the list, the command errors with a pointer at the config.

### Alerting

Alerting is off by default. When `monitor.alerts.enabled` is true, each host+metric pair (CPU, RAM, GPU) runs a small state machine:

1. **Fire** when the value crosses the metric's *critical* threshold.
2. **Hold** while it stays above *warning*. A firing metric does not re-fire.
3. **Re-arm** only once it drops back below *warning*.

The hysteresis matters: a host hovering at exactly the critical line would otherwise fire on every sample. The cooldown adds a second guard, suppressing re-fires for the same host+metric within the window (default 60s) while still marking the metric as firing so the card keeps flashing.

Effects, all individually gated:

| Setting | Effect |
|---------|--------|
| `bell: true` | Writes BEL to stderr, once per batch of alerts |
| `flash: true` | Renders the alerting host's card border in the critical color |
| `on_alert: "<cmd>"` | Runs the command locally via `sh -c` |

The header always shows an alert-count badge while anything is firing, independent of `flash`.

`on_alert` runs on the machine running `rr`, not the remote host, and receives:

| Variable | Value |
|----------|-------|
| `RR_HOST` | Host name that alerted |
| `RR_METRIC` | `cpu`, `ram`, or `gpu` |
| `RR_VALUE` | The metric value, one decimal place |

Hook failures are swallowed on purpose. There is no safe place to print inside the alt screen, and a broken hook must never take down the dashboard. The bell and the hook both run as Bubble Tea commands rather than from `View`, because the framework diffs frames: a BEL embedded in rendered output would be dropped on unchanged frames and repeated on changed ones.

Alert state is cleared when a host goes unreachable, so a stale card stops flashing and recovery fires cleanly.

### Host State Indicators

| State | Display | Meaning |
|-------|---------|---------|
| Online | Filled indicator, host name in accent | Metrics flowing |
| Connecting | Spinner | First connection in flight |
| Unreachable | Dim card, error line, suggestion | Connection or collection failed |
| Backing off | "Reconnecting in Ns..." | 3+ failures, retry scheduled |

### Keyboard Controls

Bindings live in `internal/monitor/keybindings.go`.

| Key | Action |
|-----|--------|
| `q` / `Ctrl+C` | Quit |
| `r` | Force refresh now |
| `s` | Cycle sort order (default, name, CPU, RAM, GPU) |
| `↑` / `←` / `k` / `h` | Select previous host |
| `↓` / `→` / `j` / `l` | Select next host |
| `Home` / `End` | Select first / last host |
| `Enter` | Open detail view for the selected host |
| `Esc` | Back to the list (or close the help overlay) |
| `p` | Cycle the process table sort in detail view (CPU / MEM) |
| `PgUp` / `Ctrl+U` | Scroll up |
| `PgDn` / `Ctrl+D` | Scroll down |
| `?` | Toggle help overlay |

Mouse wheel scrolling works too; the program runs with `tea.WithMouseCellMotion()`.

### Rendering Performance

The dashboard re-renders on every result, so rendering cost is in the hot path.

- **Style caching:** braille graph cell styles are cached by foreground color, along with their pre-rendered ANSI prefix/suffix, so repeated cells skip Lip Gloss's style resolution.
- **Run-length merging:** consecutive graph cells sharing a color are emitted under one ANSI sequence instead of one per cell.
- **Card body caching:** the expensive part of a card (graphs and metric sections) is cached per host and invalidated on new results or a resize. Resize clears the whole cache, since graph rows and process counts depend on terminal height.

### Error Handling

**Host unreachable:** the card shows the error and a suggestion, other hosts keep updating, and the host enters backoff after 3 consecutive failures.

**Collection timeout:** bounded by `monitor.timeout` (default 8s) per host. `--once` gives each host one more second for the gap between the snapshot's two samples.

**Missing GPU tooling:** the GPU section of the batched command is `|| true` guarded, so a host without `nvidia-smi` just has no GPU section. Same for hwmon, diskstats and `df`.

**No lock held:** `cat info.json` fails, which is why the lock section carries `|| true`. Without it a nonzero exit would abort the whole batched command.

### Platform Support

| Platform | CPU | Per-core | Temp | RAM | GPU | Disk usage | Disk I/O | Network | System info |
|----------|-----|----------|------|-----|-----|------------|----------|---------|-------------|
| Linux | Full | Full | hwmon | Full | NVIDIA | Full | Full | Full | Full |
| macOS | Full | No | No | Full | Apple Silicon | Full | No | Full | Full |

Anything else falls back to the Linux command path, which degrades to whatever sections the host can produce.

### Implementation Notes

**TUI framework:** [Bubble Tea](https://github.com/charmbracelet/bubbletea) for the model/update/view loop, [Lip Gloss](https://github.com/charmbracelet/lipgloss) for styling, [Bubbles](https://github.com/charmbracelet/bubbles) viewport for scrolling. Full-screen alt-screen program.

**Sparklines:** custom braille rendering (`graphs.go`), 2x4 dots per cell. History is a ring buffer of 600 samples per metric per host (10 minutes at the 1s default).

**Responsive layout:** width and height come from `tea.WindowSizeMsg`; layout mode, column count, graph rows and process counts are all derived from them.

---

## Implementation Phases

### Phase 1: Core MVP (2-3 weeks)

**Goal**: Deliver minimum viable tool that beats the script.

**Scope:**

- Single host support (first SSH alias only, no fallback chain)
- Basic config file (host, dir, exclude)
- `rr sync` and `rr run` commands
- Atomic locking with stale detection
- Streaming output with phase indicators
- Generic formatter only
- `rr setup` for SSH key configuration
- `rr init` for guided config creation

**Exit criteria:**

- Can sync code and run pytest on configured remote
- Lock prevents concurrent runs
- New user can go from install to first run in <5 minutes

### Phase 2: Smart Host Selection (1-2 weeks)

**Goal**: Add the connection magic.

**Scope:**

- Multiple SSH aliases per host with ordered fallback
- Configurable probe timeout
- Connection caching within session
- Local fallback option
- `rr status` with connectivity display
- `rr doctor` for diagnostics

**Exit criteria:**

- Tool automatically selects best available host
- Clear indication of which host was selected
- Doctor identifies and explains common issues

### Phase 3: Tasks and Formatters (1-2 weeks)

**Goal**: Power-user features for common workflows.

**Scope:**

- Task definitions with single and multi-step
- First-class task invocation (`rr test`)
- Pytest formatter with failure extraction
- Jest formatter
- Go test formatter
- Auto-detection logic
- `on_fail: continue` for multi-step tasks

**Exit criteria:**

- Named tasks work as expected
- Pytest failures show file:line and message summary
- Shell completions include task names

### Phase 4: Host Monitoring

**Goal**: Real-time visibility into your fleet.

**Scope:**

- `rr monitor` command with Bubble Tea TUI
- CPU, RAM, network metrics collection
- Parallel metric fetching across hosts
- Connection pooling for persistent SSH
- GPU detection (NVIDIA via nvidia-smi)
- Host state indicators (connected/slow/unreachable)
- Sparkline history visualization
- Keyboard navigation and sorting

**Exit criteria:**

- Can monitor the project's hosts in real-time
- Graceful handling of unreachable hosts
- Sub-second refresh feels smooth
- GPU metrics display when available

### Phase 5: Polish and Distribution

**Goal**: Make it installable and documented.

**Scope:**

- GoReleaser configuration
- Homebrew formula
- Install script (`curl | sh`)
- Shell completions for all shells
- README with examples
- Troubleshooting guide
- JSON Schema published for editor support

**Exit criteria:**

- `brew install` works
- Completions work in bash/zsh/fish
- Documentation covers common use cases

---

## Risks and Mitigations

| Risk                             | Likelihood | Impact | Mitigation                                                |
| -------------------------------- | ---------- | ------ | --------------------------------------------------------- |
| rsync not available on target    | Low        | High   | `rr doctor --requirements`; `require: [rsync]` stops the run with `DEPENDENCY_MISSING` and `rr provision` installs it |
| SSH config parsing edge cases    | Medium     | Medium | Fall back gracefully, allow explicit user@host            |
| Windows SSH support              | Medium     | Low    | Windows is lower priority; document WSL as alternative    |
| Output formatter false positives | Medium     | Low    | Auto-detect needs a score of 50+; parsing only feeds `details`, never rewrites live output |
| Lock file permission issues      | Low        | High   | Document in troubleshooting                               |
| Name collision (`rr`)            | Low        | Medium | Check for conflicts at install, document alternatives     |

---

## Open Questions

Resolved:

- ✅ SSH keys only, no password support — security requirement
- ✅ Config file name: `.rr.yaml`
- ✅ Task invocation: `rr <taskname>` not `rr task <name>`
- ✅ Pulling artifacts back: shipped as `rr pull`, `--pull`, and a task-level `pull:` list (one-way rsync, no bidirectional sync)
- ✅ Multi-host parallelism: shipped as `parallel:` task groups spread across hosts, plus `--repeat N`. Running the same command on every host at once (fleet-style) is still out of scope.

Still open:

1. **Project naming**: `rr` is short but may conflict with Mozilla rr (record-replay debugger). Same namespace concerns as `fd` vs `find`. Alternatives if needed: `rem`, `rrun`, `offload`. Decision: Ship as `rr`, rename if conflicts prove problematic.

2. **Watch mode**: Auto-sync on file changes? Recommendation: Not in v1. Mutagen does this well; we're solving a different problem.

---

## Appendix: Full CLI Reference

```
rr - Road Runner

USAGE
  rr <command> [flags]

PRIMARY COMMANDS
  run <cmd>           Sync files and execute command on remote
  exec <cmd>          Execute command without syncing
  sync                Sync files only
  pull <patterns>     Pull files from remote to local
  <task>              Run a named task from config
  tasks               List tasks defined in config

SETUP COMMANDS
  init                Create config file with guided prompts
  setup [target]      Set up this project, or SSH keys for a host name, SSH alias or user@host
  provision           Install tools listed under require: on remote hosts

STATUS COMMANDS
  status              Show selected host, connectivity and remote dirs
  monitor             Real-time dashboard of all host metrics (--once [--json] for a snapshot)
  doctor              Run diagnostic checks (--fix, --path, --requirements, --json)

HOST MANAGEMENT
  host list           List configured hosts (alias: ls)
  host add            Add a new host interactively (--local --name <n> for this machine)
  host remove <name>  Remove a host (alias: rm)

MAINTENANCE
  ps                  Show who holds each host and who is waiting (--host; alias: locks)
  unlock [host]       Release a stuck lock (--all for every project host, --slot for one run)
  prune               Remove synced dirs nothing needs any more (--dry-run, --host)
  hook                PreToolUse hook that points coding agents to rr tasks
  logs                List run log directories (logs clean applies retention)
  update              Check for and install latest version
  completion <shell>  Generate completions (bash, zsh, fish, powershell)

GLOBAL FLAGS
      --config string                 Config file (default is .rr.yaml)
  -p, --pretty                        Human-readable output with spinners and colors (default is structured JSON)
  -m, --machine                       No-op, kept for compatibility (structured is the default)
      --no-phases                     Suppress intermediate phase events; the final result event is still emitted
      --no-color                      Disable colored output
      --no-strict-host-key-checking   Disable SSH host key verification (insecure, for CI/automation only)
  -q, --quiet                         Suppress non-essential output
  -h, --help                          Show help

RUN/EXEC FLAGS
      --host string            Target host name
      --tag string             Select host by tag
      --exclude-host strings   Leave a host out of this run (can be repeated)
      --local                  Force local execution (through the local host if one is configured)
      --exclusive              Wait for an empty host and keep other runs off it (=false overrides the task)
      --cwd string             Remote subdirectory to run in (relative to project root)
      --probe-timeout string   SSH probe timeout
      --pull stringArray       Pull files from remote after the command
      --pull-dest string       Destination for pulled files
      --tail int               Print the last N lines of the run log after completion
      --tty                    Give the command a terminal, for prompts like sudo's (interactive use only)
      --skip-requirements      Skip require: checks
      --repeat int             (run and tasks, not exec) Run N times in parallel across hosts

EXAMPLES
  # Sync and run a command
  rr run "pytest tests/"

  # Run a configured task
  rr test

  # Just sync files
  rr sync

  # Run without syncing (already synced)
  rr exec "pytest tests/test_auth.py -v"

  # Override host
  rr run --host=gpu-box "python train.py"

  # Check connectivity
  rr status

  # Set up SSH keys for a new host
  rr setup mini

  # Diagnose issues
  rr doctor

  # Monitor all hosts in real-time
  rr monitor

  # Monitor specific hosts with faster refresh
  rr monitor --hosts=mini,gpu-box --interval=1s
```

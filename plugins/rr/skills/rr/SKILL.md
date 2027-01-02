---
name: rr
description: Sync code and run commands on remote machines. Use when running tests, builds or linters in a project that has a .rr.yaml, running commands remotely, syncing files to hosts, setting up remote development, letting several runs or agents share a host, or troubleshooting rr configuration.
user-invocable: true
allowed-tools:
  - Bash
  - Read
  - Edit
  - Grep
  - Glob
---

# rr (Road Runner) CLI

rr syncs code to remote machines and runs commands there. Handles host failover, file sync with rsync, distributed locking, and test output parsing.

## Quick Reference

```bash
rr run "make test"     # Sync files + run command
rr exec "git status"   # Run command without syncing
rr sync                # Just sync files
rr <taskname>          # Run named task from config
rr tasks               # List tasks
rr setup               # Set up rr in this project: writes .rr.yaml, prints next steps + guide
rr provision           # Install missing tools on hosts
rr doctor              # Diagnose issues
rr ps                  # Who holds each host, and who is waiting
rr unlock <host>       # Release a stuck lock (every run on the host; --slot N for one)
rr monitor --json --for 10m  # Follow the hosts: CPU, RAM and who holds each, one JSON line every 5s
```

## Running Tests While You Work

In a project with a `.rr.yaml`, run tests with its tasks (`rr tasks` lists them) instead of calling the test runner on this machine.

1. **While editing, run only what the change affects.** Name the test file or filter: `rr test src/cart.test.ts`, `rr test -- -k checkout`, `rr test -- ./internal/lock/... -run TestAcquire`. That's one command on one free host, back in seconds, and it leaves the other hosts to other runs.
2. **When the work is done, run the whole suite once.** `rr test` with no args. If the task has `shards:`, the suite is split over the hosts.
3. **When it fails, read before rerunning.** `details.failures` has the failed tests, `details.rerun` the command that runs only their files again (when rr is sure of it), and `log_file` the full output. Rerun only those tests.

If a run waits for a host, let it wait: `rr ps` shows who holds each host. Don't fall back to running the suite locally, and don't unlock a host whose holder is alive.

A command refused with "Run this through rr" comes from the project's `rr hook`. Run the command it names, in place of the one it refused, and keep anything else you had on the line. `RR_LOCAL=1` in front runs the original here, for the rare test that needs this machine. It covers the rest of the line too.

## Two-Config System

rr uses two config files:

| Config | Location | Purpose |
|--------|----------|---------|
| Global | `~/.rr/config.yaml` | Personal host definitions (SSH, directories) |
| Project | `.rr.yaml` | Shareable project settings (tasks, sync rules) |

**See [config.md](reference/config.md) for complete config reference.**

### Minimal Global Config

```yaml
version: 1
hosts:
  mini:
    ssh: [mac-mini.local, mac-mini-tailscale]
    dir: ${HOME}/projects/${PROJECT}
```

### Minimal Project Config

```yaml
version: 1
hosts: [mini]

tasks:
  test:
    run: pytest -v
```

rr ships default sync excludes (`.git`, `.venv`, `node_modules`, caches, agent dirs like `.claude/`) and applies `.gitignore`. A custom `sync.exclude` list **replaces** the defaults, so copy them in if you set one.

## Commands Overview

| Command | Purpose |
|---------|---------|
| `rr run "cmd"` | Sync files, then run command |
| `rr exec "cmd"` | Run command without syncing |
| `rr sync` | Just sync files |
| `rr pull <pattern>` | Download files from the remote |
| `rr <taskname>` | Run named task |
| `rr tasks` | List available tasks |
| `rr status` | Host connectivity and which remote dir this tree syncs to |
| `rr provision` | Install missing tools on hosts |
| `rr doctor` | Diagnose issues |
| `rr ps` | Show which runs hold each host and which are waiting |
| `rr unlock [host]` / `rr unlock --all` | Release stuck locks. `--slot N` releases one run on a host that several share |
| `rr prune` | Remove synced directories nothing needs any more. Syncs do this by themselves for the host they use |
| `rr hook` | Hook for Claude Code and Codex that stops local test commands a task covers (`replaces:`) |
| `rr host list/add/remove` | Manage hosts |
| `rr setup` | Set up rr in the current project |
| `rr setup <host>` | Set up SSH keys for one host |

**See [commands.md](reference/commands.md) for full command reference.**

### Common Flags

- `--host <name>` - Target specific host
- `--tag <tag>` - Select host by tag
- `--exclude-host <name>` - Leave a host out of this run (can be repeated)
- `--exclusive` - Wait for an empty host and keep other runs off it, for benchmarks and the like. Only matters on a host with `slots`. `--exclusive=false` overrides the task's `exclusive: true`. A task with `exclusive_with_args: false` shares by itself when you give it a path, so scope your runs. With args that don't pick tests, such as `-x`, add `--exclusive`
- `--local` - Run on this machine: through the `local: true` host (its lock, setup and `require`) if there is one, otherwise directly in your terminal
- `--cwd <dir>` - (`run`/`exec`) Directory to run in, relative to the project root
- `--tail N` - (`run`/`exec`/single-command tasks) Reprint the last N log lines after the result
- `--skip-requirements` - (`run`/`exec` only) Skip requirement checks
- `--tty` - Gives the command a terminal for a person typing at it (sudo prompts). Don't use it as an agent: without a terminal it fails with `CONFIG_INVALID`, and a command that would prompt needs the user to run it themselves
- `--no-phases` - Suppress intermediate phase events; the final result event is still emitted
- `--pretty` / `-p` - Human-readable output (spinners, colors). Default is structured JSON.

Run `rr --help` or `rr <command> --help` for complete flag reference.

## Tasks

Define reusable commands in `.rr.yaml`:

```yaml
tasks:
  test:
    description: Run tests
    run: pytest -v

  deploy:
    steps:
      - name: Build
        run: make build
      - name: Deploy
        run: ./deploy.sh
```

Run with: `rr test`, `rr deploy`

Named tasks always run from the project root, regardless of which subdirectory you invoke them from.

**See [tasks.md](reference/tasks.md) for parallel tasks, multi-step tasks, and dependencies.**

## Passing Arguments to Tasks

Tasks come in three types. The type determines whether extra args work:

| Type | Config field | Accepts args? | Example |
|------|-------------|---------------|---------|
| Single-command | `run:` | Yes | `rr test tests/test_api.py` |
| Multi-step | `steps:` | No (errors) | `rr deploy` |
| Parallel | `parallel:` | Only with `forward_args: true` | `rr test-all` |

Rules for single-command tasks:

- **Flag-like args need `--`.** rr parses flags before the task sees them, so `rr test -k foo` fails with "rr parses flags before the task sees them". Use `rr test -- -k foo`. Positional args (`rr test tests/foo.py`) work without it.
- **Args are shell-quoted.** `rr test -- -k "foo or bar"` arrives as one argument. Remote globs and `$VARS` in args are not expanded; put those in the task's `run` string.
- **Args are appended to the end** of the command, unless the command has an `{args}` placeholder. `{args:-default}` supplies a default when no args are given; `{{args}}` is a literal `{args}`.
- **Compound commands need a placeholder.** If `run` contains pipes, `&&`, `;`, redirections, `$()`, or backticks, passing args without an `{args}` placeholder is an error (otherwise the args would land on the last command in the pipeline).

```yaml
tasks:
  test:
    # rr test -- -k bond  =>  set -o pipefail; pytest -k bond -n 4 | tail -20
    run: set -o pipefail; pytest {args:-tests/} -n 4 | tail -20
```

Parallel tasks reject args, flags included, unless `forward_args: true` is set (`CONFIG_INVALID`, with a hint to set it and use `--`). With it, args are forwarded to every subtask (appended, or substituted into each subtask's `{args}`). Subtasks that are compound commands need an `{args}` placeholder, and multi-step subtasks can't take forwarded args. A forwarded test filter can leave some subtasks with zero matching tests (pytest exits 5).

```yaml
tasks:
  test-backend:
    parallel: [test-backend-api, test-backend-services]
    forward_args: true   # rr test-backend -- -k bond
```

**When a parallel task doesn't forward args, bypass it:**
```bash
rr run --cwd backend "uv run pytest tests/bond/ -v"
```

To check a task's type, subtasks, and flags: `rr <task> --help`. This is faster than reading `.rr.yaml`.

## Choosing the Right Command

```
Need to run something remotely?
├── Named task exists? → rr <task>
│   ├── Single-command task → rr <task> -- <args>
│   ├── Parallel task (forward_args: true) → rr <task> -- <args>
│   └── Parallel task (default) → rr run --cwd <dir> "<cmd> <args>"
├── No task, files may have changed → rr run "<command>"   (syncs first)
└── Files already synced → rr exec "<command>"   (faster, skips sync)
```

Quote the whole command: `rr run "make test"`. rr rejects `rr run <host> make test` and `rr run <task> -k foo` with an error that shows the correct form (`rr run --host <host> "..."` or `rr <task> -- ...`).

**Never nest rr inside rr exec.** rr may not be installed on the remote:
```bash
# Wrong:  rr exec "rr sync && pytest"
# Right:  rr run "pytest"
```

## Where Commands Run

- `rr run`/`rr exec` run in the remote equivalent of your **current subdirectory**. From `backend/`, `rr run "make"` uses `backend/Makefile`. Use `--cwd .` to run at the project root, or `--cwd <dir>` for another subdirectory. `details.remote_cwd` reports the subdirectory used.
- Absolute local paths under the project are rewritten to the remote project dir (`details.path_rewrites` counts them). Absolute paths outside the project draw a warning. Disable with `rewrite_paths: false`.
- In a linked git worktree, `${PROJECT}` expands to `<repo>@<worktree>`, so each worktree gets its own remote copy (and its own `node_modules`/`.venv`, which means a cold first sync).

## Reading rr Output

Output is structured by default. No flags needed.

- **stderr**: JSON phase events, one per line (`connect`, `lock`, `sync`, `exec`), then a final `{"type":"result",...}` line. A parallel run emits an `exec` `complete` or `failed` event as each subtask ends. Config warnings (unknown keys, removed settings) come first as `config` events with `status: warn`; fix what they name.
- **stdout/stderr**: the command's own output, passed through raw.
- **Exit code**: the remote command's exit code (124 when the task's `timeout` stopped it). If rr itself fails before the command runs (config, SSH, lock, sync, missing tools), it exits 1 and writes a JSON error envelope (`{"success":false,"error":{"code":...,"message":...,"suggestion":...}}`, plus `cause` when there's an underlying error) to stderr instead of a result event. Stopped with Ctrl+C or SIGTERM while waiting for a lock, it exits 130 with `INTERRUPTED`; nothing ran, so don't retry on your own. A parallel run stopped halfway exits 130 too, with a result. A single command stopped while it runs (by `timeout 60 rr test`, say) exits 130 with no result event; `rr logs` lists its log under the task's name. `rr doctor` exits 1 when a check fails.
- **Where it ran**: the `connect` event's `host` and `details.reason`. `local_flag` (`--local`) and `local_mode` are deliberate local runs; a `warn` with `hosts_unreachable` or `all_hosts_locked` is a fallback. With a `local: true` host configured, those runs report its name (e.g. `dev`) as `host`, not `local`, so branch on `details.reason`, never on `host == "local"`. Older rr binaries report `--local` as `hosts_unreachable`; treat that as `local_flag`.
- **A host that stopped answering**: rr says so after 5 seconds (a `waiting` event with only a `message`), and after 20 it moves on to the next host. With no other host, the run fails with `SSH_TIMEOUT` and a message that names the host. Don't retry in a loop: the host is overloaded, and every try logs in again.
- **Waiting on a lock**: a `lock` `waiting` event (one host) or `connect` `waiting` event (several hosts) names the holder in `details.holders` as soon as rr starts waiting. On a host with `slots` it lists every run there. Why this one can't join them is in `details.reason` of a `lock` event, and for each host in `details.hosts[].reason` of a `connect` event (see [machine-interface.md](reference/machine-interface.md#waiting-for-a-lock)).
- **Error codes**: branch on `error.code`. Missing required tools is `DEPENDENCY_MISSING` (older rr: `COMMAND_FAILED` with a message starting `Missing required tools`, so accept both); a mistyped host is `HOST_NOT_FOUND`; no `.rr.yaml` is `CONFIG_NOT_FOUND`, including in a worktree nested in the main checkout that lacks its own `.rr.yaml` (the message names the outer file rr skipped; copy or commit it in).

```json
{"type":"result","status":"failed","exit_code":1,"host":"mini","duration_s":14.2,"details":{"exec_duration_s":11.8,"log_file":"/home/me/.rr/logs/test-20260101-120000/output.log","summary":{"passed":41,"failed":1,"skipped":0,"errors":0},"failures":[{"name":"test_login","file":"tests/test_auth.py:42","message":"AssertionError: ..."}]}}
```

Useful `details` keys on the result event:

| Key | Meaning |
|-----|---------|
| `summary` | Test counts (pytest, jest, vitest, go test, Playwright, `node --test`, `bun test`), added up when the command runs several. `incomplete: true`: they can be too low, so read the log |
| `failures` | Failed tests with `name`, `file` (file:line), `message` |
| `rerun` | The command that runs only the failed files again |
| `timing` | Seconds spent on `connect_s`, `queue_s` (waiting for other runs), `sync_s`, `setup_s` and `exec_s`. Parallel runs have them per host, plus each subtask's `start_s`, `exec_s` and the `estimate` rr scheduled it by |
| `load` | How busy the host was during the command: `cpu_avg_pct`, `cpu_peak_pct`, `cpu_last_20s_pct`, `mem_peak_pct` and `cores`. Parallel runs have it per subtask, in `timing.tasks` |
| `no_tests` | The runner collected zero tests. `message` says what matched nothing. Exit code may still be 0. |
| `piped_exit_code` | Zero tests, or failed tests with exit code 0, plus a pipe: the exit code is the last pipeline stage's, not the runner's |
| `log_file` | Full raw output (`~/.rr/logs/...`). Read it instead of rerunning. |
| `hint` | Explanation of a likely local-vs-remote path mistake |
| `fallback` | Ran locally because no host was reachable or all were locked (`reason`; plus wait time and lock holders when locked) |
| `lock_lost` | Another run took the host over while this one was using it (this machine slept, or rr hung). Don't trust the outcome; run it again |
| `path_rewrites` | Number of local paths rewritten to remote paths |
| `remote_cwd` | Subdirectory the command ran in |
| `slot`, `slots` | The run's slot, from 0, and how many the host had. Only on a host with more than one |

Parallel tasks print nothing on stdout by default (only with `--stream` or `--verbose`). The result event has `total`, `passed`, `failed`, `skipped` (when nonzero), `hosts` (subtasks run per host), `log_dir`, and `failures` (per subtask: `task`, `host`, `exit_code`, `log_file`, `rerun`, and `tests` with the parsed failures or an `output_tail`). Those counts are subtasks; `summary` has the tests, added up. Use `--stream` to see live output prefixed with `[host:task]`.

You don't have to wait for the end of a long parallel run. Its `exec` `failed` events have each failed subtask's `tests`, `rerun` and `log_file` right away, and the logs in the `exec` `started` event's `details.log_dir` (`<subtask>_<index>.log`, with `-` for characters like `:` and `/`) fill while the subtasks run. With `--no-logs` neither field is there.

```bash
rr test 2>/dev/null          # stdout only: drops phase events, the result event, AND the command's own stderr
rr test --no-phases          # drops phase events only; command stderr and the final result event still go to stderr
rr test --tail 50            # reprint the last 50 log lines after the result
```

**See [machine-interface.md](reference/machine-interface.md) for the event schema and error codes.**

## Pitfalls

- **Pipes hide failures.** Without `pipefail`, `pytest | tail` exits with `tail`'s status. For `rr run`, set `shell: "bash -o pipefail -c"` on the host. Tasks don't use `shell`, so start their command with `set -o pipefail;`. When the runner's output shows failed tests anyway, the result has `status: failed`, `piped_exit_code` and the `failures` the output still names (`| tail -1` leaves only the count), but rr still exits 0. Tasks with `depends:` don't get this check.
- **Zero tests isn't success.** Check `details.no_tests` after narrowing with `-k`, `-t`, `-run`, or paths.
- **Don't poll the hosts.** A loop around `rr ps`, `rr status` or `rr monitor --once` logs in to every host each time, and enough of it hangs a host. After 20 of them in a minute rr refuses the next with `RATE_LIMITED`. To wait for a free host, start the run: it takes the first free one or queues. To see how a run went, read `timing` and `load` in its result. To follow hosts while something runs, use `rr monitor --json --interval 5s --for 10m`, which logs in once.
- **Join small commands.** Each `rr run` or `rr exec` logs in again. For several commands in a row, use one: `rr exec "git status; ls dist"`.
- **Locks are per host, shared across projects.** A run from another project on the same host blocks you, unless the host has free `slots`. With several hosts, rr takes the first idle one, then a free slot. If all are locked it waits up to `lock.wait_timeout` (5m) for one to free up, then fails. With `local_fallback: always` it runs locally instead: right away, or after that wait when one of the holders was started from this machine (never while a `local: true` host is locked). With one host it waits up to `lock.timeout` (5m). A parallel or sharded run lets waiting runs in after each subtask, so you wait for one subtask, not the whole suite.
- **`rr unlock` with no host only works when one host is configured.** With several, the host picker only appears in `--pretty` mode; otherwise pass a name (`rr unlock mini`) or `--all`.
- **A `local: true` host runs in your checkout.** It's a host in rotation (locked, selected in order), but it doesn't sync: the run sees your working tree as it is, and its output files land there. `--local`, local mode and fallback runs go through it too, with its lock, setup and `require` checks. Projects with no `hosts:` list include it automatically. If rr is killed, the job it started keeps the lock until it exits.
- **Runs on a host with `slots` overlap.** They share its CPU, memory, ports and databases. Let servers in tests listen on port 0 where they can, so the system picks a free port. Use `$RR_SLOT` (from 0, unique on the host) in a fixed port, database or temp directory name, and `$RR_SLOTS` to divide the cores. Two runs from the same checkout still take turns, and so do worktrees with `sync.worktree_isolation: false`. To test in parallel, work in separate git worktrees. See [config.md](reference/config.md#host-slots).
- **Parallel subtasks on the same host share one remote directory.** With `slots` they run in it at the same time. Have each write reports to its own path (`reports/unit.xml`, not `reports/junit.xml` for all). Pulled files land locally in `<dest>/<subtask>_<index>/`, named like the subtask's log file (`test:unit` first in the list lands in `test-unit_0/`).
- **Custom `sync.exclude` replaces the defaults.** Include `.git`, `node_modules`, `.venv` yourself.
- **Relative paths follow your cwd** for `run`/`exec` (see Where Commands Run). If a path fails, read `details.hint`.

## Remote Environment Bootstrap

Declare required tools with `require:`. rr checks they exist before syncing and fails with "Missing required tools: ..." (`DEPENDENCY_MISSING`) if not:

```yaml
# .rr.yaml
require: [go, node]

tasks:
  build:
    run: make build
    require: [cargo]  # Task-specific requirement
```

```yaml
# ~/.rr/config.yaml
hosts:
  gpu-box:
    ssh: [gpu.local]
    require: [nvidia-smi, python3]  # Host-specific requirements
```

`rr provision` installs missing tools that have built-in installers (40+). `rr run/exec --skip-requirements` skips the check.

**See [requirements.md](reference/requirements.md) for complete requirements reference.**

## Parallel Tasks and Dependencies

```yaml
tasks:
  test-all:
    setup: pip install -r requirements.txt   # Runs once per host before subtasks
    parallel: [test-unit, test-integration, test-e2e]
    fail_fast: false

  ci:
    depends:
      - parallel: [lint, typecheck]  # Run simultaneously
      - test                         # Then this
```

Subtask `pull:` runs as soon as that subtask ends, pass or fail, into `<dest>/<subtask>_<index>/`. A failed pull doesn't change the exit code. Subtasks get the same env and setup as single tasks: host `env`, then `defaults.env`, then task `env`; host `setup_commands` and `defaults.setup` run after `cd` into the project dir.

Parallel task flags: `--stream`, `--verbose`, `--quiet`, `--fail-fast`, `--max-parallel N`, `--no-logs`, `--dry-run`, `--local`, `--host`, `--tag`, `--exclude-host`. `--dry-run` shows the flattened subtask list and commands.

Dependency flags (tasks with `depends`): `--skip-deps` runs only the target task, `--from <task>` starts partway through the chain.

`shards: N` on a `run:` task splits its whole suite over the hosts when it's run without args. With `shard_with_args: true` runs with args split too; use `--shards 1` for a few files then. See [tasks.md](reference/tasks.md#sharded-tasks).

`setup:` works on `run:` and `steps:` tasks too: once per host before the task or its shards. Use it for what isn't synced, such as `setup: "[ -f node_modules/.package-lock.json ] || npm ci"`.

`--repeat N` on `rr run` or a `run:` or `steps:` task runs it N times in parallel across hosts for flake detection. With args it repeats the filtered run: `rr test --repeat 20 src/cart.test.ts`.

**See [tasks.md](reference/tasks.md) for details.**

## How It Works

1. **Host selection**: Tries hosts in order; for each host, tries its SSH aliases in order and logs in once. The next alias gets its turn when one fails or shows nothing for half a second. A `local: true` host is this machine and needs no SSH. `--local` skips this and needs no hosts configured; it uses the local host when there is one
2. **Locking**: Takes a lock on the host; if it's locked, tries the next host. If none is idle, takes a free slot on a host with `slots`
3. **Requirements**: Verifies required tools exist (if configured)
4. **File sync**: rsync with exclude/preserve patterns (skipped for a `local: true` host, which runs in the project dir)
5. **Execution**: Runs the command with configured env and setup commands, then releases the lock

## Troubleshooting

| Problem | Fix |
|---------|-----|
| SSH fails | Check `ssh <alias>` manually, verify `~/.ssh/config` |
| `SSH_AUTH_FAILED` but `ssh` works | Key not in agent: `ssh-add ~/.ssh/id_ed25519`, add `AddKeysToAgent yes` to SSH config |
| `SSH_HOST_KEY` | Host not in `~/.ssh/known_hosts` yet: verify the fingerprint, then `ssh -o StrictHostKeyChecking=accept-new <alias> exit` |
| "command not found" | Add `setup_commands` or `shell: "zsh -l -c"` to the host; check `require` |
| Sync slow | Add large dirs to `sync.exclude` |
| `LOCK_HELD` / lock timeout | See who holds it with `rr ps`. Run it again later. Use `rr unlock <host>` only when that holder is gone; never `--all`, which frees live runs too. On a host with `slots`, `rr unlock <host>` frees every run there, so add `--slot N` with the dead run's slot from `rr ps` |
| `LOCK_FAILED` | The host can't create or write the lock. No other run holds it, so don't wait or `rr unlock`. Fix permissions or disk space on the host, or set `lock.dir` |
| Unknown task flag error | Put task args after `--` |

**See [troubleshooting.md](reference/troubleshooting.md) for detailed diagnostics.**

## Setting Up a Project

When asked to set up rr (or a project has no `.rr.yaml`, or hosts are missing), run `rr setup` from the project root and follow what it returns. It writes a `.rr.yaml` with `require:` and `tasks:` for the detected stack when there isn't one (an existing file is left alone), and returns `data.next_steps` in order plus `data.guide`, the how-to and failure fixes for each step. Hosts need details only the user has, so it never adds them: ask the user, then `rr host add`. Run `rr setup` again to see what's left.

Two settings make a project work well for agents, so suggest them if they're missing: `replaces:` with the `rr hook` hook ([tasks.md](reference/tasks.md#commands-a-task-replaces)), and `shards:` on a test task that takes more than a minute or so when there are several hosts ([tasks.md](reference/tasks.md#sharded-tasks)).

When several agents wait in line for a host that has cores and memory to spare, suggest `slots` on it. Tests that never ran side by side can fight over ports, databases and files, so go through the steps in [config.md](reference/config.md#host-slots) first.

## Reference Files

- **[config.md](reference/config.md)** - Complete config reference (global + project)
- **[commands.md](reference/commands.md)** - All commands and flags
- **[tasks.md](reference/tasks.md)** - Task definitions, parallel execution, multi-step
- **[requirements.md](reference/requirements.md)** - Remote environment bootstrap
- **[machine-interface.md](reference/machine-interface.md)** - JSON output and error codes
- **[troubleshooting.md](reference/troubleshooting.md)** - Diagnostics and common fixes

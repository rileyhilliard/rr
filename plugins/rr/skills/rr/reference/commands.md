# Commands Reference

For the most current flags and options, run `rr --help` or `rr <command> --help`.

## Global Flags

These work with any command:

- `--pretty` / `-p` - Human-readable output with spinners and colors (default is structured JSON)
- `--machine` / `-m` - No-op, kept for backward compatibility (structured output is already the default)
- `--no-phases` - Suppress intermediate phase events on stderr; the final result event is still emitted
- `--config <path>` - Use a specific project config instead of discovering `.rr.yaml`
- `--no-strict-host-key-checking` - Skip SSH host key verification (CI only)
- `--no-color` - Disable colored output
- `-q` / `--quiet` - Suppress non-essential output

There's no `-v` global flag. `rr test -- -v` passes `-v` to the task; `rr test -v` without the `--` errors with a hint to add it. The old global `--verbose` still parses but is hidden, has no effect, and emits a `config` warn event. Use `RR_DEBUG=1` for debug logs.

## Core Commands

### `rr run "cmd"`

Sync files, then run command on remote host. Emits JSON phase events to stderr by default; use `--pretty` for spinners. Runs in the remote equivalent of your current subdirectory.

```bash
rr run "make test"
rr run "npm run build"
rr run --host mini "cargo test"
rr run --cwd . "make"              # Run at the project root from a subdirectory
rr run --pretty "make test"        # Human-readable output
rr run --repeat 5 "pytest tests/"  # Run 5x across hosts for flake detection
rr run --pull "coverage.xml" "pytest --cov --cov-report=xml"
```

**Flags:**
- `--host <name>` - Target specific host
- `--tag <tag>` - Select host by tag
- `--exclude-host <name>` - Leave a host out of this run (can be repeated). rr never connects to it or falls back to it. Unknown names fail with `HOST_NOT_FOUND`; naming the `--host` host, using it with `--local`, or leaving no host fails with `CONFIG_INVALID` before anything starts
- `--exclusive` - Wait until the host is empty and keep other runs off it. Only matters on a host with `slots` above 1
- `--probe-timeout <duration>` - SSH probe timeout (e.g., `5s`)
- `--local` - Force local execution (on the `local: true` host, with its lock and setup, when one is configured)
- `--cwd <dir>` - Directory to run in, relative to the project root (can't escape it)
- `--skip-requirements` - Skip requirement checks
- `--repeat <N>` - Run command N times in parallel across available hosts (flake detection). Above 1, not allowed with `--pull`, `--pull-dest`, `--tail` or `--probe-timeout`
- `--pull <pattern>` - Pull files back after the command, even if it failed (repeatable)
- `--pull-dest <dir>` - Local destination for `--pull`
- `--tail <N>` - Reprint the last N lines of the run log after the result
- `--tty` - Give the command a terminal, for a person at an interactive shell answering a prompt (sudo, apt). Agents shouldn't use it: rr rejects it with `CONFIG_INVALID` when stdin or stdout isn't a terminal. If a command needs a password prompt, ask the user to run it with `--tty` themselves. Not allowed with `--repeat` or on a `local: true` host

### `rr exec "cmd"`

Run command on remote host without syncing files first.

```bash
rr exec "ls -la"
rr exec "git status"
rr exec --host server "cat /var/log/app.log"
```

**Flags:** Same as `run`, except `--repeat`

### `rr sync`

Sync files to remote host without running a command.

```bash
rr sync
rr sync --dry-run
rr sync --host mini
```

**Flags:**
- `--host <name>` - Target specific host
- `--tag <tag>` - Select host by tag
- `--probe-timeout <duration>` - SSH probe timeout
- `--dry-run` - Show what would be synced

### `rr <taskname>`

Run a named task from `.rr.yaml`.

```bash
rr test
rr build
rr test tests/test_api.py  # Extra args appended to single-command tasks
rr test -- -k login -x     # Flag-like args go after --
```

rr parses flags before the task does, so `rr test -k login` fails with a hint to use `--`. For a parallel task without `forward_args: true`, extra args fail with `CONFIG_INVALID` and a hint to set `forward_args: true` and use `--`. `pull`, `logs`, `provision`, and every other built-in command name are reserved and can't be task names.

With `--pretty`, a failed test task prints a failure block (failing tests with `file:line` and message) after the status line.

**Single-command and multi-step task flags:** `--host`, `--tag`, `--exclude-host`, `--exclusive` (`--exclusive=false` overrides the task's `exclusive: true`), `--probe-timeout`, `--local`, `--repeat`, `--tail`, `--tty` (humans only, as for `rr run`; a task with `depends` needs `--skip-deps` with it), plus `--skip-deps` and `--from <task>` when the task has `depends`. `--repeat` takes the task's args too (`rr test --repeat 20 a.test`) but isn't allowed above 1 with `--tail` or `--probe-timeout`. Tasks don't take `--cwd`, `--pull`, or `--skip-requirements`; they always run from the project root.

**Parallel task flags:** `--host`, `--tag`, `--exclude-host`, `--exclusive`, `--local`, `--stream`, `--verbose`, `--quiet`, `--fail-fast`, `--max-parallel N`, `--no-logs`, `--dry-run`.

**Sharded task flags** (`shards:`): the single-command flags, plus `--shards N`, `--stream`, `--fail-fast`, `--max-parallel N`, `--no-logs`, `--dry-run`. `--tail` and `--tty` are refused when the run is split, and `--stream`, `--fail-fast`, `--max-parallel` and `--no-logs` when it isn't (args without `--shards` or `shard_with_args`, `--shards 1`, `--local`, or `--repeat` above 1).

Run `rr <task> --help` to see a task's type, command or subtasks, and flags.

### `rr tasks`

List all available tasks.

```bash
rr tasks
rr tasks --json
```

`rr tasks` validates the project config (it doesn't need hosts). An invalid config exits 1 with the error envelope on stderr.

## Host Management

### `rr host list`

List configured hosts.

```bash
rr host list
rr host list --json
```

### `rr host add`

Add a new host interactively. While no host is local, the wizard first asks whether the host is this machine or a remote one.

```bash
rr host add
rr host add --skip-probe
```

**Non-interactive mode:**
```bash
rr host add --name dev-box \
  --ssh "dev.local,dev-tailscale" \
  --dir '~/projects/${PROJECT}' \
  --tag fast \
  --env "DEBUG=1"

# This machine as a local host (runs in place, no SSH or sync)
rr host add --local --name dev --tag fast
```

`--local` needs `--name`, takes `--tag` and `--env`, and can't be combined with `--ssh` or `--dir` (`CONFIG_INVALID`). A second local host is refused with the name of the existing one. The host can't be named `local`.

### `rr host remove`

Remove a host from config.

```bash
rr host remove myserver
rr host rm old-machine
```

It asks for confirmation, so it needs a terminal. If the host is reachable, it also deletes the host's `dir` there, with `${PROJECT}` expanded for the directory you run it from.

## Diagnostics & Monitoring

### `rr doctor`

Run diagnostic checks.

```bash
rr doctor
rr doctor --fix           # Auto-fix fixable issues
rr doctor --requirements  # Check requirement status
rr doctor --path          # Compare login vs interactive shell PATH on hosts
rr doctor --pretty        # Human-readable report (default is a JSON envelope)
```

Doctor grades each check by whether a run would fail, and exits 1 if any check fails, 0 if there are only warnings. The JSON envelope says `success: true` either way; `data.summary.fail` counts failures, and `data.summary.all_clear` is true only when nothing failed or warned.

- Inside a project, host checks cover only the project's hosts; outside a project, every global host.
- An unreachable host is a warning while another host is reachable or `local_fallback` would take over, and a failure otherwise. It's reported once, on its `host_<name>` check, even with `--path`/`--requirements`.
- A missing SSH agent (`ssh_agent`), missing default key (`ssh_key`), or missing `.rr.yaml` (`config_file`) is a warning. The SSH agent and key checks are skipped when every host in scope is local.
- In a worktree nested inside another checkout with no `.rr.yaml` of its own, `config_file` fails and names the outer `.rr.yaml` rr skipped (see `CONFIG_NOT_FOUND` in [machine-interface.md](machine-interface.md)).
- `host_slots` is there when a host has `slots` above 1. It warns when `lock.enabled: false` turns them off. The worktree check says when `worktree_isolation: false` keeps worktrees from sharing slots.
- `--requirements` checks each host's `require:` tools (`requirements_<host>`, a failure when any are missing; the suggestion points to `rr provision` when rr can install them) and remote rsync (`rsync_remote_<host>`).

### `rr monitor`

CPU, RAM, GPU, disk and network of the hosts, and who holds each one.

```bash
rr monitor --json --interval 5s --for 10m   # Follow the hosts, one JSON line per reading
rr monitor --once --json                    # One look, as one JSON document
rr monitor --once                           # One look, as a table
rr monitor                                  # Dashboard, needs a terminal
```

To follow hosts over time, use `--json` and not a loop around `--once`: it logs in to each host once for the whole watch, and a loop is refused with `RATE_LIMITED` after 20 looks in a minute. You don't need it to find out how a run went, since the result has `timing` and `load`.

A watch writes one line to stdout per interval (default `5s`, at least `2s`) and stops after `--for` (default `30m`):

```json
{"type":"reading","timestamp":"2026-01-15T10:30:05Z","hosts":[{"name":"mini","online":true,"cpu":{"percent":42.5,"cores":8},"ram":{"percent":25},"lock":{"holder":"me@laptop","command":"go test ./...","slots":1,"used_slots":1,"runs":[{"holder":"me@laptop","command":"go test ./...","held_slots":[0]}]}},{"name":"dev","late":true}]}
{"type":"end","reason":"time_up","readings":120}
```

- `lock` describes the longest-running run on the host. It also has `slots` (how many the host has while these runs use it), `used_slots` (how many are taken) and `runs[]`, one entry per run with `holder`, `command`, `started` and `held_slots`, the numbers of its slots. A run with the whole host has `held_slots: [0]`, and `slots` is 1.
- `late: true` means the host's sample wasn't back in time. It comes in the next reading.
- `online: false` comes with an `error`. rr asks the host again for the next reading.
- `reason` is `time_up` (exit 0), `stopped` for Ctrl+C or SIGTERM (exit 130), or `no_hosts` when no host ever answered (exit 1, with the `error` in this line).

Without `--hosts` it covers the project's hosts. `--hosts` can name any configured host, including one the project's `hosts:` list leaves out (often the local host), and an unknown name fails with `HOST_NOT_FOUND`.

**Keyboard shortcuts** in the dashboard:
- `q` / `Ctrl+C` - Quit
- `r` - Force refresh
- `s` - Cycle sort order
- Arrow keys / `hjkl` - Move selection
- `Enter` / `Esc` - Open / close host detail view
- `p` - Cycle process sort (detail view)
- `?` - Show help

### `rr status`

Show connection and sync status.

```bash
rr status
rr status --json
```

Shows each host's alias probe results, which host would be selected, and which remote directory the current tree syncs to. Output is a JSON envelope by default.

Hosts are listed in the order a run tries them. With a `hosts:` (or `host:`) in `.rr.yaml`, that's the project's hosts in the listed order, and `scope` is `project`. In local mode (`local_fallback` on and no hosts), it's this machine only (the local host, or `local`), and `scope` is `local`. Otherwise it's every global host alphabetically, and `scope` is `global`. `selected` is the first free host in that order, or the first busy one when none is free.

Each host has `healthy` and a `status`: `free`, `busy`, `not_answering` (it accepts SSH but doesn't answer a command) or `unreachable`. Only the first two are healthy, and `error` says why the others aren't.

## Setup & Utilities

### `rr init`

Create `.rr.yaml` configuration.

```bash
rr init
rr init --host myserver
rr init --force
rr init --non-interactive --host user@server
```

`--host` also takes the name of a host already in the global config, a local host included (`rr init --non-interactive --host dev`). The interactive host list offers "This machine (local, run in place)" while no host is local.

**Flags:**
- `--host <host>` - SSH host
- `--remote-dir <path>` - Remote directory
- `--name <name>` - Friendly host name
- `--force` - Overwrite existing config
- `--non-interactive` - Skip prompts
- `--skip-probe` - Skip SSH testing

### `rr pull`

Pull files from remote host to local machine.

```bash
rr pull "build/output.bin"
rr pull "logs/*.log" --dest ./local-logs
rr pull --dry-run "dist/"
```

**Flags:** `--host`, `--tag`, `--probe-timeout`, `--dest <dir>`, `--dry-run`

### `rr setup`

Set up rr in the current project. Detects the stack (`go.mod`, `package.json`, `pyproject.toml`, `Cargo.toml`, `Makefile`) and writes `.rr.yaml` with `require:` and `tasks:` when the project has none; never overwrites one. Returns `{global_config, hosts, project_config, created, stack, next_steps, guide}`: follow `next_steps` in order, using `guide` for how-tos and failures. A nested worktree without its own `.rr.yaml` fails with `CONFIG_NOT_FOUND` instead of writing one.

```bash
rr setup
rr setup --pretty   # same report for a person
```

### `rr setup <host>`

Configure SSH keys and test connection.

```bash
rr setup myserver
rr setup user@192.168.1.100
```

A configured host's name uses its first `ssh` entry. Copying a key needs a terminal, because ssh may ask for a password. Without one the command fails, with the `ssh-copy-id` command to run in `suggestion`.

A local host has no SSH to set up: `rr setup dev` fails with `CONFIG_INVALID`.

### `rr unlock`

Force-release the lock on a remote host. The holder refreshes its lock every 30 seconds; a lock that stops being refreshed goes stale after `lock.stale` and is reclaimed automatically, after stopping what its run left running on the host. Locks held by a dead rr process on your own machine are reclaimed once their command is gone. On a local host that can take until the job exits by itself. `rr unlock` doesn't stop anything on the host.

```bash
rr unlock              # Only host (with several hosts: picker in --pretty mode, error otherwise)
rr unlock dev-box      # Specific host
rr unlock dev-box --slot 1  # Only the run in slot 1, on a host that several share
rr unlock --all        # The project's hosts (all global hosts outside a project)
```

Without `--slot` it releases every run on the host. `released[]` in the result lists them, each with `user`, `hostname`, `command`, `dir` and `held_slots`. `--slot` needs one host, so it can't be combined with `--all`. `rr ps` shows each run's slot. A slot that no run has is reported as `not_locked`, with the ones that are taken in `held_slots`, and exits 0.

### `rr ps`

Show which runs hold each host, and which are waiting for it, in order. It only reads. Alias: `rr locks`.

```bash
rr ps                   # The project's hosts (all global hosts outside a project)
rr ps --host m4-mini    # One host
```

`data.hosts[]` has `name`, `status` (`free`, `busy`, `not_answering`, `unreachable`), `holder` (`user`, `hostname`, `command`, `dir`, `pid`, `age_s`, `same_machine`) and `waiting[]` with the same fields plus `resuming` and `exclusive` (that run needs an empty host).

On a host with `slots`, several runs can hold it:

| Field | Meaning |
|-------|---------|
| `holders[]` | Every run on the host, longest-running first. Same fields as `holder`, plus `held_slots`, the numbers of the slots it has |
| `holder` | The first of them |
| `slots` | How many slots the host has now, 1 while an exclusive run has it. This machine's setting when the host is free |
| `free_slots` | How many a new run from this machine and directory could take now. 0 when another run uses the directory, when a waiting run needs the host empty, or when the host is shared at another `slots` number |

`status` is `busy` as soon as anyone is on the host, also with slots free. `error` says why a host, or only its queue, couldn't be read. Exits 1 only when no host answered.

### `rr prune`

Remove synced directories nothing needs any more, beside the project's own on each host. Syncs already do this for the host they use (`sync.prune_worktrees`, default `true`), so run it only for hosts no sync has reached lately, or once after upgrading from rr 0.30 or older.

```bash
rr prune --dry-run       # List what would be removed, and why
rr prune                 # Every project host
rr prune --host m4-mini  # One host
```

`removed[].reason` is `worktree_gone` (its git worktree is deleted), `source_gone` (its local directory is deleted) or `idle` (not used by a sync or `rr exec` for `defaults.prune_idle_days`, 14 by default). The last two cover every project synced from this machine to the same parent directory. It takes each host for itself, whatever its `slots`. A host that's running something is left alone, reported as `busy`, and rr exits 1. Run `--dry-run` and show the user the list before a real `rr prune`: it deletes installed dependencies along with the synced files.

### `rr hook`

Reads a coding agent's shell command as JSON on stdin and exits 2, with the rr command to use on stderr, when a task's `replaces:` covers it. Otherwise it exits 0. Claude Code and Codex run it as a `PreToolUse` hook; `rr hook --help` has the settings to add. See [tasks.md](tasks.md#commands-a-task-replaces).

### `rr provision`

Install tools listed in `require` that are missing on hosts.

```bash
rr provision              # Check and install on all project hosts
rr provision --check      # Report only
rr provision --host mini  # One host
rr provision --yes        # Skip confirmation prompts
```

Without a terminal it installs without asking, so run `--check` first to see what's missing. In structured mode installer output goes to stderr. The exit code is 1 when a host can't be checked (with `--check` too) or an install fails, and 0 when `--check` only finds missing tools; the result has the reason in the host's or the requirement's `error`.

### `rr logs`

Run logs live in `~/.rr/logs/<name>-<timestamp>/` (single runs write `output.log`; parallel runs write one file per subtask plus `summary.json`).

```bash
rr logs                    # List recent log directories
rr logs clean              # Apply the retention policy
rr logs clean --older 7d   # Delete logs older than a duration
rr logs clean --all        # Delete all logs
```

### `rr update`

Update rr to latest version.

```bash
rr update
rr update --check   # Only check for a newer version
rr version
```

If Homebrew installed rr, `rr update` runs `brew upgrade --cask rileyhilliard/tap/rr` (`--force` runs `brew reinstall`), so Homebrew's record of the installed version stays right. Otherwise it replaces the binary, but only when the download's SHA-256 matches the release's `checksums.txt`. Native Windows isn't supported: run rr in WSL.

### `rr completion <shell>`

Generate shell completion script.

```bash
rr completion bash > /etc/bash_completion.d/rr
rr completion zsh > "${fpath[1]}/_rr"
rr completion fish > ~/.config/fish/completions/rr.fish
```

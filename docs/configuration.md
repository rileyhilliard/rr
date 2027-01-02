---
title: Configuration reference
description: Every setting in the global config (~/.rr/config.yaml) and the project config (.rr.yaml), with defaults and examples.
group: reference
order: 10
---

# Configuration reference

`rr` uses two configuration files: a **global config** for your personal host definitions and a **project config** for shareable project settings.

## Contents

- [Configuration overview](#configuration-overview)
- [Global config (~/.rr/config.yaml)](#global-config-rrconfigyaml)
- [Project config (.rr.yaml)](#project-config-rryaml)
- [Host resolution order](#host-resolution-order)
- [Sync](#sync)
- [Lock](#lock)
- [Running several things on one host](#running-several-things-on-one-host)
- [Tasks](#tasks)
- [Requirements](#requirements)
- [Output](#output)
- [Monitor](#monitor)
- [Duration syntax](#duration-syntax)
- [Validation rules](#validation-rules)
- [Minimal config](#minimal-config)

## Configuration overview

| Config | Location | Purpose | Share with team? |
|--------|----------|---------|------------------|
| Global | `~/.rr/config.yaml` | Host definitions and personal defaults | No |
| Project | `.rr.yaml` in project root | Sync rules, tasks, lock settings | Yes |

**Why the split?** Host configurations include personal SSH settings, directory paths, and machine-specific details that differ between team members. Keeping them in a global config means your `.rr.yaml` can be committed to version control without conflicts.

## Global config (~/.rr/config.yaml)

The global config stores your personal host definitions. Create it with `rr host add` or manually.

### Location

The global config is always at `~/.rr/config.yaml`. If the file doesn't exist, `rr` uses defaults.

### Complete global config example

```yaml
version: 1

hosts:
  mini:
    ssh:
      - mac-mini.local
      - mac-mini-tailscale
      - user@192.168.1.50
    dir: ${HOME}/projects/${PROJECT}
    tags:
      - fast
      - local
    env:
      GOPATH: /home/user/go
      DEBUG: "1"

  server:
    ssh:
      - dev-server
    dir: /var/projects/${PROJECT}
    tags:
      - linux

defaults:
  local_fallback: never
  probe_timeout: 2s

logs:
  dir: ~/.rr/logs
  keep_runs: 10
```

### Global config fields

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `version` | int | `1` | Config schema version. Currently must be `1`. |
| `hosts` | map | `{}` | Remote host definitions (see below). |
| `defaults.local_fallback` | string | `never` | When to run locally: `never`, `on-unreachable` (hosts down or unconfigured), or `always` (also when every host is locked). A local run goes through the [local host](#local-host) if you have one. Booleans still work: `true` = `always`, `false` = `never`. |
| `defaults.probe_timeout` | duration | `2s` | How long a host has to accept the connection and answer over SSH. Authentication is timed separately, at 2 minutes, so you have time to approve a key in your SSH agent. |
| `defaults.rewrite_paths` | bool | `true` | Rewrite local absolute paths in commands and task args to their remote equivalents before running. |
| `defaults.prune_idle_days` | int | `14` | Remove a synced directory from a host after this many days without a sync or `rr exec`. `0` keeps them. See [Remote cleanup](#remote-cleanup). |
| `logs.dir` | string | `~/.rr/logs` | Where run logs are written (single runs and parallel tasks). |
| `logs.keep_runs` | int | `10` | Keep this many recent runs per task name, over all projects, and every run that ended less than an hour ago. `0` disables count-based cleanup. |
| `logs.keep_days` | int | `0` | Delete logs older than this many days. `0` disables it. |
| `logs.max_size_mb` | int | `0` | Delete the oldest logs to keep the finished ones under this total size. `0` disables it. |

Log cleanup runs after each run, in this order: `max_size_mb`, then `keep_days`, then `keep_runs`. `rr logs` lists log directories and `rr logs clean` applies the policy on demand (`--all` deletes every log directory, `--older 7d` deletes by age). A log directory is any directory in `logs.dir` named `<task>-YYYYMMDD-HHMMSS`, optionally ending in `.N`, that holds only what a run leaves there: a single run's `output.log`, or a parallel run's `summary.json` and the logs it lists. `rr` can't tell your own folder apart if it has such a name and is empty or holds just an `output.log`, so give `logs.dir` a directory of its own. The log of a run that's still going is never deleted. One that ended less than an hour ago can only go because of `max_size_mb`, `--all` or `--older`, so the `log_file` in a result is still there when you read it. Cleanup leaves other folders and symlinks alone, and also a log directory you put a file of your own in.

### Host fields

Each host entry configures a remote machine.

```yaml
hosts:
  mini:
    ssh:
      - mac-mini.local
      - mac-mini-tailscale
    dir: ${HOME}/projects/${PROJECT}
    tags:
      - fast
    env:
      DEBUG: "1"
    shell: "zsh -l -c"
    setup_commands:
      - export PATH=$HOME/.local/bin:$PATH
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `ssh` | list | yes, unless `local` | SSH connection strings, preferred in order. |
| `dir` | string | yes, unless `local` | Working directory on remote. Supports variable expansion. Sync deletes whatever in it isn't in the project, so `rr` won't sync to the login user's home directory, a parent of it, or `/`. A path can start with `~/`, but not with `~name`, and can't contain wildcards or shell variables. Use a directory just for the project, like `~/rr/${PROJECT}`. |
| `local` | bool | no | Make this host the machine `rr` runs on. Can't be combined with `ssh` or `dir`. See [Local host](#local-host). |
| `tags` | list | no | Tags for filtering with `--tag` flag. |
| `env` | map | no | Environment variables for commands on this host. See [How commands are built](#how-commands-are-built). |
| `shell` | string | no | Shell for `rr run` and `rr exec`, ending in a flag (e.g., `zsh -l -c`). Default is `$SHELL -c`. Tasks and `--repeat` don't use it, see [How commands are built](#how-commands-are-built). |
| `setup_commands` | list | no | Commands to run before each command (e.g., `source ~/.nvm/nvm.sh`). |
| `require` | list | no | Tools that must exist on this host (verified before running commands). |
| `slots` | int | no | How many runs, or subtasks of a parallel one, may use this host at once. Default `1`, at most `1000`. Has to be a whole number. See [Running several things on one host](#running-several-things-on-one-host). |

### SSH connection strings

Each entry in `ssh` can be:

- **Hostname**: `mac-mini.local`
- **User@host**: `deploy@server.example.com`
- **SSH config alias**: `dev-server` (from `~/.ssh/config`)
- **IP address**: `192.168.1.50`

The full form is `[user@]host[:port]`: `deploy@192.168.1.50:2222`. An IPv6 address needs brackets to have a port (`[fd00::1]:2222`), and works without them otherwise. A user or port in the entry wins over `User` and `Port` in `~/.ssh/config`; anything the entry leaves out still comes from there.

`rr` dials all of a host's aliases at once and prefers the earlier ones: when a later one connects first, `rr` gives the earlier ones another half second. This is useful when a machine is reachable via multiple networks (e.g., local network vs. VPN).

**Passwordless SSH is required.** You must be able to run `ssh <alias>` without entering a password. See the [SSH setup guide](ssh-setup.md) if you need to configure key-based auth.

### Local host

A host with `local: true` is the machine you run `rr` from, in rotation with your remote hosts instead of only as a fallback. Use it when your own machine is as fast as the remotes.

```yaml
hosts:
  dev:
    local: true
    tags: [fast]
    setup_commands:
      - export PATH=$HOME/.local/bin:$PATH
  m4-mini:
    ssh: [m4-mini.local, m4-mini-tailscale]
    dir: ~/rr/${PROJECT}
```

It's a host like any other:

- **Selection**: it's tried in host order (the project's `hosts:` list, or alphabetical), and `--host dev` and `--tag fast` pick it.
- **Locking**: it takes the same lock as a remote host, at `<lock.dir>/rr.lock` on this machine, so two `rr` runs don't both land on it unless it has [`slots`](#running-several-things-on-one-host). `rr unlock dev` releases it. When it's the only candidate (the project's only host, or picked with `--host` or `--tag`) and it's busy, `rr` waits up to `lock.timeout` (default 5m), as for any single host. When it's one of several hosts and they're all busy, `rr` cycles through them for up to `lock.wait_timeout` (default 5m), then fails. Projects only queue behind each other here when they use the same `lock.dir`, so leave it at the default (or set the same value) in every project that runs on this machine.
- **A killed `rr` doesn't free it early**: the lock records the process group of each job it's running (`jobs` in `info.json`). If `rr` is SIGKILLed, the jobs keep running in your checkout, and the lock stays held, and never goes stale, until the last one exits. After that, the dead `rr`'s lock is cleared at once, as on any host.
- **Parallel tasks**: it takes subtasks from the shared queue like each remote host, one at a time unless it has `slots`.
- **Commands**: they're built as for a remote host: `setup_commands` for every command, `shell` for `rr run` and `rr exec`, the host's `env` for tasks (`rr run` doesn't apply host `env` on any host), and the `require:` checks. Like an SSH session, a command starts in your home directory, then `cd`s into the project.
- **`rr status`, `rr doctor`, `rr monitor`**: it shows as reachable without an SSH probe, doctor's `--path`/`--requirements` checks run on this machine, and the monitor reads its metrics and lock locally.

What's different:

- **It runs in place**, in the local project directory (the directory holding `.rr.yaml`, or the current directory without one), with no rsync. So `ssh` and `dir` aren't allowed, and local paths in commands aren't rewritten. A run sees your working tree as it is, including edits you make while it runs, and anything it writes (build output, coverage files) lands in your checkout. Subtasks of a parallel task that land on it share that directory, the same as subtasks on one remote host share its `dir`.
- **It keeps your environment.** A remote `rr run` or `rr exec` sources `~/.bashrc` and `~/.zshrc` first, because SSH sessions don't. On a local host it skips that, and every command inherits `rr`'s environment, so an activated virtualenv or `nvm use` stays in effect.
- **Its shell for `rr run` and `rr exec` is `$SHELL`**, the way a remote runs your login shell, unless `$SHELL` isn't a POSIX shell (fish, nu): then it's `/bin/bash`. Set `shell` to pick another. Tasks run under `/bin/sh`.
- **It has no terminal**, like an SSH command without a pty: a command that reads `/dev/tty` (a password prompt) fails at once instead of hanging. Ctrl+C stops the command and anything it started in the background before the lock is released; a second Ctrl+C kills them and quits.
- **Sync and pull.** `rr sync` and `rr pull` never pick it: with no `--host` they use the first remote host, and `--host dev` is a config error, since there's nothing to sync to or pull from. A run's `pull:` or `--pull` copies the files from the project directory to the destination with a local rsync. When the destination is the project directory itself, nothing is copied and the pull phase is reported as skipped (`reason: same_dir`). Parallel subtasks get their own `<dest>/<name>_<index>/` copy, as on a remote host. `rr prune` reports it as skipped.

Only one host can be `local`, and it can't be named `local`: that name is what structured output reports for a bare local run (below). Local hosts aren't supported on Windows, since commands run through `/bin/sh`; run `rr` from WSL instead.

Add one with `rr host add --local --name dev` (`--tag`, `--env` and `--slots` work as for a remote host; it can't be combined with `--ssh` or `--dir`). The interactive `rr host add` and `rr init` also offer "This machine" when no host is local yet.

**Adding one to an existing setup:** a project without a `hosts:` list uses every global host, in alphabetical order. Adding a local host therefore puts this machine into the rotation of every such project, and first if its name sorts first. Give those projects a `hosts:` list, or pick a name that sorts after your remotes, if you don't want that.

How it relates to the other ways of running locally:

- `--local`, local mode (a project with `local_fallback` on and no `host`/`hosts`), and a `local_fallback` run go through the local host, as if `--host` had named it. They take its lock (waiting up to `lock.timeout`, and stopping with `INTERRUPTED` if you press Ctrl+C), get its `setup_commands` and `require` checks plus the project's `defaults.setup` (tasks also get its `env`, `rr run` its `shell`), and run in their own session with no terminal. A task runs at the project root; `rr run` keeps the directory you ran it from. A parallel task run with `--local` uses the local host as its one worker, and waits for its lock the same way: one `lock` `waiting` event in structured output, and `INTERRUPTED` on Ctrl+C before any subtask has started. Structured output names the host (`dev`), skips sync with `reason: in_place`, and `details.local_reason` or `details.fallback` still says why the run is here.
- Without a local host, those runs execute here directly: no lock, none of a host's settings, the command attached to your terminal, reported as host `local` with sync skipped as `local`.
- `local_fallback` still applies when no host can be used, but with a local host in the pool that rarely happens, since it's always reachable. When every host is locked and the local host is busy (in this run's pool or not, for example left out by `hosts:` or `--tag`), `rr` waits for a host (up to `lock.wait_timeout`) and then fails, even with `local_fallback: always`.

### Variable expansion

The `dir` field supports these variables:

| Variable | Expands to | Example |
|----------|------------|---------|
| `${PROJECT}` | Git repo name (from the `origin` URL, else the repo root's directory name). Outside a repo, the name of the directory holding `.rr.yaml`, or the current directory's name when there's no `.rr.yaml` | `myapp` |
| `${USER}` | Local username | `riley` |
| `${HOME}` | Remote user's home directory (sent as `~` for the remote shell to expand) | `/home/riley` |

```yaml
# If your local project is /Users/riley/code/myapp
dir: ~/projects/${PROJECT}
# Expands to: ~/projects/myapp
```

`${PROJECT}` is the same from every directory of a project. With `--config`, it names the project that file belongs to, not the directory you're in.

**Git worktrees:** in a linked worktree, `${PROJECT}` expands to
`<repo>@<worktree-name>` (e.g. `myapp@myapp-featurex`), so each worktree
syncs to its own remote directory instead of clobbering the main checkout's
mirror. The main checkout keeps its plain name. Expect a cold first sync per
worktree, and remember `preserve`d directories (like `.venv`) start empty in
the new remote dir. Disable per project with `sync.worktree_isolation: false`.

Remote copies are cleaned up for you, see [Remote cleanup](#remote-cleanup).

## Project config (.rr.yaml)

The project config lives in your project root and contains settings that can be shared with your team.

### Location

`rr` searches for project configuration in this order:

1. Explicit path via `--config` flag
2. `.rr.yaml` in the current directory
3. `.rr.yaml` in parent directories, stopping at the git top level (the directory holding `.git`, which is a file in a linked worktree or submodule) or, outside git, at your home directory

The search never leaves the checkout you're in. A worktree created inside the main checkout (say under `.claude/worktrees/`) without its own `.rr.yaml` doesn't pick up the main checkout's: that would make the main checkout the project root, so a local host would run its code and a remote host would sync it. rr fails with `CONFIG_NOT_FOUND` instead, naming the `.rr.yaml` it skipped and how to copy it in. Commit `.rr.yaml` so every branch and worktree has it. Commands that only read hosts (`rr monitor`, `rr status`, `rr host list`, `rr unlock`) don't fail; they use your global hosts.

That refusal only applies when the `.rr.yaml` above sits inside an enclosing git checkout. One in a plain directory that holds your repos, like `~/code/.rr.yaml` over the repo `~/code/foo`, isn't any checkout's config: rr skips it, and a repo without its own `.rr.yaml` uses your global hosts.

### Complete project config example

```yaml
version: 1

# Reference hosts from global config
# If omitted, all global hosts are available for load balancing
hosts:
  - mini
  - server

# Or use a single host
# host: mini

sync:
  respect_gitignore: true
  exclude:
    - .git # bare pattern: .git is a file in linked worktrees
    - .venv
    - __pycache__/
    - "*.pyc"
    - node_modules
    - .mypy_cache/
    - .pytest_cache/
    - .DS_Store
  preserve:
    - .venv/
    - node_modules/
    - data/
  flags:
    - --compress
  invalidations:
    - lockfile: package-lock.json
      dirs: [node_modules/]

lock:
  enabled: true
  timeout: 5m
  wait_timeout: 5m
  stale: 90s
  dir: /tmp/rr-locks

tasks:
  test:
    description: Run all tests
    run: make test

  deploy:
    description: Build and deploy to staging
    hosts:
      - server
    steps:
      - name: Build
        run: make build
      - name: Deploy
        run: ./scripts/deploy.sh
        on_fail: stop

monitor:
  interval: 2s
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
  exclude: []
```

### Project config fields

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `version` | int | `1` | Config schema version. Currently must be `1`. |
| `host` | string | - | Single host reference (from global config). |
| `hosts` | list | all global hosts | List of host references for load balancing. |
| `local_fallback` | string | global setting | Overrides `defaults.local_fallback`: `never`, `on-unreachable`, or `always`. |
| `rewrite_paths` | bool | global setting | Overrides `defaults.rewrite_paths`. |
| `defaults` | object | - | Project defaults applied to every task (see below). |
| `require` | list | `[]` | Tools that must exist on remote hosts. |
| `sync` | object | see below | File synchronization settings. |
| `lock` | object | see below | Distributed lock settings. |
| `tasks` | map | `{}` | Named command sequences. |
| `monitor` | object | see below | Resource monitoring dashboard settings. |

**Note:** Use either `host` (singular) or `hosts` (plural), not both. If neither is specified, all hosts from your global config are available for load balancing.

### Project defaults

Settings under `defaults` save repeating the same lines in every task:

```yaml
defaults:
  hosts: [big-box, mini]
  setup:
    - source ~/rr-env.sh
  env:
    CI: "1"
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `defaults.setup` | list | `[]` | Commands prepended (with `&&`) before every command, after host `setup_commands`. Applies to tasks and parallel subtasks, locally and on remote hosts, and to ad-hoc `rr run` / `rr exec` on any host, a [local host](#local-host) included. An `rr run` on this machine without a local host skips it. |
| `defaults.hosts` | list | `[]` | The `hosts:` list for every task that has none of its own. See [Host-restricted tasks](#host-restricted-tasks). |
| `defaults.env` | map | `{}` | Environment variables for all tasks, including parallel subtasks. Overrides host env; overridden by task env. See [How commands are built](#how-commands-are-built). |

### How commands are built

Every task command, single or parallel, local or remote, runs as one shell command chained with `&&`, with [`RR_SLOT` and `RR_SLOTS`](#give-each-run-its-own-ports-databases-and-files) exported in front of it:

1. `cd` into the project directory (remote runs only).
2. Each setup command: host `setup_commands`, then `defaults.setup`.
3. One `export KEY="value"` per env key, in sorted key order. Host `env`, then `defaults.env`, then the task's `env`; a later layer replaces an earlier key.
4. The task command.

If any step fails, nothing after it runs and the task exits non-zero. `||`, `;`, and `&` inside a setup command or the task command only affect that command. `rr run` groups its command and setup commands the same way, so a failed `--cwd`, setup command, or cd stops the whole command. Env is exported after setup, so setup commands can't read env values, but a value can use variables that setup exported and keys that sort before it.

Env values are double-quoted, so the shell expands some things and leaves the rest alone:

| In a value | Result |
|------------|--------|
| `$VAR`, `${VAR}`, `${VAR:-default}`, `$(cmd)`, `$((1+1))` | Expanded by the shell that runs the task |
| `\$` | A literal `$`: `pa\$\$word` becomes `pa$$word` |
| `~` | Literal. Use `$HOME` instead: `PATH: "$HOME/.local/bin:$PATH"` |
| Double quotes, backticks, single quotes, spaces, `;`, `\|`, `&`, globs, newlines, other backslashes (outside `$(...)`) | Literal |
| Anything inside `$(...)` | Runs exactly as written, as its own command: quotes are real quotes and backslashes pass through, so `$(echo "$PATH" \| tr ':' '\n')` behaves as typed |

One edge case follows from the quoting: a literal backslash can't sit directly before an expanded variable, because `\$` always means a literal `$`.

Names must be valid shell variable names: letters, digits, and underscores, not starting with a digit. A value with an unclosed `${` or `$(`, or an unclosed quote inside `$(...)`, is rejected when the config loads, with an error naming the key. Task commands run in the remote user's login shell, which must be POSIX-compatible; fish is not supported. They don't use the host's `shell`, and `rr` doesn't source `~/.bashrc` or `~/.zshrc` for them, so put what they need on `PATH` in `setup_commands` or `env`. On this machine, parallel subtasks and a local host's tasks run under `sh`, other tasks under `$SHELL`.

## Host resolution order

When you run a command, `rr` determines which host(s) to use in this order:

1. `--host` flag (explicit CLI argument)
2. `.rr.yaml` `hosts:` field (project's preferred hosts for load balancing)
3. `.rr.yaml` `host:` field (project's single preferred host)
4. All hosts from global config, alphabetically (default for load balancing)

Exception (local mode): if `.rr.yaml` sets `local_fallback` to `on-unreachable` or `always` and names no `host`/`hosts`, or `local_fallback` is on and no hosts are configured at all, commands run locally without trying any remote host (on the [local host](#local-host) when the global config has one). `--host` or `--tag` overrides local mode. Local-mode runs report `details.reason: "local_mode"` on their connect event (and `details.local_reason` on the result), and `--local` runs report `local_flag`; neither needs any hosts configured.

**Important:** The order of hosts in your `hosts:` list determines priority. The first host is tried first. If it's busy or unreachable, `rr` moves to the next host in the list. A free [slot](#running-several-things-on-one-host) on a host that someone uses comes second to a host nobody uses. This gives you explicit control over which machines are preferred.

```yaml
# .rr.yaml
hosts:
  - gpu-box      # Tried first (highest priority)
  - mini-server  # Tried second
  - backup-host  # Tried last (lowest priority)
```

## Working directory

`rr run` and `rr exec` preserve the subdirectory you invoked them from, so relative paths keep the meaning they have locally:

```bash
cd backend
rr run "pytest tests/test_api.py"   # runs in <remote dir>/backend
```

The offset is reported as `remote_cwd` in the result envelope. It applies to local execution too, so a command means the same thing whether or not a remote host answered. If the directory wasn't synced (it matches a `sync.exclude` pattern, for instance), the command falls back to the project root rather than failing.

`rr run --repeat` uses the same directory, `--cwd` included. Its result covers several runs and has no `remote_cwd`; an offset rr worked out itself is on the `exec` phase event instead.

`--cwd` overrides the offset:

```bash
rr run --cwd backend "pytest tests/"   # explicit, ignores where you are
```

**Named tasks do not get an offset.** `rr test` means the same thing from every directory, since task commands are project-scoped and often embed their own `cd` (see [Tasks](#tasks)).

This changed in the release noted in the CHANGELOG: ad-hoc commands used to run at the project root no matter where you were. If you relied on that, `--cwd .` restores it.

When a relative path fails because it resolved differently than you expected, `rr` says so in the result `hint`, naming the directory it ran in and the fix. The hint needs the failing path to appear in stderr, so tools that report a missing file without naming it (`make` says only "no makefile found") fail without one.

## Exit codes and pipes

`rr` reports the exit code the remote command returned, unchanged. If your command pipes its output, the shell reports only the **last** stage's status, so a failing test runner can still exit 0:

```bash
rr run "pytest tests/ | tail -20"    # exit code comes from tail, not pytest
```

`rr` won't rewrite your command's semantics, since `cmd | grep -q pattern` tolerates upstream failure on purpose. Two things help:

- When a piped run collects zero tests, or tests failed but the exit code is 0, `rr` warns and sets `details.piped_exit_code`. With failed tests the result's `status` is `failed` and lists them, but `rr` still exits 0. A command that handles the failure itself (`|| true`) or only pipes text (`cat report.txt | tail`) isn't flagged, and neither is a task with `depends:`, whose output `rr` doesn't parse.
- To propagate the failure from `rr run` and `rr exec`, enable `pipefail` through the host's `shell` field:

  ```yaml
  hosts:
    mini:
      shell: "bash -o pipefail -c"
  ```

  Note `bash`, not `sh`: `dash` (Debian/Ubuntu's `/bin/sh`) doesn't support `pipefail`.

  Tasks don't use `shell`. Start the task's command with `set -o pipefail;` instead, which works when the host's login shell is bash or zsh. With `--local`, a parallel or `--repeat` run uses `sh`, so where that's `dash` write `bash -o pipefail -c '...'` as the task's command.

The same trap applies one level up, where no host config can reach it. Piping `rr` itself discards `rr`'s exit code:

```bash
rr test | tail -8          # exit code comes from tail; a failed suite reports 0
set -o pipefail            # in your shell or script, before the pipe
rr test | tail -8          # exit code comes from rr
```

Use `--tail N` instead of an external pager when you only want the end of the output; it prints after the result envelope and keeps the exit code intact:

```bash
rr test --tail 20
```

## When rr is killed or the connection drops

A command on a remote host stops with the `rr` that started it. If `rr` is killed (`kill -9`, a crash, a second Ctrl+C) or the connection drops while the command runs, the host sends the command and everything running under it SIGTERM, then SIGKILL 3 seconds later. A first Ctrl+C is different: `rr` interrupts the command and leaves it to finish its cleanup.

Either way the host stays locked until the command is gone, so the next run doesn't start beside it. If another run is waiting, a cleanup gets about 90 seconds after the Ctrl+C. Then the waiting run stops it and takes the host.

- **A silent network drop takes longer.** If the network goes away without closing the connection (a laptop goes to sleep, a VPN drops), the host can't tell until its SSH server notices, which can take from minutes to hours. `ClientAliveInterval` in the host's `sshd_config` shortens that. A run that wants the host doesn't wait that long: after `lock.stale` it stops the command and takes over (see [How locking works](#how-locking-works)).
- **Background processes of a finished command are left alone**, as in `rr run "server >server.log 2>&1 </dev/null &"`. While the command runs, everything still under its shell is stopped, `setsid` or not; only a process that has left the shell's process tree (`setsid -f`, a double fork) is spared. After a `--tty` command the host can't tell them from the command itself, so if `rr` is killed before its run ends, the next run stops them.
- **To keep a command running without `rr`**, start it in `tmux`, or with `nohup <command> >out.log 2>&1 </dev/null &`. Without the redirects the job holds the run's output open, and the run doesn't finish.
- **It's best effort.** It takes `ps` and `awk` on the host to find background jobs that have a process group of their own, and one SSH session next to the command's. If the host has no session to spare (`MaxSessions`), the command runs without this; `RR_DEBUG=1` says when. Tools installed by `rr provision` finish installing either way.

## Sync

Controls file synchronization behavior using rsync.

```yaml
sync:
  exclude:
    - .git
    - node_modules
    - "*.pyc"
  preserve:
    - node_modules/
    - .venv/
  flags:
    - --compress
```

### Sync fields

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `exclude` | list | see below | Patterns for files not sent to remote. |
| `preserve` | list | see below | Patterns for files not deleted on remote. |
| `respect_gitignore` | bool | `true` | Apply the `.gitignore` in the project root (the directory holding `.rr.yaml`) as extra exclude rules. As in git, a pattern with a slash before its end (`docs/build/`) matches only from the root, and one without (`build/`) matches at any depth. Nested `.gitignore` files are not read. Explicit `exclude`/`preserve` patterns take precedence. |
| `flags` | list | `[]` | Extra flags passed to rsync when syncing. Pulls don't use them, since a `--delete` here would delete local files. |
| `invalidations` | list | see below | Lockfiles that, when changed, delete remote install directories so they get reinstalled. |
| `worktree_isolation` | bool | `true` | Give each linked git worktree its own remote directory (`${PROJECT}` becomes `repo@worktree`). When it's off, or `dir` has no `${PROJECT}`, checkouts replace each other's files there. A sync that follows one from another checkout compares every file's checksum, because two checkouts can have different files of the same size and time. That takes longer than a normal sync. |
| `prune_worktrees` | bool | `true` | After a sync, remove the remote directories nothing needs any more. See [Remote cleanup](#remote-cleanup). |

`rr sync`, `rr pull` and the sync of a run give up when the host doesn't answer for about a minute. For that `rr` passes `ConnectTimeout`, `ServerAliveInterval` and `ServerAliveCountMax` to rsync's `ssh`, and they win over the ones in your `~/.ssh/config`.

### Default excludes

If you don't specify `exclude`, these patterns are used:

```yaml
exclude:
  - .git # bare patterns for .git/.venv/node_modules: in linked
  - .venv # worktrees .git is a file, and node_modules may be a
  - __pycache__/ # symlink - dir-only patterns miss those (rsync exit 23)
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
```

**Your `exclude` list replaces the defaults** - it isn't merged. If you
maintain your own list, prefer the bare `.git` / `.venv` / `node_modules`
patterns so linked worktrees sync cleanly. Note a bare pattern also matches
files with that name at any depth (e.g. a vendored fixture named `.git`).

### Default preserves

If you don't specify `preserve`, these patterns are used:

```yaml
preserve:
  - .venv/
  - node_modules/
  - data/
  - .cache/
```

**Note:** Preserved files are not deleted on the remote even if they don't exist locally. This is useful for dependencies that should be installed once on the remote.

### Lockfile invalidations

Preserved install directories go stale when a lockfile changes locally: rsync syncs the new lockfile, but the old `node_modules/` stays put and the package manager may not notice. Before each sync, `rr` compares each local lockfile's mtime with the remote directory's mtime and deletes the remote directory when the lockfile is newer. A remote directory that doesn't exist is left alone, since there's nothing to invalidate. This runs inside every sync, including `rr sync` and parallel runs. Your next install command then starts clean. `rr` only deletes; it doesn't run the install for you, so pair this with a task `setup` or an install task.

If you don't specify `invalidations`, these are used:

```yaml
invalidations:
  - lockfile: bun.lock
    dirs: [node_modules/]
  - lockfile: package-lock.json
    dirs: [node_modules/]
  - lockfile: yarn.lock
    dirs: [node_modules/]
  - lockfile: pnpm-lock.yaml
    dirs: [node_modules/]
  - lockfile: poetry.lock
    dirs: [.venv/]
  - lockfile: Pipfile.lock
    dirs: [.venv/]
```

`lockfile` is relative to the project root, and `dirs` are relative to the remote project directory. Each has to be a directory inside the project: `""`, `.` and `../other` are config errors, because rr would delete the whole project or something next to it. A dir that doesn't exist on the remote is skipped. If it exists but rr can't read its age (both GNU and BSD `stat` fail, or the command can't run), the sync fails and nothing is deleted. Like `exclude`, your list replaces the defaults. Set `invalidations: []` to turn the behavior off.

### Pattern syntax

Patterns use rsync filter syntax:

- `*.pyc` - Match files ending in `.pyc`
- `node_modules/` - Match directory named `node_modules`
- `/build/` - Match `build/` at the root only
- `**/*.log` - Match `.log` files in any subdirectory

### Remote cleanup

Every checkout and worktree you sync leaves a copy on the host, with its own `node_modules` or `.venv`. After each sync, rr looks at the directories beside the project's own on that host and removes the ones nothing needs any more:

| Reason | What goes |
|--------|-----------|
| `worktree_gone` | A `<repo>@<worktree>` directory of this project whose git worktree no longer exists, in this clone or another one |
| `source_gone` | A directory synced from this machine more than an hour ago whose local directory no longer exists. If other checkouts or machines sync there too, it also has to be idle |
| `idle` | A directory synced from this machine and not used for 14 days, by a sync or by `rr exec`. The next run there does a full sync |

The last two rules cover every project on this machine that syncs into the same parent directory, so `~/rr/${PROJECT}` keeps all of `~/rr` tidy. rr goes by the `.rr-source` marker each sync writes. It never removes the current project's directory, one synced from another machine, a copy without a marker (unless it's a `<repo>@<worktree>` of this project), or your home directory. A source under `/Volumes`, `/mnt` or `/media` whose disk isn't attached doesn't count as gone. Anywhere else, an empty folder above the missing source could be a detached disk too, so a `source_gone` directory stays until it's idle.

A removed directory moves to `.rr-trash-<uid>` beside the others and is deleted in the background, so a sync doesn't wait for it.

Change the idle limit in `~/.rr/config.yaml`, or set it to `0` to keep idle directories:

```yaml
defaults:
  prune_idle_days: 30
```

A sync cleans up only while it holds the host's lock, so not with `lock.enabled: false`. On a host with [`slots`](#running-several-things-on-one-host) it leaves the directories that other runs are using.

`prune_worktrees: false` in `.rr.yaml` turns cleanup off after this project's syncs and keeps other projects' syncs away from its directories.

Files that exist only in a removed directory are lost, including `preserve`d ones.

rr tells machines apart by the hardware UUID on macOS and `/etc/machine-id` on Linux. Most slim container images have no `/etc/machine-id`, and their hostname usually changes when the container is recreated. There, rr keeps a random ID in the clone (`.git/rr-clone-id`, shared by its worktrees) and goes by that for `worktree_gone`. It never removes `source_gone` or `idle` directories from such a container. Keep the clone on a persistent volume. Don't build `.git/rr-clone-id` into an image or copy it to another clone: clones with the same ID prune each other's directories.

Without either ID, `worktree_gone` goes by the hostname. That covers directories last synced by an rr version without clone IDs, from an earlier clone of the project, or from a clone where rr can't read or write that file. If the hostname has changed since, rr leaves them, so remove them by hand.

`rr prune` does the same on every host of the project. Use it for hosts you haven't synced to in a while, and once after upgrading from rr 0.30 or older. Syncs still remove this project's deleted worktrees from before the upgrade, but they leave other old directories alone, because those markers don't say whether the project allows cleanup.

```bash
rr prune --dry-run       # list what would be removed, and why
rr prune                 # every project host
rr prune --host m4-mini  # one host
```

It takes each host for itself while it works, whatever its `slots`. A host that's running something is left alone and reported as `busy`, and the command exits 1.

## Lock

The lock decides who may use a host: one run at a time, or as many as the host has [`slots`](#running-several-things-on-one-host).

```yaml
lock:
  enabled: true
  timeout: 5m
  stale: 90s
  dir: /tmp/rr-locks
```

### Lock fields

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `true` | Whether to use distributed locking. |
| `timeout` | duration | `5m` | How long to wait for a lock on a single host. |
| `wait_timeout` | duration | `5m` | How long to round-robin when all hosts are locked. |
| `stale` | duration | `90s` | When to consider a lock abandoned, measured from the holder's last heartbeat. At least `1m`, since the heartbeat comes every 30s. `0` means never. |
| `dir` | string | `/tmp/rr-locks` | Directory for lock files on remote. If the host can't write there, the run fails with `LOCK_FAILED`, or skips that host with a warning when it has others to try. |

### How locking works

1. Before running a command, `rr` atomically creates a `rr.lock/` directory inside the lock `dir` on the remote, with an `info.json` describing the holder. There is one lock per host and lock `dir`: projects share a lock only when they use the same host and the same `lock.dir`.
2. While it holds the lock, `rr` touches `info.json` every 30s as a heartbeat
3. If another instance holds the lock, `rr` waits up to `timeout`, retrying every 2 seconds. It reports the holder once when the wait starts (a `lock` `waiting` event, or the spinner text with `--pretty`). Ctrl+C or SIGTERM stops the wait: nothing runs, and `rr` exits 130 with `INTERRUPTED`
4. If the holder's heartbeat is older than `stale`, by the host's clock, the lock is considered abandoned and taken over with a warning. If the holder's command still runs on the host, it's stopped first (SIGTERM, then SIGKILL after 3 seconds)
5. If the holder is an `rr` process on this machine that is no longer running, the lock is taken without waiting for `stale`, as soon as nothing it started runs on the host any more. On a [local host](#local-host), the lock also records the job's process group, and it stays held (and never goes stale) while that job is still running
6. On a host with `slots`, each run has its own place in the lock, with its own heartbeat. When one of them dies or goes stale, only that run is taken over, and the others keep going
7. The lock is released when the command finishes, or, with `pull:` or `--pull`, once the files have been pulled. `rr pull` on its own doesn't take the lock
8. A parallel or sharded run holds a host only while it has something to run there, and lets waiting runs in after each subtask. See [Sharing hosts between runs](#sharing-hosts-between-runs)

Waiting runs queue: when the lock frees, the run that has waited longest gets it, and a run that just arrived goes to the back. With several hosts, a run queues on each busy one and leaves the others once it gets one. A killed run loses its place at once for other runs on its machine, and after 20 seconds for the rest. rr 0.30 and older don't queue, so they can still get in early on a host you share with them.

`rr ps` shows who holds each host and which runs are waiting for it, in order. It only reads, so it's safe to run at any time. `rr unlock [host]` (or `rr unlock --all`) force-releases a stuck lock, for every run that has the host. `--slot N` releases only the run in that slot.

### When a run loses its lock

A laptop that sleeps for longer than `stale` stops sending heartbeats, so another run can take its host. When the laptop wakes up, its `rr` finds out and can't start anything on that host any more:

- It emits a `lock` `warn` event, and the result has `lock_lost: true`. A parallel run lists the subtasks this happened to in `lock_lost_tasks`, including ones that passed.
- If the command failed, `details.error` is `LOCK_HELD`, because the other run most likely stopped it. Run it again.
- In a parallel run, the host starts nothing more until the run has the lock again, for which it waits in line like any other. Meanwhile the remaining hosts can take its subtasks. The ones that were running there keep their result: they can still pass, and if one fails, its error is `LOCK_HELD`.

`rr unlock` on a host that's in use has the same effect, except that it doesn't stop the command that's running there.

This works for commands on SSH hosts, and needs a `ps` there that prints elapsed time (`etime`). Without one, the next run waits for a command it knows about but never stops it, and after `stale` it starts anyway. Runs of rr 0.31.3 and older don't take part, so update rr on every machine that shares a host.

### Sharing hosts between runs

A parallel or sharded run doesn't keep a host for its whole length:

- After each subtask, rr checks whether a run from another directory is waiting for that host. If so, that run goes first, and this one gets in line behind it for its next subtask. A short test run waits for the subtask that's in progress, not for the rest of a long suite.
- While it waits, the run's other hosts carry on with its remaining subtasks. rr syncs the host again only if another run replaced the project's files there in the meantime.
- A host with nothing left to run is released right away, even if other hosts are still busy.
- On a host with [`slots`](#running-several-things-on-one-host), a waiting run often just takes a free one. If there's none, this run gives one back after a subtask, and lets go of the whole host only for a run that needs it empty.

When a run lets go of a host for others, it emits a `lock` `yielded` event. Its `holders` are the runs that have the host by then, and the one that goes next if it hasn't started yet. That one comes last and has no `held_slots`. `--pretty` prints a line instead. A run that gives back one of its slots and keeps another emits nothing, because it goes on there. Two runs from the same directory share one remote directory, so the second one waits until the first is done with the host, even if the host has free slots.

A single command holds its host, or its slot, until it ends. If a suite takes minutes and blocks others, split it with [`shards`](#sharded-task).

### Load balancing with multiple hosts

When multiple hosts are configured, `rr` distributes work automatically:

1. Tries each host with a non-blocking lock check, and takes the first one that nobody uses
2. If there's none, takes the first host with a free [slot](#running-several-things-on-one-host). An exclusive run skips this step
3. Locks held by dead processes on this machine are reclaimed automatically
4. If no host can take the run, what happens depends on `local_fallback`:
   - `always`: runs locally right away with a loud warning (and `details.fallback` in structured output). If any lock holder is on this same machine (likely your own other run), it first waits up to `wait_timeout` for a host to free up.
   - `never` / `on-unreachable`: waits up to `wait_timeout`, cycling through the hosts, then fails with the lock holders listed. The wait emits a `connect` `waiting` event naming the holders, and Ctrl+C stops it with `INTERRUPTED` (exit 130) without falling back
   - If this machine's [local host](#local-host) is locked, whether or not it's one of the hosts tried, `rr` waits and fails as with `never`, whatever `local_fallback` says
   - A [host-restricted task](#host-restricted-tasks) whose `hosts:` list leaves out this machine also waits and fails as with `never`

```yaml
lock:
  enabled: true
  timeout: 5m        # Per-host lock wait time
  wait_timeout: 10m  # Total time to round-robin when all hosts locked
  stale: 90s
```

Disable locking if you're the only user of a remote host:

```yaml
lock:
  enabled: false
```

Syncs don't [clean up the host](#remote-cleanup) then, because rr can't tell whether another run is using a directory. Run `rr prune` when nothing else uses the host. A host's `slots` have no effect either, since the lock is what hands them out.

## Running several things on one host

A host takes one run at a time by default. With `slots`, it takes several:

```yaml
# ~/.rr/config.yaml
hosts:
  runner:
    ssh: [runner.example.com]
    dir: ~/rr/${PROJECT}
    slots: 4        # Up to 4 runs or subtasks at once. Default 1
```

The usual reason is several coding agents, each in its own git worktree, that wait in line on a machine with cores and memory to spare. Each worktree already syncs to its own directory on the host, so with `slots` their runs can go at the same time. Subtasks and shards of one run use free slots too.

Before you set `slots`, update rr on every machine that uses the host. An older rr doesn't know about slots:

- It needs the host empty, so it waits for every run that shares it, and no new run passes it while it waits.
- If every run on a shared host has stopped sending heartbeats (each laptop is asleep, say), an older rr takes the host without stopping the commands they left running. Its own command then runs next to them.

`slots` only gives out places on a host. Runs that share one still share its CPU, memory, ports and databases.

To turn it on for a project that has always had its hosts to itself:

1. Check that two runs of it can overlap. Give each its own [ports, databases and files](#give-each-run-its-own-ports-databases-and-files), and [each shard its own output paths](#parallel-and-sharded-tasks).
2. Move installs out of `defaults.setup` and a host's `setup_commands`, into the [`setup`](#setup-phase-once-per-host) of each task. Those two run before every command, so two shards would install into the same directory at once. A task's `setup` runs once per host.
3. Mark what can't share a host [`exclusive`](#take-the-whole-host).
4. [Choose a number](#choose-the-number-of-slots) and set `slots` to it on every machine that uses the host.
5. Start two runs at once from two git worktrees, and compare their times and failures with a run alone.

### When slots help

rr takes an idle host first, so runs share one only when every host they can use is busy. The choice is between sharing a host and waiting for it.

They help when one run leaves most of the machine idle: a suite that waits for a browser, a database or the network, one that uses a few cores, or the short filtered runs that agents start while they work. In our tests, two browser suites at once each took 7% longer than alone, and a short run beside a long one didn't have to wait minutes for it to end.

They help little when one run already uses every core, as Vitest, `go test` and `pytest -n auto` do. Two of those at once each took 45 to 90% longer. Both are done a bit sooner than one after the other, but the first one is done much later, and tests with tight timeouts can start to fail. [Divide the cores](#divide-the-cores) between them, or mark such a suite [`exclusive`](#take-the-whole-host) with `exclusive_with_args: false`, so that only the short runs share.

### Choose the number of slots

Run the suite once with nothing else on the host, and read `details.load` in the result. `cpu_avg_pct`, `cpu_peak_pct` and `mem_peak_pct` are percentages of the whole machine. (A run of less than about 10 seconds has no `load`.) Memory is the harder limit: a host that runs out of it kills processes or stops answering. Leave some of both free for the peaks.

Two things don't show in `mem_peak_pct`. A container or a systemd slice can have a memory limit of its own below what the machine has. At systemd's `MemoryHigh` nothing is killed, and everything in the slice slows down until it seems to hang. On Linux, `systemctl show user-$(id -u).slice -p MemoryHigh -p MemoryMax` shows the limits of your login. And where `/tmp` is a tmpfs, the files in it take memory too.

Suites that each fit can still be too much together. Two copies of a suite that peaks at 60% of the memory bring a host to a standstill, and every other run on it too. So measure each heavy suite before you let it share, and make the ones that take more than half of the memory [exclusive](#take-the-whole-host).

Start with `slots: 2`, watch `rr monitor` while two runs overlap, and raise it if there's room.

Use the same number on every machine that shares the host. Runs with different numbers [wait for each other](#who-waits-for-whom).

`slots` also raises the limit on SSH logins. rr logs in to a host 20 times a minute from one machine before it [spreads logins out](troubleshooting.md#waiting-3s-before-logging-in-to-x). With `slots` it's 20 for each slot, up to 100.

### Give each run its own ports, databases and files

rr sets two variables for every command it runs, before any setup command:

| Variable | Value |
|----------|-------|
| `RR_SLOT` | The slot this run or subtask has, from 0. Nothing else on the host has the same one at the same time, in any project |
| `RR_SLOTS` | How many slots the host has: its `slots`, or 1 when the run has the host to itself |

They're there on every host, with or without `slots`, so a task can rely on them. They win over an `env:` entry of the same name.

**For ports, let the system pick one if you can.** A server that listens on port 0 gets a free port, and testcontainers and most test frameworks do that by themselves. It works for any number of runs, also next to processes that rr knows nothing about. Use `RR_SLOT` where something has to know the name or number before the process starts: a port in a config file, a database that stays between runs, a cache directory.


```yaml
tasks:
  # A port that has to be known up front: 5400 in slot 0, 5401 in slot 1
  test-web:
    run: npx vitest run {args}
    env:
      PORT: "$((5400 + RR_SLOT))"

  # A database: app_test_0, app_test_1
  test-api:
    run: createdb "app_test_$RR_SLOT" 2>/dev/null; uv run pytest {args}
    env:
      DATABASE_URL: "postgres://localhost/app_test_$RR_SLOT"

  # A temp directory
  test-cli:
    run: mkdir -p "/tmp/app-$RR_SLOT" && TMPDIR="/tmp/app-$RR_SLOT" go test ./cmd/... {args}
```

- **Create what belongs to one slot in `run`, not in `setup`.** `setup` runs once per host and run, not once per slot, so keep it to what all slots share, such as installing dependencies. It can run while other runs are testing. If it has to prepare every slot, `RR_SLOTS` says how many there are. In a parallel run that's always the host's `slots`, even when the first subtask there is exclusive.
- **A fixed port can make a test pass that should fail.** When the second server can't get the port, its tests talk to the first one, which runs another checkout's code. Make the server fail the run when its port is taken. In Playwright that's `reuseExistingServer: false`.
- **Look for what tools share behind your back.** `npx` and `bunx` can unpack a package into a directory that every run of the user shares, and some dev servers open a second port for debugging. Install such a tool as a dependency, and mark the task `exclusive` if it still clashes.
- **A slot keeps what its last run left.** The next run in slot 1 finds the same database and temp directory, so clean up at the start of a run.
- **Tasks in a `parallel` group under `depends` share one slot**, because the whole chain is one run. Give each one an offset, such as `$((5400 + RR_SLOT * 10))` and `$((5401 + RR_SLOT * 10))`.
- **Without a lock the numbers mean nothing.** With `lock.enabled: false`, or for a local run without a [local host](#local-host), they're always 0 and 1.

### Divide the cores

`RR_SLOTS` lets a runner that would use every core take its share:

```yaml
tasks:
  test:
    run: pytest -n $(( $(nproc) / RR_SLOTS )) {args}
```

On macOS, `sysctl -n hw.ncpu` takes the place of `nproc`. Vitest and Jest have `--maxWorkers` for this, and Go has `-p`.

It goes by how many slots there are, not how many are in use, so a run that's alone on a host with 4 slots still gets a quarter of the cores. In an [exclusive](#take-the-whole-host) run `RR_SLOTS` is 1, and the same command uses all of them.

### Take the whole host

Mark a task that can't share, such as a benchmark or a suite with a fixed port:

```yaml
tasks:
  bench:
    run: go test -bench=. ./...
    exclusive: true
```

`--exclusive` does it for one run, and `--exclusive=false` overrides the config:

```bash
rr run --exclusive "go test -bench=. ./..."
rr bench --exclusive=false
```

**A suite that's too heavy to share, and light enough in parts.** `exclusive_with_args: false` keeps the whole suite alone and lets a run with arguments share, since arguments usually pick a few tests:

```yaml
tasks:
  test-api:
    run: pytest {args:-tests} -n $(( $(nproc) / RR_SLOTS ))
    exclusive: true
    exclusive_with_args: false
```

| Command | On a host with `slots: 2` |
|---------|------|
| `rr test-api` | has the host alone, with every core |
| `rr test-api tests/test_users.py` | takes one slot, with half of them |

- rr can't tell a path from an option, so `rr test-api -- -x` shares too, although it runs everything. So does an empty argument. Add `--exclusive` for those.
- Arguments that don't pick tests don't count on a task with [`shard_with_args: true`](#sharded-task), unless you add `--shards 1`.
- A run with `depends` ignores its arguments, so it stays exclusive.
- In a parallel task with `forward_args`, it goes by what reaches each subtask. The stricter of a subtask's own setting and its group's counts.

Mark the suites that need most of the memory this way. A short run waits for an exclusive suite like any other, so leave a long suite that doesn't need the whole host without `exclusive`.

About every exclusive run:

- It waits until the host is empty, and keeps others off it until it ends.
- New runs don't pass it while it waits, so some slots stay idle until the host is empty. With several hosts, that goes for only one of them. Runs can still join the others.
- On a parallel or sharded task, `exclusive` goes for each subtask. They then run one at a time on each host.
- One exclusive task in a `depends` chain makes the whole run exclusive, unless `--skip-deps` or `--from` leaves that task out.
- On a host with one slot it changes nothing.

`rr tasks` and a task's `--help` say when it's exclusive. So does `--dry-run`, which parallel and sharded tasks have.

### Who waits for whom

A free slot isn't always enough. These runs take turns, however many slots are free:

| Runs | Why |
|------|-----|
| Two runs that use the same directory on the host, or one inside the other's. Upper and lower case count as the same | A sync would change files while the other run is testing them |
| Runs from machines with different `slots` for the host, `slots: 1` included | The first run on an empty host sets the number, and the others wait until it's empty again |
| A run of an rr without slots, and any other run | It needs the host to itself |
| An exclusive run, and any other run | The same |
| Runs that log in to the host as different users | They can't write to each other's lock |

Runs use the same directory when:

- they come from the same checkout. `rr exec` and `rr sync` count too, since they work in that directory
- they come from worktrees of a project with `sync.worktree_isolation: false`
- two clones of a repo, or two machines, sync to the same `dir`
- the host's `dir` has no `${PROJECT}`, so every project lands in one place

To let them overlap, give each its own directory: leave `worktree_isolation` on and use `${PROJECT}` in `dir`. On a [local host](#local-host) every checkout is its own directory already, also when one is inside the other, like a worktree in `.claude/worktrees`.

Runs go in the order they arrived, except that a run that waits for its directory can be passed by runs from other directories. With several hosts, rr prefers one that nobody uses over a free slot on a busy one. `--tag` is the exception: rr takes the first host with that tag that it can connect to, and waits for it if it's busy, even when another one with the tag is free. The message for a waiting run says which of these it waits for, and who has the host. When another run is ahead in line, it names that run and says if it needs the host to itself. `rr ps --pretty` marks such a run with "needs an empty host".

Slots belong to the lock, so projects with different `lock.dir` values don't count each other's runs. Use the same `lock.dir` everywhere, or the default.

### Parallel and sharded tasks

The subtasks of a parallel, sharded or `--repeat` run spread over the hosts first, and then fill the free slots, at most 5 on one host. `max_parallel` limits them over all hosts together. Other runs that wait for a slot get one as soon as a subtask ends. `setup` runs while no subtask of the run is going on that host. So subtasks that each need a [`setup` of their own](#setup-phase-once-per-host) start one after another there.

**This changes existing tasks.** Shards on a host used to run one after another. With `slots` above 1 they overlap, in the same directory, without a change to the project. A tool that empties its output directory when it starts then deletes the files of another shard. Playwright does that twice: the blob reporter empties `blob-report`, and every run empties `test-results`. Give each shard its own:

```yaml
tasks:
  e2e:
    run: PLAYWRIGHT_BLOB_OUTPUT_DIR=blob-report/{shard} npx playwright test --reporter=blob --output=test-results/{shard} --shard={shard}/{shards} {args}
    shards: 8
    pull:
      - blob-report/{shard}/
```

A command with `{shard}` in it has to say the whole split itself, so this one spells out `--shard`. Use `RR_SLOT` in place of `{shard}` for files you don't need afterwards. If a suite can't be made to overlap, `exclusive: true` brings back one shard at a time per host.

**Pulled files.** rr won't run two subtasks at once on a host when their `pull:` paths could be the same files, since it could fetch a report that's half written. It warns when that held a subtask back. `{shard}` and `{shards}` work in a `pull:`, in `src` and `dest`, so each shard can have a path of its own. Put `{shard}` before the first wildcard, because rr only compares the paths up to there: `reports/{shard}/*.xml` lets shards overlap, and `reports/*-{shard}.xml` doesn't.

rr follows the symlinks that are in your project when the run starts. A path that goes through a link to an absolute path, has a wildcard that matches a link to somewhere else, or has `..` in it, counts as one that could be any file. rr doesn't look for links that exist only on the host, or for hard links. It also can't see a file that two subtasks write and neither pulls. Name it after the shard or the slot.

`--repeat` runs the same command many times in one directory, so its repeats overlap too. Add `--exclusive` if the command can't run beside itself. A task's `pull:` isn't fetched with `--repeat`. Repeats of a task that has one take turns on a host, so that they don't overwrite each other's files.

### See who has a host

`rr ps` lists every run on a host with its slots, how many a new run from your directory could take, and who waits. `rr monitor` shows the slots in use and each run's command. The result of a run has `slot` and `slots` in its details when the host has more than one.

```bash
rr ps --host runner
rr unlock runner --slot 2   # release one run
rr unlock runner            # release every run on the host
```

## Tasks

Named tasks let you define reusable command sequences.

### Simple task (single command)

```yaml
tasks:
  test:
    description: Run all tests
    run: pytest tests/ -v
```

Run with: `rr test`

### Passing extra arguments

Extra CLI args flow into single-command tasks. Use an `{args}` placeholder
to control where they land - essential for pipelines, where appended args
would bind to the last command instead of the one you mean:

```yaml
tasks:
  test:
    run: set -o pipefail; pytest {args:-tests/} -n 4 | tail -20
```

- `rr test -- tests/foo.py -k bond` runs `set -o pipefail; pytest 'tests/foo.py' '-k' 'bond' -n 4 | tail -20`
- `rr test` with no args uses the `{args:-default}` default, `tests/`. The default ends at the first `}`, so it can't contain one
- `set -o pipefail;` keeps pytest's exit code. Without it a failed run exits with `tail`'s 0 (see [Exit codes and pipes](#exit-codes-and-pipes))
- Args are shell-quoted before substitution
- Without a placeholder, args are appended (quoted) to simple commands;
  compound commands (pipes, `&&`, redirections, `$()`) reject extra args
  and tell you where to add `{args}`
- Write `{{args}}` for a literal `{args}` in the command
- Multi-step (`steps`) tasks don't accept extra args
- Put flag-style args after `--` (`rr test -- -k bond -x`). Without it, `rr` parses them as its own flags and fails with `CONFIG_INVALID` and a hint to use `--`. That includes `-v`, which is no longer an `rr` flag. `-q`, `-p`, and `-m` are still `rr` flags, so they need `--` too.

Parallel tasks reject extra args unless they set `forward_args: true` (see [Forwarding args to subtasks](#forwarding-args-to-subtasks)).

### Multi-step task

```yaml
tasks:
  deploy:
    description: Build and deploy
    steps:
      - name: Build
        run: make build
      - name: Deploy
        run: ./scripts/deploy.sh
        on_fail: stop
```

### Task fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `description` | string | no | Shown in `rr --help` and `rr tasks`. |
| `run` | string | if no steps/parallel/depends | Command to execute (simple tasks). |
| `steps` | list | if no run/parallel | Steps for multi-step tasks. |
| `parallel` | list | if no run/steps | Subtask names to run concurrently across hosts. |
| `setup` | string | no | Command to run before the task, once per host however many shards or subtasks run there. See [Setup phase](#setup-phase-once-per-host). |
| `depends` | list | no | Task dependencies to run before this task. |
| `hosts` | list | no | Restrict this task to specific hosts. Defaults to `defaults.hosts`. See [Host-restricted tasks](#host-restricted-tasks). |
| `env` | map | no | Environment variables for this task. See [How commands are built](#how-commands-are-built). |
| `require` | list | no | Tools that must exist for this task. |
| `pull` | list | no | Files to download from the remote after the task runs (see [Pulling files back](#pulling-files-back)). On a parallel task itself it has no effect and warns; set it on the subtasks. |
| `fail_fast` | bool | no | Stop all tasks on first failure (parallel/depends tasks). |
| `max_parallel` | int | no | Limit concurrent tasks, over all hosts together (parallel and sharded tasks, and a `run` or `steps` task with `--repeat`). |
| `exclusive` | bool | no | The task needs its host to itself. Only matters on hosts with `slots` above 1. See [Take the whole host](#take-the-whole-host). |
| `exclusive_with_args` | bool | no | `false` lets an exclusive task share its host when it's run with arguments. Default: `true`. Needs `exclusive: true`. |
| `shards` | int | no | Split a run of the whole task into this many commands over the hosts. See [Sharded task](#sharded-task). |
| `shard_with_args` | bool | no | Split runs with arguments too. Without it, arguments keep the run whole. Needs `shards`. |
| `timeout` | duration | no | How long the task may run, counted from when its command starts (waiting for a lock and syncing don't count). A `run`, `steps` or `depends` task that hits it is stopped along with everything running under it, background processes included, frees the host and exits 124, with the reason in `details.error`. Per subtask on parallel tasks and `--repeat`, total on `depends` tasks; a subtask's or dependency's own `timeout` applies too, so the shorter one wins. On a local host or under `--tty`, a process that moved to a session of its own can outlive it. With `--local` on a machine that has no local host configured, only the command's shell is killed. |
| `output` | string | no | Default output mode for parallel tasks: `progress` (default), `stream`, `verbose`, or `quiet`. CLI flags override it. Validated on every task; on a non-parallel task it has no effect and warns. |
| `forward_args` | bool | no | Parallel tasks only: forward extra CLI args to each subtask. |
| `replaces` | list | no | Local commands this task stands in for, used by `rr hook`. See [Commands a task replaces](#commands-a-task-replaces). |

**CLI flags for non-parallel tasks:** `--host`, `--tag`, `--exclude-host`, `--local`, `--probe-timeout`, `--repeat N` (run the task N times in parallel across hosts, for flake detection; with arguments, as in `rr test --repeat 20 src/cart.test.ts`, it repeats that filtered run), `--exclusive` ([take the whole host](#take-the-whole-host)), and `--tail N` (print the last N lines of the run log after the result). Tasks with `depends` also get `--skip-deps` and `--from`. A `--repeat` above 1 can't be combined with `--tail` or `--probe-timeout`, nor on `rr run` with `--pull` or `--pull-dest`, nor used on a task with `depends`: rr refuses the combination.

**`--tty`** gives the command a terminal, so a `sudo` password prompt, an `apt` confirmation, or a REPL works the way it does over `ssh -t`. It's on `rr run`, `rr exec`, and non-parallel tasks, and it's for a person at an interactive shell: rr refuses it when stdin or stdout isn't a terminal, so agents and scripts should leave it off. Each command (each step, for a `steps:` task) gets the terminal only while it runs. Connecting, sync, and the summary happen as usual, and Ctrl+C reaches the remote command. A PTY merges stdout and stderr, so a `--tty` run skips the failure hints that read stderr. The run log still records the output, so `rr logs`, `--tail`, and test summaries keep working. rr refuses `--tty` with `--repeat`, on a parallel task, on a task with `depends` (unless `--skip-deps`), on a [local host](#local-host), and on Windows (use WSL). `--local` with no local host configured runs the command in your terminal directly, with no run log.

### Parallel task

Run multiple subtasks simultaneously across your host pool:

```yaml
tasks:
  test-backend:
    run: cd backend && pytest
  test-frontend:
    run: cd frontend && npm test
  test-opendata:
    run: cd opendata && python -m pytest

  # Runs all three subtasks in parallel across hosts
  test:
    description: Run all test suites
    parallel: [test-backend, test-frontend, test-opendata]
    fail_fast: false    # Continue even if one fails
    max_parallel: 3     # Limit concurrency (optional)
    timeout: 10m        # Per-subtask timeout (optional)
```

Run with: `rr test`

**How subtasks are shared out:**

1. Every free host takes one subtask, runs it, and comes back for the next, so a fast host ends up running more of them. A host runs one subtask at a time, or several if it has [`slots`](#parallel-and-sharded-tasks).
2. A host takes subtasks pinned to it with `hosts:` first, since other hosts can do the rest.
3. After that, the longest goes first, so a slow subtask doesn't start last and hold up the run. rr knows the times from earlier runs. A subtask it hasn't timed yet counts as long. If hosts differ in speed, each leaves a subtask to a host that would be done with it sooner and takes another one. It doesn't wait for that host, though: when every subtask left would be done sooner elsewhere, it takes the one that would be done last.
4. A host is locked and synced when it takes its first subtask. It's released when there's nothing left for it, and in between it [lets waiting runs in](#sharing-hosts-between-runs).
5. If a host can't be reached, locked or synced, its subtasks go to the others.
6. Output is captured and shown in a summary at the end. Logs are saved to `<logs.dir>/<task>-<timestamp>/` (default `~/.rr/logs`).

The result's `details.hosts` counts the subtasks each host ran. If one host ran everything, look there first. `total` counts all subtasks, including those that `fail_fast` kept from starting. rr reports those as `skipped` only when the count is nonzero (`not run` in `--pretty`). `details.summary` adds up the tests of the subtasks whose output rr could [parse](#test-output-parsing).

Times are kept in `~/.rr/history/<project>.json` on your machine, for subtasks that passed in a run without arguments. rr keeps an average for each subtask, and one for each host that ran it. A host that hasn't run a subtask yet goes by the subtask's average. Time spent waiting for a host, syncing or in `setup` doesn't count. They only affect the order and which host takes what. You can delete the file at any time.

`--dry-run` shows the time rr expects on each host and how many runs it's based on. After a run, `details.timing.tasks` has the `estimate` rr went by next to the real `exec_s`.

#### Sharded task

`shards: N` splits one test suite over your hosts, with no subtasks to write:

```yaml
tasks:
  test:
    run: npx vitest run {args}
    shards: 6
```

- `rr test` runs the whole suite as 6 commands, `npx vitest run --shard=1/6` to `--shard=6/6`, on whichever hosts are free.
- `rr test src/cart.test.ts` runs that one command on one host. A filtered run is usually too small to be worth splitting. If the arguments you pass don't filter, such as `--browser=firefox`, set `shard_with_args: true` and the task splits with them too. For a few files, use `--shards 1` then.

Vitest, Jest, Playwright and Bun understand `--shard=i/N`, and rr adds it where `{args}` is, or at the end. For any other runner, put the numbers in yourself with `{shard}` (from 1) and `{shards}`. rr then leaves `--shard` out. Both work in the task's `pull:` too:

```yaml
tasks:
  test-api:
    run: uv run pytest -p no:randomly --splits {shards} --group {shard} {args}   # pytest-split
    shards: 4

  test-node:
    run: node --test --test-shard={shard}/{shards} {args}
    shards: 4
```

Keep `-p no:randomly` in the pytest command. pytest-split picks tests by their position in the collected list, and pytest-randomly shuffles that list differently in each shard. With both on, some tests run twice, others don't run at all, and every shard still passes. The option does nothing if pytest-randomly isn't installed. To keep the shuffling, give every shard the same seed instead: `--randomly-seed=1`.

Vitest, Jest, Bun and Node split by test file, and so does Playwright unless `fullyParallel` is on, so a suite with fewer files than shards leaves some shards empty. That's normal while another shard ran tests. When none did, the result has `details.no_tests` and lists them in `details.no_tests_tasks`.

npm passes options to a script only after a `--`, so write `npm test -- {args}`. rr refuses a sharded `npm test` without it, because every shard would run the whole suite.

Use more shards than you have hosts (or slots, on hosts that have several), about twice as many, so that a fast host takes more of them and one slow shard doesn't hold up the run. Every shard pays the runner's startup time, so if that's most of a shard, use fewer.

| Flag | Description |
|------|-------------|
| `--shards N` | Split into N shards, with or without arguments. `--shards 1` runs the suite whole on one host |
| `--dry-run` | Show the commands without running anything, for a run with arguments too |
| `--stream`, `--fail-fast`, `--max-parallel N`, `--no-logs` | As for a parallel task. They only apply to a run that's split |
| `--exclusive` | [Take whole hosts](#take-the-whole-host), so that shards on a host don't overlap. Works for a run that isn't split too |

The shards share the task's `hosts`, `env`, `require`, `timeout` and `pull`; `timeout` counts per shard. A `setup` runs once per host before its first shard. They're named `test-1-of-6` and so on in the results and logs. Shards on the same host run in the same directory, one after another or, on a host with [`slots`](#parallel-and-sharded-tasks), at the same time. So a file or directory each one writes (a coverage or junit report) needs `{shard}` in its name.

A sharded task works as a subtask of a parallel task too: its shards join the other subtasks. With `--local`, or when no host can be reached and `local_fallback` applies, the suite runs whole on this machine. A task with `depends` or `steps` can't have shards.

#### Setup phase (once per host)

Installed dependencies usually aren't synced (`node_modules` and `.venv` are excluded by default), so a host needs them before the first run. `setup` on a task runs before its command:

```yaml
tasks:
  test:
    setup: "[ -f node_modules/.package-lock.json ] || npm ci"
    run: npx vitest run {args}
    shards: 6
```

It runs once per host before the shards, and once before a run with arguments, so make it quick when there's nothing to do. It doesn't run once per slot, so create [what belongs to one slot](#give-each-run-its-own-ports-databases-and-files) in `run`. `npm ci` always starts over, hence the check for the file it writes last. `pnpm install --frozen-lockfile`, `bun install --frozen-lockfile` and `uv sync` return at once by themselves. When a lockfile changes, rr [deletes the old install](#lockfile-invalidations), so the setup runs again in full.

A parallel task's `setup` runs before its subtasks:

```yaml
tasks:
  test-all:
    setup: pip install -r requirements.txt   # Runs once per host
    parallel:
      - test-unit
      - test-integration
      - test-e2e

  test-unit:
    run: pytest tests/unit -v
  test-integration:
    run: pytest tests/integration -v
  test-e2e:
    run: pytest tests/e2e -v
```

Setup behavior:
- Runs once per host, after file sync but before the task's command. If a host runs 3 subtasks or shards, setup runs once (not 3 times). Subtasks with the same `setup` and `env` share one run. On a host with [`slots`](#parallel-and-sharded-tasks), a subtask with another one waits until the subtasks there are done. To let them overlap, move the installs to the parallel task's `setup`, or give them all the same `setup` and set what differs in `run` instead of `env`.
- A parallel task's `setup` runs before the ones of its subtasks.
- A task's own `setup` gets the task's `env`. In a run that isn't split, it counts toward the task's `timeout`.
- If it fails, nothing that needs it runs on that host. The result has the reason: `details.error` for a single run, `error` under `failures` for a parallel one.
- Works with both remote and local execution. `rr run` and `rr exec` don't run it.
- On a task that only has `depends`, it never runs, and rr warns.

#### Subtask environment and working directory

Each subtask runs with the same environment a single task gets: host `env`, then `defaults.env`, then the subtask's own `env`, with later entries winning. Host `setup_commands` and `defaults.setup` run before the subtask's command, after the `cd` into the project directory.

Subtasks that land on the same host run in the same remote directory. If two of them write the same file (a junit report, a coverage file), the later one overwrites the earlier one, and on a host with [`slots`](#parallel-and-sharded-tasks) they can write it at the same time. Give each subtask its own output path.

#### Forwarding args to subtasks

By default a parallel task rejects extra CLI args: `rr test-backend -k bond` fails with `CONFIG_INVALID` and a hint to set `forward_args: true` and put task flags after `--`. Set `forward_args: true` to pass them to every subtask:

```yaml
tasks:
  test-api:
    run: pytest {args:-tests/api} -q
  test-models:
    run: pytest {args:-tests/models} -q

  test-backend:
    parallel: [test-api, test-models]
    forward_args: true
```

`rr test-backend -- -k bond` runs both subtasks with `-k bond`. Each subtask follows the same rules as a single task: args replace its `{args}` placeholder, or are appended (quoted) to a simple command, and a compound command without a placeholder is an error. Subtasks that use `steps` can't receive forwarded args. `{args:-default}` defaults apply even without `forward_args`. Absolute local paths in forwarded args are rewritten to project-relative paths (unless `rewrite_paths` is off).

A forwarded test filter can leave some subtasks with nothing to run, which pytest reports as a failure (exit 5).

#### Nested parallel tasks

Parallel tasks can reference other parallel tasks. When `rr` encounters a nested reference, it flattens the task tree before execution:

```yaml
tasks:
  # Split test suites for parallelization
  opendata-1:
    run: pytest opendata --test-group-count 3 --test-group 1
  opendata-2:
    run: pytest opendata --test-group-count 3 --test-group 2
  opendata-3:
    run: pytest opendata --test-group-count 3 --test-group 3

  backend-1:
    run: pytest backend --test-group-count 3 --test-group 1
  backend-2:
    run: pytest backend --test-group-count 3 --test-group 2
  backend-3:
    run: pytest backend --test-group-count 3 --test-group 3

  frontend:
    run: npm test

  # Group related subtasks
  test-opendata:
    parallel: [opendata-1, opendata-2, opendata-3]

  test-backend:
    parallel: [backend-1, backend-2, backend-3]

  # Reference parallel tasks - automatically flattened
  test:
    parallel: [test-opendata, test-backend, frontend]
```

Running `rr test` expands to 7 parallel tasks: `opendata-1`, `opendata-2`, `opendata-3`, `backend-1`, `backend-2`, `backend-3`, `frontend`.

Benefits:
- Run `rr test-opendata` to run just the 3 opendata splits
- Run `rr test` to run everything
- Add a 4th split to `test-opendata` and `test` automatically includes it
- No manual flattening or repetition required

A task listed in more than one group runs once for each.

Use `--dry-run` to see the expanded task list:

```bash
rr test --dry-run
# Shows: test-opendata -> [opendata-1, opendata-2, opendata-3]
#        test-backend -> [backend-1, backend-2, backend-3]
#        Tasks to execute (7 total): ...
```

Circular references are detected during config validation.

**CLI flags for parallel tasks:**

| Flag | Description |
|------|-------------|
| `--stream` | Real-time interleaved output with `[host:task]` prefixes. A reader that stops reading, such as a paused `less`, also holds up the running commands |
| `--verbose` | Full output shown when each task completes |
| `--quiet` | Summary only, no per-task output |
| `--fail-fast` | Stop all tasks on first failure (overrides config) |
| `--max-parallel N` | Limit concurrent tasks, over all hosts together (overrides config) |
| `--exclusive` | [Take whole hosts](#take-the-whole-host), one subtask at a time on each. `--exclusive=false` overrides the config |
| `--dry-run` | Show execution plan without running |
| `--local` | Force local execution (ignore remote hosts) |
| `--no-logs` | Don't save output to log files |
| `--host` / `--tag` | Limit the host pool |
| `--exclude-host` | Leave a host out of this run (can be repeated) |

### Step fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | no | Identifier shown in output. |
| `run` | string | yes | Command to execute. |
| `on_fail` | string | no | Behavior on failure: `stop` (default) or `continue`. |

### Task dependencies

Define task execution order with the `depends` field. Tasks run their dependencies first, then execute their own command.

```yaml
tasks:
  lint:
    run: golangci-lint run
  test:
    run: go test ./...
  build:
    run: go build ./...

  # Linear dependency chain
  ci:
    description: Run full CI pipeline
    depends:
      - lint
      - test
      - build
```

Run with: `rr ci`

This executes: `lint` -> `test` -> `build` in order.

#### Parallel groups in dependencies

Run multiple dependencies simultaneously using the `parallel` syntax:

```yaml
tasks:
  lint:
    run: golangci-lint run
  typecheck:
    run: mypy .
  test:
    run: pytest
  deploy:
    run: ./deploy.sh

  ci:
    description: Run CI pipeline
    depends:
      - parallel: [lint, typecheck]  # Run simultaneously
      - test                          # Run after parallel group completes
      - deploy
```

This executes: `[lint, typecheck]` (parallel) -> `test` -> `deploy`

#### Orchestrator tasks (no command)

Tasks with only `depends` orchestrate their dependencies without running their own command:

```yaml
tasks:
  lint:
    run: golangci-lint run
  test:
    run: go test ./...

  # Just orchestrates - no 'run' command needed
  verify:
    description: Run all verification tasks
    depends:
      - lint
      - test
```

#### Dependency deduplication

Tasks are deduplicated automatically. In a diamond dependency pattern, shared dependencies run once:

```yaml
tasks:
  base:
    run: echo "base"
  left:
    depends: [base]
    run: echo "left"
  right:
    depends: [base]
    run: echo "right"
  top:
    depends: [left, right]
```

Running `rr top` executes: `base` -> `left` -> `right` (base only runs once)

#### Dependency CLI flags

| Flag | Description |
|------|-------------|
| `--skip-deps` | Skip dependencies, run only the target task |
| `--from <task>` | Start from a specific task in the chain |

```bash
rr ci                  # Run full dependency chain
rr ci --skip-deps      # Run only ci task (skip lint, test, build)
rr ci --from test      # Start from test, skip lint
```

#### Dependency validation

Dependencies are validated at config load time:

| Validation | Error |
|------------|-------|
| Missing reference | `task 'X' depends on non-existent task 'Y'` |
| Self-reference | `task 'X' can't depend on itself` |
| Circular dependency | `circular dependency detected: A -> B -> C -> A` |

#### Combining dependencies with other task features

Dependencies work with other task fields:

```yaml
tasks:
  setup:
    run: ./setup.sh

  deploy:
    description: Deploy with prerequisites
    depends: [setup]
    run: ./deploy.sh
    hosts:
      - production
    env:
      DEPLOY_ENV: staging
    timeout: 10m
    fail_fast: true
```

### Pulling files back

`pull` downloads files from the remote after the task finishes, whether it passed or failed (test reports are often most useful on failure):

```yaml
tasks:
  coverage:
    run: pytest --cov --cov-report=xml --cov-report=html
    pull:
      - coverage.xml            # to the current directory
      - src: htmlcov/
        dest: ./reports/        # to a specific local directory
```

Sources are paths or globs relative to the host's `dir`. When a glob matches files with the same name in different directories, such as `results/*/junit.xml`, only one of them is kept: pull the directory (`results/`) to get them all. `dest` defaults to the current directory and is created if missing. A failed pull is reported but doesn't change the task's exit code. Ctrl+C or SIGTERM during the pull stops it, releases the lock and exits 130. Files are compared by checksum, so one that changed without a new size or modification time is still copied. After a run that ran on this machine (a [local host](#local-host), `--local`, or a fallback), the files are copied from the project directory instead, and the pull is reported skipped when `dest` is the project directory. For ad-hoc commands, use `rr run --pull <pattern> [--pull-dest <dir>]`, or `rr pull <pattern>` on its own.

**Subtasks of a parallel task** pull too, with three differences:

- Each subtask's files are pulled as soon as it ends, pass or fail, before the host starts another subtask that could write to the same paths. On a host with `slots`, subtasks with overlapping `pull:` paths [don't run at the same time](#parallel-and-sharded-tasks).
- Each subtask's files land in `<dest>/<name>_<index>/` (`./<name>_<index>/` when `dest` is unset), the same stem as the subtask's log file: the name with `/ \ : * ? " < > |` replaced by `-`, then the subtask's position in the flattened `parallel:` list, starting at 0. `test:unit` listed first lands in `test-unit_0/`. The index makes every directory unique, so shards with the same output paths, or a subtask listed twice, don't overwrite each other locally.
- Nothing more is pulled after Ctrl+C. If it stops a pull that's in progress, rr exits 130 without a result event, even when every subtask passed.

Subtasks that run on the same host share one remote directory, and files left by an earlier subtask are still there for the next. Have each write to its own path, such as a junit file named after the subtask. On a sharded task, `{shard}` and `{shards}` work in `src` and `dest`: `pull: ["report-{shard}.xml"]`. `pull:` on the parallel task itself does nothing and produces a config warning.

### Host-restricted tasks

```yaml
tasks:
  deploy:
    description: Deploy to production
    hosts:
      - server
    run: ./deploy.sh
```

This task only runs on the `server` host, regardless of the default. rr picks
among the task's hosts (in the project's `hosts:` order), so a busy or
unreachable host outside the list is never tried. `--host` must name one of
them, or the task is refused with `CONFIG_INVALID` before rr waits on that
host's lock. `--tag` picks among them too; a tag that only hosts outside the
list carry is refused up front with `CONFIG_INVALID`, naming the task's hosts.

`local_fallback` doesn't apply to a restricted task unless its list names
your local host: when its hosts are unreachable the run fails with an SSH
error (`SSH_TIMEOUT`, `SSH_CONNECTION_FAILED`, ...) naming them, and when they're all locked it waits for them as
with `local_fallback: never`. It never falls back to this machine just to be
refused there.

The restriction holds inside parallel groups too: a restricted subtask is
scheduled only on a host it allows, and the run fails up front if `--host`,
`--tag` or `--exclude-host` leaves it with no host to run on.

`--local` (and local mode) overrides the restriction, for a task and for
every subtask of a parallel task: it's an explicit request to run on this
machine, the same way it overrides the project's `hosts:` list. A shared
`.rr.yaml` can't name each person's local host, so a pin can't allow it any
other way.

When most tasks need the same list, put it in `defaults.hosts` and write
`hosts:` only on the exceptions:

```yaml
hosts: [big-box, mini, old-laptop]

defaults:
  hosts: [big-box, mini]     # Tests need more memory than old-laptop has

tasks:
  test:
    run: pytest {args}       # big-box or mini
  lint:
    run: ruff check .
    hosts: []                # Any of the three
  train:
    run: python train.py
    hosts: [big-box]         # Only big-box
```

A task's own `hosts:` replaces the default list, and `hosts: []` lifts it.
Everything above about a restricted task applies to a task that gets its hosts
this way. `rr run` and `rr exec` aren't tasks, so they can still use any host in
the project's `hosts:`. A name in `defaults.hosts` that isn't in your global
config fails with `HOST_NOT_FOUND`.

### Commands a task replaces

A coding agent tends to run `npx vitest run` out of habit, on the machine you're working on. List the commands a task stands in for, and `rr hook` stops the agent and gives it the rr command instead:

```yaml
tasks:
  test:
    run: npx vitest run {args}
    replaces: [vitest run, npm test]              # anywhere in the project
  test-api:
    run: cd apps/api && uv run pytest {args}
    replaces: [{command: pytest, in: apps/api}]   # in one directory
```

An agent that types `cd src && npx vitest run a.test.ts` then gets this, and the command doesn't run:

```
Run this through rr so it uses the shared test machines:
  rr test src/a.test.ts
The 'test' task replaces 'vitest run' here (.rr.yaml). To run it on this machine anyway, put RR_LOCAL=1 in front.
```

- An entry matches commands that start with its words. The longest match wins, then the entry whose `in` is closest above the command's directory. List `vitest run` rather than `vitest`, which would also stop `vitest list`.
- Runners in front don't matter: `npx`, `bunx`, `pnpm`, `pnpm exec`, `yarn`, `timeout 300`, `env`, `bash -c '...'` and a path such as `node_modules/.bin/vitest` all match.
- With `in`, the task's path arguments are relative to that directory, as in the example. Without it they're relative to the project root. rr rewrites the paths the agent typed to fit.
- Two tasks can't claim the same command in the same directory. An entry has to be a single command, so no pipes or `&&`, and it starts with the command itself: no variables and no options like `npx -y` in front.

`rr hook` lets everything else through: help, version and list flags, options that need your machine (updating snapshots, `--ui`, `--debug`, `--watch`), a config file outside the project, `CI`, a machine with no hosts configured, and any command it can't read. `RR_LOCAL=1` in front of a command covers it and everything after it on that line, so in `RR_LOCAL=1 npm test && npx vitest run` both run on your machine. Setup for Claude Code and Codex is in [Coding agents](claude-code.md#send-local-test-commands-to-rr).

### Reserved task names

You cannot name a task after a built-in command. These names are reserved:

- `run`, `exec`, `sync`, `prune`, `pull`
- `init`, `setup`, `status`, `provision`
- `monitor`, `doctor`, `completion`, `logs`
- `help`, `version`, `update`, `host`
- `unlock`, `tasks`, `ps`, `locks`, `hook`

## Requirements

The `require` field declares tools that must exist on remote hosts before commands run. rr verifies requirements after SSH connect but before file sync. In a parallel or sharded run, a host that lacks a subtask's tools leaves that subtask to the other hosts, with a warning, and the subtask fails only when no host can run it.

### Configuration levels

Requirements can be specified at three levels, which are merged together:

**Project level** (applied to all hosts and tasks):

```yaml
# .rr.yaml
require:
  - go
  - node
  - golangci-lint
```

**Host level** (applied to a specific host):

```yaml
# ~/.rr/config.yaml
hosts:
  gpu-box:
    ssh: [gpu.local]
    dir: ~/projects/${PROJECT}
    require:
      - nvidia-smi
      - python3
      - cuda
```

**Task level** (applied when running a specific task):

```yaml
# .rr.yaml
tasks:
  build:
    run: cargo build --release
    require:
      - cargo
      - rustc
```

### How it works

1. SSH connection established
2. Requirements merged from project + host + task (deduplicated)
3. Each tool verified with `command -v <tool>`
4. If any missing, error with actionable suggestions

### Built-in installers

A missing tool fails the run with a `DEPENDENCY_MISSING` error listing what's missing. `rr provision` installs missing tools on your hosts, for tools that have a built-in installer (`--check` reports without installing, `--yes` skips prompts, `--host` targets one host).

**Built-in installers:** `go`, `node`, `npm`, `yarn`, `pnpm`, `bun`, `deno`, `python`/`python3`, `pip`, `uv`/`uvx`, `rust`/`rustc`/`cargo`, `ruby`, `gem`, `java`/`javac`, `make`, `git`, `docker`, `kubectl`, `terraform`, `aws`, `gcloud`, `jq`, `curl`, `wget`, `rsync`, `ripgrep`/`rg`, `fd`, `fzf`, `tree`, `htop`, `tmux`, `vim`, `nvim`/`neovim`, `chromium`/`chromium-browser`. Other tools can still be listed in `require`; `rr` checks for them but can't install them.

### CLI flags

Skip requirement checks:

```bash
rr run --skip-requirements "make test"
rr exec --skip-requirements "echo hello"
```

Check requirement status with doctor:

```bash
rr doctor --requirements
```

`rr doctor --requirements` also checks that rsync is installed on each host. A missing requirement is a doctor failure (exit 1), since `rr run` fails on it too.

## Output

Output is controlled by CLI flags. The old `output:` config section was never read and has been removed; if your `.rr.yaml` still has one, rr prints a config warning and ignores it. Delete the block.

| Flag | Effect |
|------|--------|
| (default) | Structured JSON: phase events on stderr, then a final result event. |
| `--pretty`, `-p` | Human-readable output with spinners and colors. |
| `--no-color` | Disable colors in pretty mode. |
| `--no-phases` | Suppress intermediate phase events (connect, sync, exec). The final result event is still emitted. |
| `--machine`, `-m` | No-op, kept for compatibility (JSON is already the default). |

The result event's `details` can include `summary` (test counts), `timing` (where the time went), `load` (how busy the host was), `rerun` (the command that runs only the failed files), `message`, `error` (why the task was stopped or never started), `failures` (name, `file:line`, message), `no_tests`, `piped_exit_code`, `fallback`, `local_reason`, `log_file`, `hint`, `remote_cwd`, `path_rewrites`, `slot` and `slots` (on a host with more than one), and `broken_pipe` (whatever read rr's output stopped reading). Parallel and sharded runs also have `total`, `passed`, `failed`, `skipped` (when nonzero), `hosts` and `no_tests_tasks`, and `log_dir` in place of `log_file`.

### Test output parsing

`rr` detects the test framework from the command and its output, and parses pytest, Jest, Vitest, `go test`, Playwright, `node --test` and `bun test` results into `summary` and `failures`. Other runners (including `cargo test`) are passed through without parsing.

## Monitor

Controls the resource monitoring dashboard (`rr monitor`). `timeout` and `exclude` also apply to `rr monitor --json` and `--once`, and `interval` doesn't: a watch reads every 5 seconds unless you pass `--interval`. Monitor settings live in the project config (`.rr.yaml`), not in `~/.rr/config.yaml`.

```yaml
monitor:
  interval: 1s
  timeout: 8s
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
  exclude:
    - slow-host
  alerts:
    enabled: false
    bell: true
    flash: true
    cooldown: 60s
    on_alert: ""
```

### Monitor fields

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `interval` | duration | `1s` | Time between metric updates. Minimum `500ms`. |
| `timeout` | duration | `8s` | Per-host connect and collect timeout. |
| `thresholds` | object | see below | Warning and critical percentages for metric coloring. |
| `exclude` | list | `[]` | Host names to hide from the dashboard. |
| `alerts` | object | see below | Threshold alerting (bell, card flash, hook). |

**Interval precedence:** the `--interval` flag wins over `monitor.interval`, which wins over the `1s` default. An invalid or sub-500ms value in config is an error, not a silent fallback.

```bash
rr monitor                    # uses monitor.interval, or 1s if unset
rr monitor --interval=2s      # flag wins regardless of config
```

### Thresholds

Each metric type (CPU, RAM, GPU) has warning and critical percentages. They drive both the numeric readouts and the sparkline/bar coloring in the dashboard, plus the colored cells in `rr monitor --once`:

- Below warning: healthy
- Warning to critical: warning
- At or above critical: critical

| Threshold | Default | Description |
|-----------|---------|-------------|
| `cpu.warning` | `70` | CPU percentage that turns the value warning-colored. |
| `cpu.critical` | `90` | CPU percentage that turns the value critical-colored. |
| `ram.warning` | `70` | RAM percentage for warning color. |
| `ram.critical` | `90` | RAM percentage for critical color. |
| `gpu.warning` | `70` | GPU percentage for warning color. |
| `gpu.critical` | `90` | GPU percentage for critical color. |

Unset (or zero) values fall back to 70/90. Disk usage is not configurable: it uses a fixed 80/95 pair, since `df` capacity normally sits high and the shared defaults would flag every healthy host.

### Excluding hosts

Use `exclude` to hide specific hosts from the monitor dashboard. This is useful for hosts that are:

- Slow to respond (causing dashboard delays)
- Temporarily offline for maintenance
- Not relevant for monitoring

```yaml
monitor:
  exclude:
    - dev-machine
    - staging-server
```

Excluded hosts stay fully usable for `rr run`, `rr exec` and `rr sync`. Exclusion applies after `--hosts` filtering, and `--hosts` wins, so you can still pull up an excluded host on demand. `--hosts` can also name a global host the project's `hosts:` list leaves out, such as the local host:

```bash
rr monitor                          # staging-server hidden
rr monitor --hosts=staging-server   # staging-server shown
```

If the exclude list empties the host set, the command errors instead of opening an empty dashboard.

### Alerts

Alerting is off by default. Turn it on to get notified when a host crosses its critical threshold.

```yaml
monitor:
  alerts:
    enabled: true
    bell: true
    flash: true
    cooldown: 5m
    on_alert: 'terminal-notifier -title "rr" -message "$RR_HOST $RR_METRIC at $RR_VALUE%"'
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Turns threshold alerting on. |
| `bell` | bool | `true` | Rings the terminal bell when an alert fires. |
| `flash` | bool | `true` | Draws the alerting host's card border in the critical color. |
| `cooldown` | duration | `60s` | Minimum time between re-fires for the same host and metric. Use `0s` to fire on every crossing. |
| `on_alert` | string | `""` | Shell command run locally when an alert fires. |

**When an alert fires:** a metric fires once when it crosses its `critical` threshold, and does not fire again until it drops back below `warning`. That hysteresis keeps a host hovering at the critical line from alerting on every sample. The cooldown is a second guard on top of it.

The header shows a count of active alerts whenever anything is firing, regardless of the `bell` and `flash` settings.

**`on_alert` hook:** runs on your machine (the one running `rr`), not the remote host, via `sh -c`. `rr` sets these variables in the hook's environment (note that `RR_HOST` here is the alerting host, unrelated to the `RR_HOST` input `rr init` reads):

| Variable | Value |
|----------|-------|
| `RR_HOST` | Name of the host that alerted |
| `RR_METRIC` | `cpu`, `ram`, or `gpu` |
| `RR_VALUE` | The metric value, to one decimal place |

Hook failures are ignored, and a hook still running after 10 seconds is killed. There's nowhere safe to print an error inside a full-screen TUI, and a broken hook shouldn't take down the dashboard, so test your command outside `rr monitor` first.

## Environment variables

These environment variables affect `rr` behavior:

| Variable | Description |
|----------|-------------|
| `RR_HOST` | SSH host for `rr init` (non-interactive mode). |
| `RR_HOST_NAME` | Friendly name for the host in `rr init`. |
| `RR_REMOTE_DIR` | Remote directory path for `rr init`. |
| `RR_NON_INTERACTIVE` | Set to `true` to skip prompts in `rr init`. A non-empty `CI` variable does the same. |
| `RR_NO_UPDATE_CHECK` | Set to `1` to disable automatic update checks. |
| `RR_DEBUG` | Set to any value to print debug logs (lock acquisition and similar internals). |

rr sets these for the commands it runs on a host:

| Variable | Description |
|----------|-------------|
| `RR_SLOT` | The slot of the host this run or subtask has, from 0. |
| `RR_SLOTS` | How many slots the host has, 1 when the run has it to itself. See [Running several things on one host](#give-each-run-its-own-ports-databases-and-files). |

**Example: non-interactive setup in CI**

```bash
export RR_HOST=user@build-server
export RR_HOST_NAME=ci-runner
export RR_REMOTE_DIR=/home/ci/projects/\${PROJECT}
export RR_NON_INTERACTIVE=true
rr init
```

## Duration syntax

Fields that accept durations use Go's duration format:

| Format | Meaning |
|--------|---------|
| `500ms` | 500 milliseconds |
| `5s` | 5 seconds |
| `2m` | 2 minutes |
| `1h` | 1 hour |
| `1h30m` | 1 hour 30 minutes |

## Validation rules

`rr` validates your config on load. Common validation errors:

| Error | Fix |
|-------|-----|
| "No hosts configured" | Add at least one host to `~/.rr/config.yaml` or run `rr host add` |
| "Project references host 'X' which doesn't exist in global config" | The host referenced in `.rr.yaml` doesn't exist in `~/.rr/config.yaml` |
| "host 'X' needs at least one SSH connection" | Add `ssh:` list to the host in global config |
| "host 'X' needs a 'dir'" | Add `dir:` to the host in global config |
| "host 'X' can't set both 'local: true' and 'ssh'" | A local host runs on this machine. Remove `ssh:`, or remove `local: true` for a remote host |
| "host 'X' is local, so it runs in the project directory and can't set 'dir'" | Remove `dir:` from the local host |
| "'hosts[X]' slots is 0, but it needs to be a whole number from 1 to 1000" | Set `slots` to how many runs may use the host at once, or remove it for one at a time |
| "host 'X' has slots: 2 and a '..' in its dir (...)" | Write `dir` without `..`. After a symlink it can mean two different directories, and then two runs could use the same one at once |
| "task 'X' has exclusive_with_args but isn't exclusive" | Add `exclusive: true`. Without it the task shares its host anyway |
| "'tasks[X]' exclusive is 2, but it needs to be true or false" | `exclusive` takes the whole host or none of it. To let fewer runs share a host, lower its `slots` |
| "only one host can be local" | Keep `local: true` on one host |
| "a host can't be named 'local'" | `local` is reserved for rr's local fallback. Rename the host (for example `dev`) and update any `hosts:` lists that use it |
| "host 'X' sets 'local: true', which isn't supported on Windows" | Local hosts run commands through `/bin/sh`. Use a remote host, or run rr from WSL |
| "Can't use 'X' as a task name - that's a built-in command" | Rename the task to avoid built-in command names |
| "task 'X' has both 'run' and 'steps'" | Use either `run` or `steps`, not both |
| "task 'X' depends on non-existent task 'Y'" | Add the missing task or fix the dependency reference |
| "task 'X' can't depend on itself" | Remove self-reference from depends list |
| "task 'X' has 'shards' on a compound command, so rr can't tell where --shard goes" | Put `{args}` where the test runner's arguments belong, or `{shard}` and `{shards}` where the numbers do |
| "circular dependency detected: A -> B -> A" | Break the cycle by removing one of the dependencies |
| "task 'X' has both 'parallel' and 'depends'" | Keep one of the two. To run something before a parallel group, use `depends` with a [`parallel` group](#parallel-groups-in-dependencies) in the list. A parallel run ignores its subtasks' own `depends` |
| "parallel task 'X' references non-existent task 'Y'" | Add the missing subtask or fix the reference |
| "task 'X' has output 'Y' but it needs to be one of: ..." | Use `progress`, `stream`, `verbose`, or `quiet` |
| "... has an invalid variable name 'X'" | Env names must be letters, digits, and underscores, not starting with a digit |
| "... value for 'X' has a ${ that is never closed" | Close the `${` or `$(`, or write `\$` for a literal dollar sign |
| "Config file has some issues" | A value has the wrong shape, e.g. an unknown `local_fallback` mode. Use `never`, `on-unreachable`, `always`, or a boolean there. |

Unknown keys don't fail validation, but each one produces a config warning naming the key and the file, so a misspelled key doesn't silently do nothing. Removed keys (`output:`, the global `defaults.host`) and settings that have no effect where they're placed (`pull:` on a parallel task, `output:` on a non-parallel task) warn the same way. Warnings are emitted once per command: a `config` phase event with `status: "warn"` in structured mode, or a styled warning with `--pretty`. The config still loads.

## Minimal config

The smallest working setup requires a global config with at least one host:

```yaml
# ~/.rr/config.yaml
version: 1

hosts:
  myhost:
    ssh:
      - myserver.example.com
    dir: ${HOME}/projects/${PROJECT}
```

A project config (`.rr.yaml`) is optional. If not present, `rr` uses all hosts from your global config with default sync/lock settings.

```yaml
# .rr.yaml (optional, for project-specific settings)
version: 1

sync:
  exclude:
    - .git
    - node_modules
```

Everything else uses sensible defaults.

# Configuration Reference

rr uses two config files with different purposes.

## Global Config (`~/.rr/config.yaml`)

Personal host definitions. Not shared with team. Contains SSH connections, directories, and machine-specific settings.

```yaml
version: 1

hosts:
  mini:
    ssh:
      - mac-mini.local      # LAN hostname - try first
      - mac-mini-tailscale  # SSH config alias - fallback
    dir: ${HOME}/projects/${PROJECT}
    tags: [fast]
    env:
      DEBUG: "1"
    require: [go, node]     # Tools that must exist on this host

  server:
    ssh: [dev-server]       # SSH config alias from ~/.ssh/config
    dir: /var/projects/${PROJECT}

defaults:
  local_fallback: never   # never | on-unreachable | always (true = always, false = never)
  probe_timeout: 2s
  rewrite_paths: true     # Rewrite local absolute paths in commands to remote paths
  prune_idle_days: 14     # Remove remote dirs unused this long after a sync (0 keeps them)
```

### Host Options

| Field | Purpose |
|-------|---------|
| `ssh` | List of SSH connection strings, dialed at once with earlier ones preferred (not allowed with `local`) |
| `dir` | Working directory on remote (supports variable expansion; not allowed with `local`) |
| `local` | `true` makes this host the machine rr runs on (see [Local Host](#local-host)) |
| `tags` | Labels for filtering with `--tag` flag |
| `env` | Environment variables for tasks. `rr run` and `rr exec` don't get them |
| `shell` | For `rr run` and `rr exec`, not tasks: shell invocation the command is appended to (default: `${SHELL:-/bin/bash} -c`, after sourcing `~/.bashrc` and `~/.zshrc` if present; a local host skips the sourcing and keeps rr's environment). Use `"zsh -l -c"` for a login shell or `"bash -o pipefail -c"` to catch failures inside pipes |
| `setup_commands` | Commands run before every remote command (`run`, `exec`, tasks) |
| `require` | Tools that must exist on this host |
| `slots` | How many runs, or subtasks of a parallel one, may use the host at once (default `1`, at least 1). See [Host Slots](#host-slots) |

### Local Host

A host with `local: true` puts this machine in rotation with the remotes:

```yaml
hosts:
  dev:
    local: true            # no ssh, no dir
    tags: [fast]
```

It's selected in host order, takes the same lock (on this machine, so two rr runs don't pile onto it unless it has `slots`), takes subtasks of parallel tasks, and works with `--host dev`, `--tag`, `rr status`, `rr doctor`, `rr monitor`, and `rr unlock dev`. Commands get its `setup_commands` and `require` checks like a remote host, `rr run` and `rr exec` its `shell`, and tasks its `env` (`rr run` doesn't apply host `env` on any host). Commands start in your home dir like an SSH session, and don't re-source `~/.bashrc`/`~/.zshrc`, so an activated venv or `nvm use` stays in effect.

It runs **in place** in the local project dir: no sync, no path rewriting, and output files land in your checkout. `pull:`/`--pull` copy from the project dir to the dest (skipped, `reason: same_dir`, when the dest is the project dir), and parallel subtasks get their own `<dest>/<name>_<index>/` copy. `rr sync` and `rr pull` never default to it, and `--host dev` with them is a config error. Only one host can be local, it can't be named `local` (reserved for bare local runs), and `local: true` fails validation on Windows.

Locking: as the only candidate (sole host, or picked by `--host`/`--tag`) a busy local host makes rr wait up to `lock.timeout` (5m); among several busy hosts rr cycles for up to `lock.wait_timeout` (5m), then fails. `--local`, local mode, and `local_fallback` runs go through the local host when one is configured, as `--host` would: its lock, setup, shell, `require` and (for tasks) env, no TTY, tasks at the project root, and output naming the host (`local_reason`/`fallback` still say why). When the local host is busy (even if `hosts:` or `--tag` left it out of the run), rr never falls back locally, even with `local_fallback: always`. If rr is killed mid-run, its jobs keep running in the checkout, and the lock (which records their process groups under `jobs`) stays held until the last one exits. Projects only share this lock when they use the same `lock.dir`.

Add one with `rr host add --local --name dev [--tag fast] [--env K=V]` (not combined with `--ssh`/`--dir`); interactive `rr host add` and `rr init` offer "This machine" when no host is local yet.

A project with no `hosts:` list uses every global host in alphabetical order, so adding a local host puts this machine in every such project's rotation. Add `hosts:` lists to projects that shouldn't use it.

### Host Slots

`slots: N` lets N runs use a host at once. It suits suites that wait a lot or use a few cores, when several agents work in separate git worktrees. A suite that uses every core only gets slower.

```yaml
# ~/.rr/config.yaml
hosts:
  mini:
    ssh: [mac-mini.local]
    dir: ~/rr/${PROJECT}
    slots: 3
```

```yaml
# .rr.yaml
tasks:
  test:
    run: pytest -n $(( $(nproc) / RR_SLOTS )) {args}     # a share of the cores (macOS: sysctl -n hw.ncpu)
    env:
      PORT: "$((5400 + RR_SLOT))"                        # a port per run
      DATABASE_URL: "postgres://localhost/app_test_$RR_SLOT"
  bench:
    run: go test -bench=. ./...
    exclusive: true                                      # waits until the host is empty, has it alone
```

- `RR_SLOT` (from 0) is a number that nothing else on the host has at the same time. `RR_SLOTS` is how many there are, and 1 in an exclusive run. Every command has both, on every host and before any setup, and they win over `env:`. Without a lock they're 0 and 1 and mean nothing.
- Create what belongs to one slot in the task's `run`: `createdb "app_test_$RR_SLOT" 2>/dev/null; pytest {args}`. `setup:` runs once per host and run, not once per slot, and other runs may be testing meanwhile. Keep it to what all slots share, like installing dependencies.
- Tasks of a `parallel` group under `depends` share one slot. Add an offset per task.
- These take turns even with slots free: runs that use the same directory on the host (the same checkout, `rr exec` included, worktrees with `worktree_isolation: false`, or a `dir` without `${PROJECT}`), runs whose machines have another `slots` number for the host, and runs of an rr that doesn't know slots. So set the same number everywhere, after updating rr on every machine.
- Subtasks and shards fill free slots too, at most 5 on a host, in one directory. See [tasks.md](tasks.md#hosts-with-slots).

To turn it on for a project:

1. Update rr on every machine that uses the host.
2. Look for what two runs would share: fixed ports, database names, container names, paths under `/tmp`. Let servers listen on port 0, and put `$RR_SLOT` in the rest. Give each shard its own output paths with `{shard}`. A server that can't get its port has to fail the run: with Playwright's `reuseExistingServer: true`, the tests pass or fail against another checkout's server.
3. Move installs from `defaults.setup` (and a host's `setup_commands`) to each task's `setup`. Those run before every command, so two shards install into one directory at once. `setup` runs once per host. Subtasks overlap only if they have the same `setup` and `env`, so set what differs in `run`.
4. Mark what can't run beside anything else `exclusive: true`. For a suite that needs most of the memory, add `exclusive_with_args: false`: `rr test` has the host alone, and `rr test <path>` shares it. Short runs wait for an exclusive suite, so leave it off long suites that leave room.
5. Run the suite alone and read `load` in the result (`cpu_peak_pct`, `mem_peak_pct`). N runs need about N times the memory, and a host that runs out of it kills processes. `mem_peak_pct` is of the whole machine. A systemd slice or container with a lower limit slows down or stalls before that.
6. Set `slots: 2` on every machine that uses the host. It's in the user's `~/.rr/config.yaml`, so ask first.
7. Start two runs at once from two git worktrees. Compare their times and failures with the run alone before you go higher.

### SSH Entries

SSH entries can be:
- Hostnames: `mac-mini.local`, `192.168.1.50`
- User@host: `deploy@server.example.com`
- SSH config aliases: Names defined in `~/.ssh/config`

The full form is `[user@]host[:port]`, with brackets for an IPv6 address that has a port: `[fd00::1]:2222`. A user or port in the entry wins over `~/.ssh/config`.

**Passwordless SSH is required.** Configure key-based auth in `~/.ssh/config`.

### Setup Commands

If you repeat the same setup in every task, move it to `setup_commands`:

```yaml
hosts:
  dev-box:
    ssh: [dev.local, dev-tailscale]
    dir: ~/projects/${PROJECT}
    setup_commands:
      - source ~/.local/bin/env     # Load uv, pyenv, etc.
      - export PATH="$HOME/.bun/bin:$PATH"
    env:
      PYTHONDONTWRITEBYTECODE: "1"
```

These commands are prepended (joined with `&&`) to every remote command: `rr run`, `rr exec`, and tasks.

## Project Config (`.rr.yaml`)

Shareable project settings. Can be committed to version control.

```yaml
version: 1

# Reference hosts from global config
hosts:
  - mini
  - server

# Project-level requirements
require:
  - go
  - golangci-lint

# Defaults applied to all tasks and ad-hoc run/exec commands
defaults:
  setup:
    - source ~/.local/bin/env
  env:
    PYTHONDONTWRITEBYTECODE: "1"

sync:
  exclude:            # Replaces the default list, so repeat the defaults you want
    - .git
    - node_modules
    - .venv
    - build/
  preserve:
    - .venv/
    - node_modules/

lock:
  enabled: true
  timeout: 5m

tasks:
  test:
    run: pytest -v
  build:
    run: make build
    require: [cargo]  # Task-specific requirement
```

### Project Defaults

| Field | Purpose |
|-------|---------|
| `setup` | Commands run before every task and every remote `rr run`/`rr exec` |
| `env` | Environment variables applied to all tasks |
| `hosts` | The `hosts:` list for every task without its own. A task's list replaces it, `hosts: []` lifts it, and `rr run`/`rr exec` ignore it. An unknown name fails with `HOST_NOT_FOUND` |

Project-level `local_fallback` and `rewrite_paths` override the global `defaults` values.

### Merge Order (lowest to highest precedence)

Single tasks and parallel subtasks use the same merge.

**Environment variables:**
1. Host `env` (from global config)
2. Project `defaults.env`
3. Task-specific `env`

**Setup commands:**
1. Host `setup_commands` (from global config)
2. Project `defaults.setup`
3. Then the task command runs

Setup commands run after the `cd` into the remote project dir, so relative paths in them resolve there.

### Sync Configuration

| Field | Default | Purpose |
|-------|---------|---------|
| `exclude` | see below | Patterns to skip during sync (rsync exclude). Setting it replaces the defaults |
| `preserve` | `.venv/`, `node_modules/`, `data/`, `.cache/` | Patterns kept on the remote even when missing locally |
| `respect_gitignore` | `true` | Apply `.gitignore` patterns as rsync excludes |
| `flags` | `[]` | Extra rsync flags (e.g. `--compress`) |
| `invalidations` | JS and Python lockfiles | Delete a preserved remote dir (e.g. `node_modules/`) when its lockfile changes locally |
| `worktree_isolation` | `true` | Give each linked git worktree its own remote dir (`<repo>@<worktree>`) |
| `prune_worktrees` | `true` | After a sync, remove remote dirs nothing needs any more: deleted worktrees, deleted checkouts, and ones not used for `defaults.prune_idle_days` (global config, 14 by default, `0` keeps them). See `rr prune` in [commands.md](commands.md) |

Default excludes: `.git`, `.venv`, `node_modules` (bare patterns, so they match files and symlinks too), `__pycache__/`, `*.pyc`, `.mypy_cache/`, `.pytest_cache/`, `.ruff_cache/`, `.DS_Store`, `*.log`, `.claude/`, `.cursor/`, `.aider/`, `.copilot/`.

When `respect_gitignore` is true, rr reads the repo-root `.gitignore` (nested `.gitignore` files are not read) and translates it into rsync filter rules, including `!` negations. Explicit `.rr.yaml` excludes take precedence.

### Lock Configuration

| Field | Default | Purpose |
|-------|---------|---------|
| `enabled` | `true` | Enable distributed locking |
| `timeout` | `5m` | How long to wait for a lock on a single host |
| `wait_timeout` | `5m` | With several hosts all locked, how long to keep cycling before failing. With `local_fallback: always`, rr falls back right away, and waits first only when one of the holders was started from this machine |
| `stale` | `90s` | Time without a heartbeat before a lock is considered dead. At least `1m`; `0` means never |
| `dir` | `/tmp/rr-locks` | Remote directory holding the lock (`<dir>/rr.lock/`) |

There is one lock per host, shared by every project that uses the same `lock.dir`. It lets one run in at a time, or as many as the host has [`slots`](#host-slots). The holder refreshes it every 30 seconds. A lock without a heartbeat for the `stale` duration is reclaimed automatically, after stopping what its run left running on the host. A lock held by a dead rr process on your own machine is reclaimed as soon as its command is gone. After Ctrl+C, a command that's still cleaning up keeps the host for up to 90 seconds. A waiting run emits a `lock` `waiting` event (one host) or `connect` `waiting` event (several hosts) naming the holder, retries every 2 seconds, and stops with `INTERRUPTED` (exit 130) on Ctrl+C. Waiters queue, and the one that has waited longest goes next (rr 0.30 and older don't queue and can cut in).

## Where `.rr.yaml` Is Found

rr uses `--config`, else `.rr.yaml` in the current directory, else the nearest one in a parent directory, but it never looks above the git top level (the directory holding `.git`). A worktree nested inside the main checkout with no `.rr.yaml` of its own fails with `CONFIG_NOT_FOUND`, naming the main checkout's file, rather than running the main checkout's code. Commit `.rr.yaml` so every worktree has it. Only a `.rr.yaml` inside an enclosing git checkout is refused; one in a plain parent directory (`~/code/.rr.yaml` over the repo `~/code/foo`) is ignored, and the repo uses global hosts. `rr monitor`, `rr status`, `rr host list` and `rr unlock` use global hosts in either case.

## Config Warnings and Reserved Names

rr reports config it accepts but ignores, once per invocation, as a `config` phase event with `status: warn` (a styled warning with `--pretty`). That covers unknown keys (usually typos), the removed `output:` section, the removed `defaults.host` global key, `pull:` on a parallel task, `setup:` on a task with only `depends`, and `output:` on a non-parallel task. The config still loads; remove what the warning names.

Task names can't shadow built-in commands. `run`, `exec`, `sync`, `pull`, `logs`, `provision`, `prune`, `ps`, `locks`, `hook`, `doctor`, and the rest are reserved; a task with a reserved name fails validation with `CONFIG_INVALID` and a suggestion to rename it.

## Variable Expansion

The `dir` field supports:

| Variable | Expands to |
|----------|------------|
| `${PROJECT}` | Git repo name, or the project directory name. In a linked worktree: `<repo>@<worktree>` |
| `${USER}` | Local username |
| `${HOME}` | Remote user's home directory (passed to the remote as `~`) |

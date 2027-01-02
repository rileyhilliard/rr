# Tasks Reference

Define reusable commands in `.rr.yaml`.

## Basic Tasks

```yaml
tasks:
  test:
    description: Run all tests
    run: pytest -v

  build:
    description: Build the project
    run: make build
    env:
      CGO_ENABLED: "0"
```

Run with: `rr test`, `rr build`

## Task Arguments

Extra arguments are appended to single-command tasks. Flag-like args must come after `--`, because rr parses flags first:

```bash
rr test tests/test_api.py      # Runs: pytest -v tests/test_api.py
rr test -- -k "test_login"     # Runs: pytest -v -k test_login
```

Args are shell-quoted before they reach the remote shell, so `rr test -- -k "a or b"` stays one argument and globs/`$VARS` in args are not expanded.

Use an `{args}` placeholder to put args somewhere other than the end:

```yaml
tasks:
  test:
    run: set -o pipefail; pytest {args:-tests/} -n 4 | tail -20
```

- `{args}` - replaced by the args (empty if none)
- `{args:-default}` - replaced by the args, or `default` when none are given
- `{{args}}` - a literal `{args}`

A task whose `run` is a compound command (pipes, `&&`, `;`, redirections, `$()`, backticks) errors when given args without a placeholder, since appended args would land on the last command in the pipeline.

Args are only supported for tasks with a single `run` command. Multi-step tasks reject them.

## Task-Specific Requirements

Tasks can declare their own required tools:

```yaml
tasks:
  build:
    run: cargo build --release
    require: [cargo, rustc]

  lint:
    run: golangci-lint run
    require: [golangci-lint]
```

Requirements are merged: project + host + task.

## Multi-Step Tasks

```yaml
tasks:
  deploy:
    description: Build and deploy
    steps:
      - name: Build
        run: make build
      - name: Test
        run: make test
        on_fail: stop
      - name: Deploy
        run: ./deploy.sh
```

### Step Options

| Field | Default | Purpose |
|-------|---------|---------|
| `name` | `step N` | Display name |
| `run` | required | Command to execute |
| `on_fail` | `stop` | What to do on failure (`stop`, `continue`) |

### Step Progress Output

```
━━━ Step 1/3: Build ━━━
$ make build
[output...]
● Step 1/3: Build (2.3s)

━━━ Step 2/3: Test ━━━
$ make test
[output...]
● Step 2/3: Test (45.1s)
```

## Parallel Tasks

Run multiple tasks concurrently across available hosts:

```yaml
tasks:
  test-all:
    description: Run all tests in parallel
    parallel:
      - test
      - lint
      - vet
    fail_fast: false    # Continue even if one fails
    timeout: 10m

  quick-check:
    description: Fast verification
    parallel:
      - vet
      - lint
    fail_fast: true     # Stop on first failure
    max_parallel: 2     # Limit concurrency
```

Run with: `rr test-all`, `rr quick-check`

### Setup Phase (Once Per Host)

`setup` runs before a task's command, once per host. Use it for what isn't synced, such as `node_modules`:

```yaml
tasks:
  test:
    setup: "[ -f node_modules/.package-lock.json ] || npm ci"
    run: npx vitest run {args}
    shards: 6
```

It also runs before every filtered run, so it has to be quick when there's nothing to do. On a parallel task it runs before the subtasks:

```yaml
tasks:
  test-all:
    setup: pip install -r requirements.txt    # Runs once per host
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

**How it works:**
- Setup runs once per host, after file sync but before any subtasks or shards. If a host runs 3 of them, setup runs once, also when they run at the same time in different [slots](#hosts-with-slots). It runs again only if the host has to sync again mid-run, such as when another run synced over the directory
- Subtasks with their own `setup` run it after the parallel task's. The same `setup` and `env` on two subtasks runs once
- When setup fails, nothing that needs it runs on that host, and the result has the reason
- Works with both remote and local execution

**Common use cases:**
- Dependency installation (`uv sync`, `npm install`)
- Database migrations or resets
- Build artifacts needed by multiple tests
- Environment configuration

### Nested Parallel Tasks

Parallel tasks can reference other parallel tasks. `rr` automatically flattens the hierarchy:

```yaml
tasks:
  # Split test suites for parallelization
  opendata-1:
    run: pytest opendata --test-group 1
  opendata-2:
    run: pytest opendata --test-group 2
  opendata-3:
    run: pytest opendata --test-group 3

  backend-1:
    run: pytest backend --test-group 1
  backend-2:
    run: pytest backend --test-group 2

  frontend:
    run: npm test

  # Group by component
  test-opendata:
    parallel: [opendata-1, opendata-2, opendata-3]
  test-backend:
    parallel: [backend-1, backend-2]

  # Reference parallel tasks - expands to 6 tasks
  test:
    parallel: [test-opendata, test-backend, frontend]
```

Running `rr test` expands to: `opendata-1`, `opendata-2`, `opendata-3`, `backend-1`, `backend-2`, `frontend`

**Benefits:**
- Run `rr test-opendata` for just opendata splits
- Run `rr test` for everything
- Add splits to `test-opendata` and `test` automatically includes them
- Circular references are detected at config validation

Use `--dry-run` to see the expanded task list.

### Running Tasks Multiple Times (Flake Detection)

List the same task multiple times to run it concurrently across hosts:

```yaml
tasks:
  flake-test:
    description: Run tests 5x to detect flakiness
    parallel:
      - test
      - test
      - test
      - test
      - test
    fail_fast: false
```

Each instance runs independently and is shared out over the available hosts. This is useful for detecting flaky tests by running the same test suite multiple times in parallel.

For ad-hoc flake detection without config changes, use `--repeat` (on `rr run`, and on `run` and `steps` tasks without `depends`):

```bash
rr test --repeat 5           # Run test task 5x
rr test --repeat 20 a.test   # Repeat a filtered run
rr run --repeat 5 "pytest"   # Run raw command 5x
```

### Sharded Tasks

`shards: N` splits one suite over the hosts, with no subtasks to write:

```yaml
tasks:
  test:
    run: npx vitest run {args}
    shards: 6
  test-api:
    run: uv run pytest -p no:randomly --splits {shards} --group {shard} {args}   # Any runner without --shard=i/N
    shards: 4
  test-node:
    run: node --test --test-shard={shard}/{shards} {args}
    shards: 4
```

- `rr test` runs the whole suite as `--shard=1/6` to `--shard=6/6` on whichever hosts are free. Vitest, Jest, Playwright and Bun take that flag; rr puts it at `{args}`, or at the end. With an npm script, write `npm test -- {args}`: npm keeps options in front of the `--`, and rr refuses the task without it.
- `rr test src/cart.test.ts` is one command on one host. `--shards N` splits a filtered run too, and `--shards 1` runs the suite whole. `--local` runs it whole too. `--dry-run` shows the commands of any of these. Only a task with `shards:` has `--shards`.
- `shard_with_args: true` splits runs with args as well. Set it when the task's usual arguments don't pick tests, such as a browser or an environment. For a few files, add `--shards 1`: Vitest fails when there are more shards than files.
- The result event is a parallel task's: subtasks are named `test-1-of-6`, and `failures` lists the failed ones with their tests.
- Use about twice as many shards as hosts. Each pays the runner's startup time, so use fewer when that dominates.
- Shards on one host share its directory, at the same time if the host has [`slots`](#hosts-with-slots): put `{shard}` in the name of any report or output directory they write. `{shard}` and `{shards}` work in `pull:` too (`src` and `dest`).
- A `run` with `{shard}` or `{shards}` in it doesn't get `--shard=i/N` from rr. Write the option out.
- pytest-split needs the same test order in every shard. Keep `-p no:randomly` (or give every shard the same `--randomly-seed`): with pytest-randomly on, tests get skipped and every shard still passes.
- `go test` has no shard flag. Split by package with a parallel task instead.

### Parallel Task Options

| Field | Default | Purpose |
|-------|---------|---------|
| `parallel` | required | List of subtask names |
| `setup` | none | Command to run once per host before subtasks. Works on `run` and `steps` tasks too |
| `fail_fast` | `false` | Stop on first failure |
| `timeout` | none | Time limit for each subtask. Works on `run` and `steps` tasks too. A task it stops exits 124 |
| `max_parallel` | unlimited | Max concurrent tasks, over all hosts together |
| `exclusive` | `false` | Each subtask needs its host to itself. Works on every kind of task, and only matters on hosts with `slots`. One exclusive task in a `depends` chain makes the whole run exclusive |
| `exclusive_with_args` | `true` | `false` lets an exclusive task share its host when it gets args, which usually pick a few tests. Needs `exclusive: true`. With `depends` the args are ignored, so the run stays exclusive |
| `forward_args` | `false` | Forward CLI args to every subtask |
| `output` | `progress` | Output mode: `progress`, `stream`, `verbose`, or `quiet`. Any other value is a config error; on a non-parallel task it's ignored with a config warning |

Subtasks get the same environment and setup as single tasks. Env merges host `env`, then `defaults.env`, then the subtask's `env` (later wins). Host `setup_commands` and `defaults.setup` run after the `cd` into the project dir.

### Pulling files from subtasks

Put `pull:` on the subtasks that produce files, not on the parallel task (there it has no effect and draws a config warning):

```yaml
tasks:
  test-all:
    parallel: [test-unit, test-integration]
  test-unit:
    run: pytest tests/unit --junitxml=reports/unit.xml
    pull:
      - src: reports/unit.xml
        dest: ./artifacts
  test-integration:
    run: pytest tests/integration --junitxml=reports/integration.xml
    pull:
      - src: reports/integration.xml
        dest: ./artifacts
```

Each subtask's files are pulled as soon as it ends, pass or fail, before its host starts another subtask that could write to the same paths. They land in `<dest>/<name>_<index>/`, named like the subtask's log file: its name with `/ \ : * ? " < > |` replaced by `-`, then its position in the `parallel:` list (here `./artifacts/test-unit_0/unit.xml` and `./artifacts/test-integration_1/integration.xml`), so shards can't overwrite each other locally. A failed pull is reported (a `pull` `failed` event with `details.task`) and doesn't change the exit code. After a local run the files are copied from the project directory. Nothing more is pulled after Ctrl+C.

Subtasks that run on the same host share one remote directory, so they must write to distinct paths. Two subtasks both writing `reports/junit.xml` on one host can mix up: if the second writes nothing, its pull copies the first one's file.

### Forwarding Args to Subtasks

Parallel tasks reject extra args, flags included, unless `forward_args: true` is set. The error is `CONFIG_INVALID`, with a hint to set `forward_args: true` and pass flags after `--`:

```yaml
tasks:
  test-backend:
    parallel: [test-backend-api, test-backend-services]
    forward_args: true
  test-backend-api:
    run: pytest tests/api {args}
  test-backend-services:
    run: pytest tests/services {args}
```

`rr test-backend -- -k bond` runs both subtasks with `-k bond`. Subtasks that are compound commands need an `{args}` placeholder, and multi-step subtasks can't receive forwarded args. A filter that matches nothing in one subtask leaves it with zero tests (pytest exits 5); the result event lists those under `no_tests_tasks`. The shards of one task are judged together: when one of them ran a test, the empty ones aren't listed.

### Parallel Task Flags

| Flag | Purpose |
|------|---------|
| `--stream` | Real-time interleaved output with `[host:task]` prefixes |
| `--verbose` | Full output per task on completion |
| `--quiet` | Summary only |
| `--fail-fast` | Stop on first failure (overrides config) |
| `--max-parallel N` | Limit concurrent tasks, over all hosts together |
| `--exclusive` | One subtask at a time per host, with other runs kept off it. `--exclusive=false` overrides the config |
| `--no-logs` | Don't save output to log files |
| `--dry-run` | Show plan without executing |
| `--local` | Force local execution. With a `local: true` host, it's the one worker and runs every subtask, including ones pinned to other hosts (`--local` overrides `hosts:`); without one, subtasks run here one after another |
| `--host` / `--tag` | Restrict the host pool |
| `--exclude-host` | Leave a host out of this run (can be repeated) |

### Output Modes

These apply to `--pretty` mode. In the default structured mode, a parallel task prints nothing to stdout unless you pass `--stream` (prefixed live output) or `--verbose`, and reports everything in one result event on stderr (`total`, `passed`, `failed`, `skipped` (when nonzero), `log_dir`, and per-subtask `failures`).


- **progress** (default): Live status indicators with spinners
- **stream**: Real-time output with `[host:task]` prefixes
- **verbose**: Full output shown when each task completes
- **quiet**: Summary only at the end

```bash
rr test-all --stream    # See all output in real-time
rr test-all --dry-run   # Preview what would run
rr test-all --local     # Run on this machine (the local host, if configured)
```

### How Subtasks Are Shared Out

Each free host takes one subtask, runs it and comes back for the next, so fast hosts run more. A host takes subtasks pinned to it (`hosts:`) first, then the longest, going by earlier runs. It leaves a subtask to a host that would be done with it sooner. When every subtask left would be, it takes the one that would be done last. `--dry-run` shows the time expected on each host. List order doesn't matter, and there's no need to balance the list by hand: write more, smaller subtasks (or `shards: N`, about twice the number of hosts) and let rr place them. The result's `details.hosts` shows how many each host ran.

Between subtasks, runs from other directories that are waiting for the host go first (a `lock` `yielded` event). So a long gate doesn't block a teammate's or another agent's short run for more than one subtask. A single command holds its host, or its slot, until it ends.

### Hosts With Slots

A host with `slots: N` ([config.md](config.md#host-slots)) runs up to N subtasks of one run at once, 5 at most. Subtasks go to hosts with nothing to do first, and then fill free slots. Shards that used to run one after another on a host then overlap in one directory, so a tool that empties its output directory deletes another shard's files. Playwright empties `blob-report` and `test-results`:

```yaml
tasks:
  e2e:
    run: PLAYWRIGHT_BLOB_OUTPUT_DIR=blob-report/{shard} npx playwright test --reporter=blob --output=test-results/{shard} --shard={shard}/{shards} {args}
    shards: 8
    pull: ["blob-report/{shard}/"]
```

- Subtasks whose `pull:` paths could be the same files don't run together on a host, and rr warns when that held one back. Put `{shard}` before the first wildcard: `reports/{shard}/*.xml`, not `reports/*-{shard}.xml`.
- `$RR_SLOT` is the subtask's own slot. Use it for ports and databases.
- `--repeat` runs overlap too. Add `--exclusive` when a command can't run beside itself, or `exclusive: true` on the task. Repeats of a task with `pull:` take turns on a host, and nothing is pulled.

### Log Storage

Task output is saved to `~/.rr/logs/<task>-<timestamp>/`:
- One file per subtask
- `summary.json` with timing and results

Single-command runs (`rr run`, `rr exec`, single tasks) also log to `~/.rr/logs/<name>-<timestamp>/output.log`, reported as `details.log_file`. Manage with `rr logs` and `rr logs clean`.

## Commands a Task Replaces

`replaces:` lists the local commands a task stands in for. `rr hook`, run by Claude Code or Codex before each shell command, refuses those and names the rr command with the same arguments:

```yaml
tasks:
  test:
    run: npx vitest run {args}
    replaces: [vitest run, npm test]              # Anywhere in the project
  test-api:
    run: cd apps/api && uv run pytest {args}
    replaces: [{command: pytest, in: apps/api}]   # In one directory; path args are relative to it
```

- An entry matches commands that start with its words, with or without `npx`, `pnpm`, `yarn`, `timeout 60`, `env` and the like in front. The longest match wins.
- List `vitest run`, not `vitest`, which also covers `vitest list` and watch mode.
- Give the task a place for args (`{args}` in a compound command), or the agent is told it can only run all of it.

The hook goes in `.claude/settings.json` (Claude Code) and `.codex/hooks.json` (Codex):

```json
{"hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "rr hook", "timeout": 10}]}]}}
```

Test it: `echo '{"tool_name":"Bash","tool_input":{"command":"npx vitest run"}}' | rr hook` prints the rr command and exits 2. These runs aren't refused: `RR_LOCAL=1` in front (it covers the command and the rest of the line), a config file outside the project, `CI` set, no hosts configured, help and list flags, snapshot updates (`-u`), `--ui`, `--debug`, `--watch`, and anything rr can't parse.

## Host Restrictions

Restrict tasks to specific hosts:

```yaml
tasks:
  gpu-train:
    description: Train model on GPU
    run: python train.py
    hosts: [gpu-box]  # Only runs on gpu-box

  build:
    run: make build
    hosts: [fast, gpu-box]  # Multiple allowed hosts
```

`defaults.hosts` in `.rr.yaml` is the list for every task without its own `hosts:`. A task's own list replaces it, and `hosts: []` lifts it. It doesn't apply to `rr run` or `rr exec`.

rr picks only among a task's allowed hosts, and `--host` naming another host fails with `CONFIG_INVALID` before rr connects to it.

Restrictions also apply to subtasks inside parallel tasks: a restricted subtask only runs on its allowed hosts, and fails with the restriction named if none of them is available. `--host`/`--tag` that excludes every allowed host fails up front, for single tasks too (`CONFIG_INVALID`, naming the allowed hosts).

A restricted task never uses `local_fallback` unless its list names your local host: unreachable hosts fail with an `SSH_*` code naming them, and busy ones are waited for.

`--local` overrides restrictions, for single tasks and every parallel subtask: it runs them on this machine (the local host, if configured). To run a pinned task here, use `rr <task> --local`.

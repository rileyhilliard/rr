# Structured Output (Agent/CI Mode)

rr defaults to structured output. Phase events are emitted as JSON lines to stderr. Command stdout/stderr passes through undecorated to stdout/stderr. No flags needed.

Use `--pretty` / `-p` to opt into human-readable output with spinners and colors.

The `--machine` / `-m` flag is kept for backward compatibility but is now a no-op.

## Phase Events (stderr)

During `rr run`, `rr exec`, or `rr <task>`, phase events are emitted as JSON lines to stderr. The lock is taken before sync:

```json
{"type":"phase","phase":"connect","status":"started","ts":"2026-01-15T10:30:00Z"}
{"type":"phase","phase":"connect","status":"complete","host":"m4-mini","duration_s":0.5,"ts":"..."}
{"type":"phase","phase":"lock","status":"started","ts":"..."}
{"type":"phase","phase":"lock","status":"complete","host":"m4-mini","duration_s":0.1,"ts":"..."}
{"type":"phase","phase":"sync","status":"started","ts":"..."}
{"type":"phase","phase":"sync","status":"complete","host":"m4-mini","duration_s":2.1,"ts":"..."}
{"type":"phase","phase":"exec","status":"started","details":{"command":"make test"},"ts":"..."}
```

That's a run with one candidate host. With several, rr takes the lock while it connects, so a run on a remote host has no `lock` events of its own.

After the command finishes:
```json
{"type":"result","status":"success","exit_code":0,"host":"m4-mini","duration_s":12.3,"details":{"exec_duration_s":10.1,"log_file":"/home/me/.rr/logs/run-20260115-103000/output.log"},"ts":"..."}
```

`--no-phases` suppresses the `phase` events; the `result` event is always emitted.

### Waiting for a lock

When the host's lock is held, rr emits one `waiting` event before it waits, naming the holder:

```json
{"type":"phase","phase":"lock","status":"waiting","host":"dev","details":{"message":"Waiting up to 5m0s for the lock on dev: 'make test' held by me@laptop (pid 4242, started 1m0s ago, this machine)","holders":[{"host":"dev","user":"me","pid":4242,"command":"make test","age_s":60,"same_machine":true}],"wait_timeout_s":300}}
```

That's a single host (the only candidate, or picked with `--host`/`--tag`), which waits up to `lock.timeout`. With several hosts all locked, the same details come on a `connect` `waiting` event with no `host`, and rr cycles through the hosts for up to `lock.wait_timeout`. Either wait ends with the lock, a `LOCK_HELD` error on timeout, or `INTERRUPTED` (exit 130) if rr is stopped with Ctrl+C or SIGTERM. Waiting runs queue, and the one that has waited longest goes next. `rr ps` shows the queue.

On a host with `slots`, `holders` has an entry for every run there, each with the numbers of its slots in `held_slots`. `details.reason` says why this run can't join them, and `details.slots` how many slots the host has:

| `reason` | The run waits because |
|----------|-----------------------|
| `held` | One run has the whole host |
| `full` | Every slot is taken |
| `same_dir` | Another run uses its directory on the host, or one inside or around it. A free slot doesn't help. Run from a separate git worktree if the two should overlap |
| `slots_value` | The host is shared at another `slots` number than this machine has for it |
| `exclusive` | This run needs the whole host |
| `line` | A run ahead of it goes first |
| `lock_busy` | A process on the host has been changing the lock for too long. If the wait times out, the error names the process and its file |

With several hosts, `details.hosts[]` of the `connect` `waiting` event has the `host`, `reason` and `slots` of each one.

A parallel task emits the same `lock` `waiting` event, with `host`, once for each host whose lock it finds held, and waits up to `lock.timeout` (longer while another host of the run is at work, and up to an hour for a host this run already used and let others have). Events from different hosts can interleave, but each is one whole line. A host that no subtask may run on is never connected to or locked. A waiting host holds no subtask: the other hosts take them, and the run ends without the waiting host if they finish first. On timeout the host drops out of the run with a `lock` `warn` event (`host`, `details.message`). A subtask fails with `LOCK_HELD` in the result's `failures` only when no remaining host may run it. Ctrl+C or SIGTERM before any subtask has started ends the run with an `INTERRUPTED` error envelope and exit 130, as for a single run. Once any subtask has started, or has failed because its host was unreachable or its lock wait timed out, an interrupt gives a result event with exit 130 and `details.error` `INTERRUPTED`. The subtasks it cut off or kept from starting are in `failures`, also as `INTERRUPTED`.

A holder whose lock info can't be read has only `host`, with no `same_machine`: rr doesn't know where it runs.

The `message` shows at most the first 60 characters of a holder's command. `details.holders[].command` has all of it.

### A host that doesn't answer

A host can accept an SSH connection and then answer nothing: it's overloaded, or its disk hangs. rr gives each of its own short commands on a host 20 seconds. After 5 seconds it says which host it's waiting for, once per host and run:

```json
{"type":"phase","phase":"lock","status":"waiting","host":"mini","details":{"message":"'mini' hasn't answered for 5s. rr gives up on it after 20s."}}
```

After 20 seconds rr gives the host up and treats it like one that can't be reached. With several hosts the run goes on with the next one, after a `connect` `warn` event with the host and `details.error`. With one host it fails with `SSH_TIMEOUT` and a message that says the host stopped answering. Your own command has no such limit: it can run for hours without printing anything.

The `exec` event's `details.command` is the command that actually ran, after `{args}` substitution, appended task args, and path rewriting.

### Subtasks of a parallel run

A parallel, sharded or `--repeat` run emits one `exec` `started` event when its first subtask starts, then one event as each subtask ends:

```json
{"type":"phase","phase":"exec","status":"started","details":{"log_dir":"/home/me/.rr/logs/check-20260115-103000","total":3},"ts":"..."}
{"type":"phase","phase":"exec","status":"failed","host":"dev","duration_s":2.3,"exit_code":1,"details":{"task":"unit","log_file":"/home/me/.rr/logs/check-20260115-103000/unit_0.log","tests":[{"name":"cart > pays","file":"src/cart.test.ts:4","message":"AssertionError: expected 1 to be 2"}],"rerun":"rr unit src/cart.test.ts"},"ts":"..."}
{"type":"phase","phase":"exec","status":"complete","host":"mini","duration_s":75.1,"exit_code":0,"details":{"task":"e2e"},"ts":"..."}
```

A `failed` event says what failed, so you can start on a fix while the other subtasks run. It has the same fields as the subtask's entry in the result's `failures`: `tests`, or `output_tail` when rr couldn't parse the output, and `rerun` when there is one (see [Result Details](#result-details)). It lists at most 5 tests, with the number of others in `more_failures`. It also has `error` when rr stopped the subtask or it never started, and `details.piped_exit_code` when tests failed behind a pipe and `exit_code` is 0. Subtasks that never started are reported at the end of the run, except the ones `fail_fast` skipped: those are only in the result's `skipped`. With `--no-logs` there's no `log_dir` or `log_file`. Each subtask's log, `<subtask>_<index>.log` in `log_dir` (with `-` for characters like `:` and `/`), fills while the subtask runs, with the lines of stdout and stderr in the order they arrived.

### Where the command runs

The connect event says where the command runs and why:

| Situation | Connect event | `details.reason` | Result `details.fallback` |
|-----------|---------------|------------------|---------------------------|
| `--local` | `status: complete`, `host: local` (see below) | `local_flag` | none |
| Local mode: `.rr.yaml` enables `local_fallback` and lists no `host`/`hosts`, or `local_fallback` is on and no hosts are configured at all; no `--host`/`--tag` | `status: complete`, `host: local` (see below) | `local_mode` | none |
| No host reachable, `local_fallback` on | `status: warn`, `host: local` (see below), `details.local_fallback: true` | `hosts_unreachable` | `{reason}` |
| Every host locked, `local_fallback: always`, and the local host (if any) isn't busy | `status: warn`, `host: local` (see below), `details.local_fallback: true` | `all_hosts_locked` | `{reason, waited_s, holders}` |

The result of a `--local` or local-mode run carries the same value in `details.local_reason`; `details.fallback` appears only for runtime fallbacks, never alongside it. `--local` and local mode need no configured hosts. Transition note: rr binaries older than v0.27.0 report a `--local` run as a connect `warn` event with `reason: hosts_unreachable`. Treat that as `local_flag` when you passed `--local`.

Which `host` these runs report depends on whether the global config has a local host (`local: true`):

- **With a local host** (say `dev`), all four run on it, as `--host dev` would. The connect events (the fallback `warn` included) and the result say `host: "dev"`, a `lock` phase runs on `dev` (and can emit `lock` `waiting`), and the sync phase is skipped with `reason: in_place`. The run also gets `dev`'s `require:` checks, so it can fail with `DEPENDENCY_MISSING`. `details.reason`, `details.local_reason` and `details.fallback` still say why the run is here, so branch on those, not on `host == "local"`. A host can't be named `local`, so `host: "local"` always means the case below.
- **Without one**, they report `host: "local"`, take no lock, and skip sync with `reason: local`.

In a parallel run, a host that can't be used is dropped for the rest of the run, and the subtask it had or would have run next moves to another host. That emits one connect `warn` event with the `host`, `details.task` (absent when no subtask was left to move), `details.error` (`{code, message, suggestion}`), and `details.reason`:

| `details.reason` | Meaning |
|------------------|---------|
| `connect_failed` | The host was never reached |
| `connection_lost` | Its connection died during the run |
| `lock_failed` | The host can't create or write the lock |
| `not_answering` | It accepts SSH, but a command of rr's didn't come back within 20 seconds |
| `lock_lost` | Another run took over its lock |
| `sync_failed` | The project couldn't be synced to it |
| `missing_requirements` | It lacks a tool this subtask `require`s. Only this subtask moves; the host stays in the run |

These are informational: the run carries on, and a subtask fails only when no host is left for it. A subtask that was running when its connection dropped isn't moved, since it may have partly run. It fails with `Lost the connection before the command finished`. For a single `rr run` or task, that same error shows up as `details.error` on a failed result with `exit_code: -1`, and `log_file` still points at the partial output (tasks with `depends` don't write a run log, so they have no `log_file`).

A single run with several hosts passes over a host whose lock it can't take in the same way: a `connect` `warn` with the `host`, `details.message` and `details.error`, and no `details.reason`. A `connect` `warn` with only `details.message` is about something else, and the message says what: rr removed a lock whose holder is gone, or it can't keep the record of its logins and goes on without the limits below.

### Login limits

rr limits how often it logs in to a host from this machine, over all rr processes, so that a loop can't overload it:

- After 20 logins to a host within a minute, the next ones log in one every 3 seconds, in the order they came. A host with `slots` gets 20 for each slot, up to 100, and a shorter gap to match. The command then runs as usual. rr says so once per host, with a `connect` `waiting` event:

  ```json
  {"type":"phase","phase":"connect","status":"waiting","host":"mini-lan","details":{"message":"Waiting 3s before logging in to mini-lan: rr has logged in 20 times in the last minute. To run several commands on a host, join them in one 'rr run', which logs in once."}}
  ```

  `host` is the `ssh` entry here, not the host's name.
- When no command came back after two logins in a row, rr leaves the host alone for 30 seconds. Commands that need it fail at once with `SSH_TIMEOUT`, and the message says when rr tries again. Runs with other hosts go to those.
- `rr ps`, `rr status` and `rr monitor --once` are refused with `RATE_LIMITED` after 20 looks at a host within a minute.

### Config warnings

Config problems that don't stop a run are reported once per invocation as a `config` phase event, before any other event:

```json
{"type":"phase","phase":"config","status":"warn","details":{"file":".rr.yaml","key":"output","message":"The 'output' section has no effect and is no longer supported","suggestion":"Remove the 'output:' block from .rr.yaml. Use --pretty for human-readable output."}}
```

They cover unknown keys (usually typos), the removed `output:` section, the removed `defaults.host` global key, `pull:` on a parallel task, `setup:` on a task with only `depends`, and `output:` on a non-parallel task. The deprecated `--verbose` flag emits the same event shape with `details.flag: "--verbose"` instead of `file`/`key`.

## Phase Event Schema

| Field | Type | Description |
|-------|------|-------------|
| `type` | string | `"phase"` or `"result"` |
| `phase` | string | `"config"`, `"connect"`, `"sync"`, `"lock"`, `"exec"`, `"pull"` |
| `status` | string | Phase: `"started"`, `"complete"`, `"failed"`, `"skipped"`, `"warn"`, `"waiting"` (lock and connect), `"yielded"` (lock), `"info"` (exec: `details` has the `remote_cwd` or `path_rewrites` in use), plus `"pruned"`/`"invalidated"` for sync. Result: `"success"`, `"failed"`. It's `"failed"` when `exit_code` isn't 0, or when a pipe hid failed tests (`piped_exit_code`) |
| `host` | string | Host name (on complete/failed, lock `waiting` and `yielded`, and connect `warn`; on sync notices during parallel runs, the host that synced) |
| `duration_s` | float | Duration in seconds (on complete, on a subtask's failed, and on the result, where it's the elapsed time) |
| `exit_code` | int | Process exit code (on result, and when a subtask ends) |
| `error` | string | Error message (on failed) |
| `details` | object | Additional context (varies by phase) |
| `ts` | string | RFC3339 timestamp |

## Result Details

The `details` object on the result event can include:

| Key | Meaning |
|-----|---------|
| `exec_duration_s` | Time spent running the command |
| `timing` | Where the time went, in seconds: `{connect_s, queue_s, sync_s, setup_s, exec_s}`. `queue_s` is time spent waiting for other runs. For a parallel run, see below |
| `load` | How busy the host was while the command ran: `{cores, cpu_avg_pct, cpu_peak_pct, cpu_last_20s_pct, mem_peak_pct, samples}`. Percentages are of the whole machine, so one busy core of 10 is 10, and on a host with `slots` they include the other runs there. A low `cpu_last_20s_pct` next to a high average means the end of the run used few cores, often one long test file. rr samples every 5 seconds over the run's own connection, so a command under about 10 seconds has no `load`, and one under 25 has no `cpu_last_20s_pct`. `gaps` counts samples that failed. Not there for `--local` runs and fallbacks |
| `log_file` | Raw output log for this run |
| `summary` | `{passed, failed, skipped, errors}` from pytest, jest, vitest, go test, Playwright, `node --test` or `bun test` output. A command that runs several of them, or one several times, has the tests of all runs added up. `incomplete: true` means a run ended without its totals and rr had no lines per test to count instead, or a second run was cut off, or the log has another runner's report that the command doesn't name, so the counts can be too low |
| `failures` | `[{name, file, message}]`, `file` as `path:line` (only when tests failed). pytest names include the class and parameters, `TestCart::test_add[1]` |
| `rerun` | The command that runs only the failed files again, such as `rr test src/cart.test.ts`. It's there when rr is sure that it works: a task that takes arguments, runs one Vitest, Jest, Bun, pytest or Playwright command, and has at most 10 failed files. A failure's `file` is where it failed, which can be a fixture or a helper; `rerun` names the test's own file. Without it, build the command yourself from `failures` |
| `error` | `{code, message, cause, suggestion}` when rr stopped the task or it never started: its `timeout`, a failed `setup`, a lost connection, or another run that took the host over (`LOCK_HELD`) |
| `lock_lost` | `true` when another run took the host over while this one was using it, or someone ran `rr unlock`. Don't trust the outcome; run it again. A parallel run names the subtasks in `lock_lost_tasks`, ones that passed included |
| `no_tests` | `true` when the runner reported collecting zero tests, or a name filter matched none. `message` says what matched nothing, when rr can tell: "No tests ran: nothing matched 'src/cart.test.ts' -t 'typo'. Check the path and the filter." |
| `piped_exit_code` | `true` when the command pipes the runner's output and either no tests ran, or tests failed and `exit_code` is 0. The exit code comes from a later stage. Not set when the command has `pipefail` or handles the failure itself (`\|\| true`), or for a task with `depends:` |
| `hint` | Explanation for a failure that looks like a local-vs-remote path mistake |
| `local_reason` | `local_flag` or `local_mode` on a `--local` or local-mode run |
| `fallback` | `{reason}` when rr ran locally because no host was reachable (`hosts_unreachable`), or `{reason, waited_s, holders}` when every host was locked (`all_hosts_locked`; no `waited_s` when it didn't wait) |
| `path_rewrites` | Count of local absolute paths rewritten to remote paths |
| `remote_cwd` | Subdirectory (relative to the project root) the command ran in |
| `broken_pipe` | `true` when the stdout consumer closed early (e.g. `\| head`) |
| `slot`, `slots` | The slot the run had, from 0, and how many the host had (1 when it had the host to itself). Only on a host with `slots` above 1. The `lock` `complete` event has them too. In a parallel run they're on each subtask |

Parallel tasks emit a single result event with no `host`. `duration_s` is the elapsed time. `timing.exec_s` adds up subtasks that ran at the same time, so it can be longer. Its details hold `total`, `passed`, `failed`, `skipped` (subtasks that `fail_fast` kept from starting, included in `total` and omitted when zero), `summary` (the subtasks' tests added up, for the ones rr could parse), `hosts` (how many subtasks each host ran), `log_dir`, `failures` (per subtask: `task`, `host`, `exit_code`, `log_file`, `error` as `{code, message, cause, suggestion}` when rr hit an error running it, `rerun`, and either `tests`, the parsed failures as `[{name, file, message}]`, or `output_tail`), `no_tests: true` plus `no_tests_tasks` (the subtask names) when some subtasks collected nothing, and `piped_exit_code: true` plus `piped_exit_code_tasks` when a pipe hid failed tests in some. Those subtasks still count as `passed`, but `failures` has them and the run's `status` is `failed`. Shards that a filter left empty don't count as `no_tests` when another shard of the same task ran a test.

A parallel run's `timing` has the five numbers per host, and when each subtask started, counted from when rr started. The same object is in `summary.json` in the run's log directory:

```json
{"exec_s":61.2,"hosts":{"mini":{"connect_s":0.4,"queue_s":12.1,"sync_s":1.9,"setup_s":0,"exec_s":61.2}},"tasks":[{"task":"test-1-of-2","host":"mini","start_s":14.6,"exec_s":30.9,"estimate":{"exec_s":29.8,"source":"host","samples":4}},{"task":"test-2-of-2","host":"mini","start_s":45.6,"exec_s":30.3}]}
```

`estimate` is how long rr expected the subtask to take on that host when it scheduled the run. With `source: "host"` it comes from `samples` earlier runs there. With `source: "task"` the host has no runs of it yet, and it's the subtask's average over all hosts. It's missing when rr has no times for the subtask, and in runs with arguments. `--dry-run` prints the expected time for every host.

During a parallel run, sync notices (`invalidated`, `warn`, `pruned`) carry the top-level `host` that synced. A host syncs before its first subtask, and again only if another run synced over the directory in between. `setup` runs again with it. Subtask `pull:` runs as soon as that subtask ends, pass or fail, and emits `pull` phase events with `host` and `details.task`. A failed pull is a `pull` `failed` event, with `details.error` (the same shape as an error envelope's `error`), and doesn't change the exit code. Ctrl+C during a pull exits 130 with no result event.

A `lock` `yielded` event means other runs were waiting for that `host`, so they go first and this run takes the host back after them. `details.holders` has the ones that hold it now, and last the one that goes next, without `held_slots` until it has the host. A run that gives back one slot and keeps another emits nothing. Nothing is wrong and there's nothing to do.

## Informational Commands (JSON Envelope)

Commands like `doctor`, `status`, `ps`, `tasks`, `host list` emit a JSON envelope to stdout. When any command fails before (or instead of) running a command, the same envelope with `success: false` goes to stderr and rr exits 1. That includes `rr tasks` with an invalid config and an unknown command name:

```json
{
  "success": true,
  "data": { /* command-specific */ }
}
```

**Failure:**
```json
{
  "success": false,
  "error": {
    "code": "SSH_AUTH_FAILED",
    "message": "Couldn't connect to 'm1-mini' - tried: m1-lan",
    "cause": "probe m1-lan failed: authentication failed (ssh: handshake failed: ...)",
    "suggestion": "..."
  }
}
```

`cause`, when there is one, is what the system or tool underneath said, such as the line of a YAML error.

## Error Codes

| Code | Meaning | Action |
|------|---------|--------|
| `CONFIG_NOT_FOUND` | No `.rr.yaml`, or the `--config` file doesn't exist. Also a checkout nested in another one (a worktree under the main checkout) with no `.rr.yaml` of its own: the message names the outer `.rr.yaml` rr skipped | Run `rr init`, or for a nested checkout commit or copy `.rr.yaml` into it (see `suggestion`) |
| `CONFIG_INVALID` | Config or flag error (bad value, reserved task name, extra flags on a parallel task without `forward_args`) | Fix config, or follow `suggestion` |
| `HOST_NOT_FOUND` | A host name (`--host`, `rr unlock`, `rr provision`, `rr host remove`, `rr monitor`, or the project's `hosts:`) doesn't match a configured host | Check `rr host list` |
| `SSH_TIMEOUT` | The connection timed out, or the host accepted it and then stopped answering (the message says which) | Connection: check network/VPN. Stopped answering: the host is overloaded or hangs. Use another host, and don't log in to it over and over |
| `RATE_LIMITED` | `rr ps`, `rr status` and `rr monitor --once` on this machine have looked at a host 20 times within a minute, all agents together. Nothing was contacted. `details.retry_after_seconds` says when the next look is allowed | Don't loop. Follow hosts with `rr monitor --json --interval 5s --for 10m`, read `timing` and `load` in a run's result, or start the run and let it wait for a host |
| `SSH_AUTH_FAILED` | The host or its jump host rejected the key, or authentication didn't finish (an unanswered agent prompt) | Follow `suggestion`. If the host rejected the key: `rr setup <host>` |
| `SSH_HOST_KEY` | Host key unknown or changed | Unknown key: verify the fingerprint through a trusted channel, then `ssh -o StrictHostKeyChecking=accept-new <alias> exit`. Changed key: never auto-accept; verify the new fingerprint, then `ssh-keygen -R <host>` |
| `SSH_CONNECTION_FAILED` | Any other SSH connection error, or addresses that failed for different reasons (`cause` has each one) | Check host reachability |
| `RSYNC_FAILED` | File sync failed | Check disk space/permissions |
| `LOCK_HELD` | Another run held the host until the wait timed out, or took it over from this one ("Another run took over ...", "This run doesn't hold the lock ...") | `rr ps` shows who. Try again later, or `rr unlock <host>` if the holder is gone (`--slot N` on a host with `slots`, or every run there goes). After a takeover, just run it again |
| `LOCK_FAILED` | The host can't create or write the lock (`lock.dir` isn't writable, or the disk is full), and no other run holds it. Also when the disk fills up during a run: the next command doesn't start, because rr couldn't put it on record. From `rr unlock`: the lock is there but can't be removed | Don't wait or `rr unlock`. Fix permissions or disk space on the host, or set `lock.dir`. From `rr unlock`: fix permissions on the lock directory |
| `COMMAND_FAILED` | Remote command failed | Check command output |
| `DEPENDENCY_MISSING` | A required tool is missing: `rsync` on this machine, `ssh-copy-id` (for `rr setup`), or a `require:` tool (`Missing required tools: ...`) | `rr provision`, or install it |
| `INTERRUPTED` | rr was stopped (Ctrl+C, SIGTERM) while it waited for a lock, on one host or across several, and nothing ran. In the result of a parallel run: it was stopped before all subtasks were done. rr exits 130 | Don't retry on your own; the user stopped it |
| `UNKNOWN` | Unclassified error | Read `message` |

Codes are set where the error is created, never guessed from the message. Transition note: rr binaries older than v0.27.0 report missing required tools as `COMMAND_FAILED` with a message starting `Missing required tools`, and an unknown host as `CONFIG_NOT_FOUND` or `CONFIG_INVALID`. Treat `COMMAND_FAILED` + `Missing required tools` the same as `DEPENDENCY_MISSING`. Always read `message` and `suggestion`.

## Exit Code Contract

When the command runs, rr's exit code is the command's exit code (a parallel task exits 1 if any subtask failed, and 130 if Ctrl+C or SIGTERM stopped it). A command cut off by a dropped connection has `exit_code: -1` and `details.error`, and rr exits 255. A task stopped by its `timeout` has `exit_code: 124`, and one whose `setup` failed has setup's exit code, both with `details.error`. When rr fails before the command runs (config, SSH, lock, sync, requirements), it exits 1 and writes an error envelope to stderr instead of a result event. The exception is `INTERRUPTED`: stopped while waiting for a lock, rr exits 130, the same as Ctrl+C during the command. Check for a `"type":"result"` line to tell the two apart. When a pipe hid failed tests, `status` is `failed` but rr still exits with the command's 0.

`rr doctor` and `rr provision` are the exceptions: their envelope says `success: true` when the command itself ran, and the exit code has the verdict. `rr provision` exits 1 when a host can't be checked or an install fails (see each `error`). `rr doctor` exits 1 when any check fails and 0 when there are only warnings. `data.summary.fail` counts failures; `data.summary.all_clear` is true only when nothing failed or warned.

When no host answers, `rr ps` and `rr monitor --once --json` write one envelope to stdout, with `success: false`, the per-host `data` and the `error` (`SSH_TIMEOUT` when every host timed out, otherwise `SSH_CONNECTION_FAILED`), and exit 1.

`RATE_LIMITED` is written twice, as an envelope on stdout and as one line on stderr, so that you see it behind a pipe such as `| jq '.data.hosts[]'` too.

When `rr prune` leaves a host out, its one envelope on stdout has `success: false`, the per-host `data` and the `error`: `RSYNC_FAILED` when any host failed, `LOCK_HELD` when hosts were only busy. It exits 1, and the other hosts may have been pruned.

`rr unlock` can print two: per-host data on stdout with `success: true`, then an error envelope on stderr, with exit 1, when a lock couldn't be released.

## Non-Interactive Commands

For CI/automation, use flag-based commands:

```bash
# Add host without prompts
rr host add --name dev-box \
  --ssh "dev.local,dev-tailscale" \
  --dir '~/projects/${PROJECT}' \
  --tag fast \
  --env "DEBUG=1" --env "PATH=/custom/bin:$PATH" \
  --skip-probe

# Add this machine as a local host (runs in place, no SSH or sync)
rr host add --local --name dev --tag fast

# Initialize project without prompts
rr init --non-interactive --host dev-box
```

## Troubleshooting Decision Tree

```
1. Run: rr doctor
2. Parse JSON output:
   - .success false          -> Check .error.code (doctor couldn't run)
   - .data.summary.all_clear -> true means setup OK
   - otherwise read .data.categories[].results[] with status 2 (fail) or 1 (warn); 0 is pass
     (exit 1 means at least one check failed; warnings alone exit 0)

3. Based on error.code:

   CONFIG_NOT_FOUND naming a .rr.yaml above this checkout:
     -> This is a nested worktree without its own .rr.yaml
     -> Copy or commit .rr.yaml into it (the suggestion has the cp command)
     -> rr setup returns the same error here and writes nothing

   CONFIG_NOT_FOUND (any other):
     -> Run: rr setup (writes .rr.yaml for the detected stack and lists what's left)
     -> Or: rr init --non-interactive --host <host>

   SSH_TIMEOUT:
     -> Message says the host stopped answering: use another host, tell the user
     -> Otherwise check the network: ping <hostname>

   SSH_AUTH_FAILED:
     -> Follow suggestion first
     -> Key rejected: rr setup <hostname>  (needs a terminal)
     -> Or: ssh-copy-id <hostname>

   SSH_HOST_KEY:
     -> Verify the fingerprint through a trusted channel (see the table)
     -> New host: ssh -o StrictHostKeyChecking=accept-new <hostname> exit

   LOCK_HELD:
     -> Run: rr ps (shows who holds each host and who is waiting)
     -> Holder is a live run: retry the original command later
     -> Holder is gone: rr unlock <host>, then retry. Not rr unlock --all, which
        frees live runs too. On a host with slots, add --slot N for that run only
     -> Host has free slots: details.reason of the waiting event says what's in the way

   LOCK_FAILED (from any command but rr unlock):
     -> No other run holds the lock; don't wait or run rr unlock
     -> Fix permissions or disk space on the host (message has its own error), or set lock.dir

   INTERRUPTED:
     -> The user stopped rr; don't retry

   DEPENDENCY_MISSING (or COMMAND_FAILED with "Missing required tools" on older rr):
     -> Run: rr provision --yes
     -> Or install manually; rr run/exec also accept --skip-requirements

   HOST_NOT_FOUND:
     -> Run: rr host list, then fix the name
```

## Parsing Phase Events

```bash
# Run command and capture phase events from stderr
rr run "make test" 2>events.jsonl

# Check result (stderr also carries the command's own stderr, so filter)
grep '"type":"result"' events.jsonl | jq '.exit_code'

# Get execution duration
grep '"type":"result"' events.jsonl | jq '.details.exec_duration_s'
```

## When to Use rr vs Local Execution

```text
IF .rr.yaml exists AND rr status shows healthy hosts:
  -> Use rr for tests, builds, remote commands

IF no .rr.yaml OR all hosts unhealthy:
  -> Check local_fallback (never / on-unreachable / always)
  -> on-unreachable or always: rr runs locally when no host is reachable
     (always also falls back when every host is locked: right away, or after
     lock.wait_timeout when one of the holders was started from this machine)
  -> never: run commands locally yourself
```

For the most current flag and command details, run `rr --help` or `rr <command> --help`.

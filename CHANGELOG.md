# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Fixed

- The JSON of `rr prune` has `success: false` and the error when a host was busy or failed, in one document on stdout. It said `success: true` and exited 1, with the error only on stderr. Thanks @uuapi. (#391)

## [0.33.0] - 2027-01-02

### Added

- `--exclude-host <name>` leaves a host out of one run, for `rr run`, `rr exec` and every kind of task. Repeat it for more hosts. rr doesn't connect to an excluded host, wait for its lock or fall back to it, and `--dry-run` lists the excluded hosts. (#362)
- Parallel runs learn how long each subtask takes on each host, and give it to the host that would be done with it first. A slower host still takes what's left when it has nothing else to do. `--dry-run` shows the time expected on each host, and `details.timing.tasks` has the `estimate` rr went by. (#364)
- `slots: N` on a host in `~/.rr/config.yaml` lets N runs use it at once. Runs from different git worktrees no longer wait for each other there, and the subtasks and shards of one run fill free slots, at most 5 on a host. The default is still one run at a time. Two runs that use the same directory on the host take turns. Update rr on every machine that shares a host before you set it. [Running several things on one host](docs/configuration.md#running-several-things-on-one-host) has the details, including what to change in tasks whose shards now overlap. (#388)
- `RR_SLOT` and `RR_SLOTS` in the environment of every command, for ports, databases and temp directories that two runs can't share, and for dividing the cores. They win over an `env:` entry of the same name. (#388)
- `exclusive: true` on a task, or `--exclusive` on one run, waits until the host is empty and keeps other runs off it. `--exclusive=false` overrides the task. With `exclusive_with_args: false` the whole suite has the host alone, and a run with arguments, which usually picks a few tests, shares it. (#388)
- `{shard}` and `{shards}` work in `pull:`, so each shard can have a report of its own. (#388)
- `rr ps` lists every run on a host in `holders`, with `slots` and `free_slots`. `rr monitor` shows the slots in use and each run. Results and `lock` events have `slot` and `slots` on a host with more than one. (#388)
- `rr unlock <host> --slot N` releases one run. Without `--slot` it still releases the whole host. (#388)
- `rr doctor` warns when `lock.enabled: false` turns a host's `slots` off. (#388)
- `rr host add --slots N` sets the number, and `rr host list` shows it. `rr tasks`, a task's `--help` and the `--dry-run` of a parallel or sharded task show what runs exclusively. (#388)

### Changed

- A host with `slots` can be logged in to 20 times a minute for each slot, up to 100, before rr spreads logins out. Commands that wait for their login now go in the order they came, and the message says how many are ahead. (#388)
- `--repeat` honors a task's `max_parallel`. (#388)
- A parallel run that lets a host go and comes back to it syncs and runs `setup` again only if another run synced to the directory in between. (#388)
- `logs.keep_runs` keeps every run that ended less than an hour ago, so the `log_file` in a result is still there when several runs finish together. (#388)

### Fixed

- Canceling an SSH login while the agent signs a key could report a closed socket instead of cancellation.
- Log cleanup deleted folders that weren't rr's when `logs.dir` held other things and a folder was named like a log, such as `backup-20250101-120000`. This could happen after any run. Cleanup now also checks that the folder holds only what a run leaves there. `rr logs clean --older` refuses a value like `1oopsd`, which it read as one day, and an empty one, which ran the normal cleanup. (#379)
- `rr sync`, `rr pull` and the sync of a run waited without end for a host that froze or dropped off the network. rr now gives up when the host hasn't answered for about a minute. Slow transfers and deletions aren't cut off. (#380)
- On a `local: true` host, a killed rr could free the host while one of its commands was still running. That happened when it ran several `depends` tasks in parallel, because the lock had a record of only one. (#388)
- A command that the host couldn't put on record, because its disk was full for example, ran anyway. Another run could then start on top of it. It fails with `LOCK_FAILED` now and doesn't start. (#388)
- With `lock.stale: 0`, `rr monitor` showed a host as free once its run had been silent for 30 minutes, while `rr ps` and the next run still counted it as busy. (#388)
- A `--config` meant for the command, as in `rr test -- --config other.yaml`, also decided which file rr took its tasks from. rr now looks only at what comes before the `--`. (#388)
- With `sync.worktree_isolation: false`, or a host `dir` without `${PROJECT}`, a run could test another checkout's version of a file when both had the same size and modification time. A sync that follows one from another checkout now compares checksums. So does the first sync to each directory after the update, since an older rr may have left such a file there. (#388)
- When rr couldn't write the file on the host that says which checkout was synced, it went on. The next run could then test another checkout's files, and cleanup could delete the directory. The sync fails with `RSYNC_FAILED` now, before it changes anything. (#388)
- `rr ps` called a host free when its settings in `~/.rr/config.yaml` were ones that no run accepts. It fails with `CONFIG_INVALID` now, like the run. (#388)
- After a run on this machine, `pull:` could copy the wrong file when its path had a symlink followed by `..`, and found nothing in a project directory with `[` in its name. (#388)
- `pull:` wrote to the wrong directory when its `dest` had a symlink followed by `..`. (#388)
- A task's `--help` shows where its arguments really go: into `{args}`, or with `depends` only when `--skip-deps` is passed. (#388)
- Ctrl+C while rr was getting the lock of a `local: true` host could still start the command. (#388)

## [0.32.2] - 2026-12-30

### Fixed

- Ctrl+C or SIGTERM during a file transfer stops rsync, frees the host and exits 130, for `rr sync`, `rr pull` and every kind of run. A SIGTERM that only rr got used to leave rsync running, and `rr sync` left the host locked. (#373)
- With `lock.enabled: false`, the cleanup after a sync could delete a directory that another run was using. A sync cleans up only while it holds the host's lock now. Without locking, run `rr prune` when nothing else uses the host. (#374)
- `rr host remove` deleted the host's directory while another run was using it. It takes the host's lock first now. If the host is busy, it leaves the files and says where they are.
- Log cleanup could delete the log of a run that was still going, so its result had no `summary` or `failures`. Ten short `rr run` commands beside a long one were enough. A run keeps its log until it ends. The runs beside it need this version too. `logs.max_size_mb` counts only finished logs now. (#372)

## [0.32.1] - 2026-12-30

### Fixed

- A relative `--config` path ran tasks on a `local: true` host in the wrong directory: the home directory for `--config .rr.yaml`, the one above it for `--config ../.rr.yaml`. The project root is now the config's directory, as with an absolute path. (#358)

## [0.32.0] - 2026-12-29

### Breaking Changes

The upgrade steps are in [docs/MIGRATION.md](docs/MIGRATION.md).

- `rr status` calls a host healthy only when it answers a command, and says whether it's `free`, `busy`, `not_answering` or `unreachable`. `selected` is the first free host, or the first busy one. It used to be the first that accepted a connection. (#359)
- When no host answers, `rr ps` and `rr monitor --once --json` write one JSON document to stdout, with the hosts and the error. They wrote `success: true` there, or nothing, and the error to stderr. (#359)
- `rr ps`, `rr status` and `rr monitor --once` fail with `RATE_LIMITED` after 20 looks at a host in a minute, and name what to use instead. A loop around `rr monitor --once` had hung a shared host.
- `rr monitor` without a terminal is an error that names the JSON forms. It used to try to draw the dashboard.
- A subtask's log has stdout and stderr in the order they arrived, also after the subtask has ended.

### Added

- `rr monitor --json` follows the hosts and writes a JSON line with CPU, RAM and who holds each host every `--interval`, for as long as `--for` says. It logs in to each host once, where a loop around `rr monitor --once` logs in every time.
- `details.timing` in every result: seconds spent connecting, waiting for other runs, syncing, in `setup` and in the command. A parallel run has them per host, plus when each subtask started. It's in `summary.json` too. (#360)
- `details.load` in the result: average and peak CPU, CPU during the last 20 seconds, and peak memory of the host while the command ran. Parallel runs have it per subtask, in `timing.tasks`. (#360)
- `details.rerun`: the command that runs only the failed test files again, such as `rr test src/cart.test.ts`. It's left out when rr isn't sure that it works. (#365)
- `shard_with_args: true` on a task with `shards:` splits runs with arguments too. `--dry-run` of a run that args keep whole says how to split it. (#371)
- `incomplete: true` in `details.summary` when the test counts can be too low. (#367)

### Changed

- The `exec` `failed` event of a subtask has its failed tests with file, line and message, or the end of its output. They used to come only with the result, after the last subtask. (#361)
- rr logs in to a host once per connection. It used to try all of the host's `ssh:` entries at the same time, so a host with a LAN and a VPN address got two logins for each run. The next entry gets its turn when one fails or shows nothing for half a second.
- rr limits how often it logs in to a host, over all rr commands on a machine. After 20 logins in a minute, the next ones are 3 seconds apart. A host that didn't answer two logins in a row is left alone for 30 seconds.
- A group of parallel dependencies runs at most 7 at once on an SSH host. It was 8. The CPU and memory samples need an SSH session too.
- Messages about a held lock show at most 60 characters of the holder's command. `details.holders` has the whole command. (#365)

### Fixed

- A run hung for good on a host that accepted SSH but didn't answer. rr now gives each of its own commands on a host 20 seconds, names the host after 5, and goes on with the next host or fails with `SSH_TIMEOUT`. (#370)
- A parallel run that was done never printed its result when a host stopped answering during the cleanup. A second Ctrl+C now ends a parallel run at once, as it does a single one. (#366)
- A command that ran several test runners, or one of them twice, reported only one run's counts and failures. All of them are added up now. (#367)
- A name filter that matches nothing is reported as `no_tests` for `go test -run`, `pytest -k` and `-m`, and `jest -t` too, and the result says in words what matched nothing. (#365)
- A Jest failure had no file or line, and a Jest run with skipped tests had no counts.
- An empty shard of a filtered run was reported as `no_tests` although another shard ran the tests.

## [0.31.4] - 2026-12-29

Update rr on every machine that shares your hosts. The lock fixes below only hold between runs that have them.

### Added

- `lock_lost: true` in the result of a run that lost its host to another run while it was using it, with a `lock` `warn` event. If the command failed, `details.error` says so with `LOCK_HELD`. Parallel runs name the subtasks in `lock_lost_tasks`. The run used to report `success`, or a failure that looked like the command's own.

### Changed

- After Ctrl+C, a command that's still cleaning up keeps the host locked until it's done. If another run is waiting, the cleanup gets about 90 seconds. After that the waiting run stops it.
- `lock.stale` has to be at least `1m`, or `0` for never. A run refreshes its lock every 30 seconds, so a shorter value let others take a host that was in use. A `.rr.yaml` with a lower one is a config error now.
- Ctrl+C on a parallel, sharded or `--repeat` run exits 130 with `INTERRUPTED`. If subtasks were already running, it was exit 1 with `UNKNOWN: context canceled`.
- A group of parallel dependencies runs at most 8 at once on an SSH host. With 10 or more, the SSH connection had no session left to refresh the lock.

### Fixed

- A run could start on a host while an earlier run's command was still going there. That happened when the earlier rr froze or its machine slept for longer than `lock.stale`, when rr was killed and its command ignored SIGTERM, and after Ctrl+C during a slow cleanup. The next run now waits for the command, or stops it, before it starts. rsync transfers count too.
- A run whose lock was taken over can't start more commands or syncs on that host.
- A parallel run gave up on a host that stayed locked for longer than `lock.timeout`, even with work left for it. It keeps waiting now for as long as its other hosts are working.
- A run that was killed while waiting for a host kept its place in line, and the host sat idle for up to 20 seconds. Other runs on the same machine skip it at once.
- A run stopped refreshing its lock after three failed attempts in a row.
- `rr unlock` said `no lock held` for a stale lock and left it there. It said that too when the host turned its command away.

## [0.31.3] - 2026-12-28

### Added

- A parallel, sharded or `--repeat` run reports each subtask when it ends, with an `exec` `complete` or `failed` event. A failed one names its log. The run used to say nothing until the last subtask was done.
- The log of a parallel subtask fills while it runs. It used to be written at the end of the run.

### Changed

- pytest failures are named the way pytest takes them on the command line, with the class and parameters: `TestCart::test_add[1]`.
- When a command pipes its output and exits 0 although tests failed, as `pytest | tail` does, the result has `status: failed`, the failed tests and `piped_exit_code: true`, and `--pretty` prints a warning. That goes for each subtask of a parallel run too. rr's exit code is still the command's. The task examples in the docs had this problem and start with `set -o pipefail;` now.

### Fixed

- pytest failures were missing from the result when the test was in a class, had parameters, or failed in a fixture or on import. The one listed before a missing one could get its message and line. Every failed test and error is listed now, with the line that failed in the test's file.
- A pytest run of a minute or more had no test counts in the result.
- With `-v` or subtests, some pytest counts were wrong or missing. Several pytest runs in one command are added up now.
- `piped_exit_code` was set for any pipe in a command with no tests, also when the runner's output didn't go through it.
- A parallel subtask stopped by its `timeout` was reported as `UNKNOWN`, "context deadline exceeded". It's `COMMAND_FAILED` with the task and its timeout now, as in a single run.

## [0.31.2] - 2026-12-28

Update rr on every machine that shares your hosts. The lock fixes below only hold between runs that have them.

### Changed

- When `fail_fast` ends a parallel or sharded run early, the subtasks that never ran are counted as `skipped`, and `total` includes them. The run used to report only the ones that had finished. `--pretty` says how many didn't run. (#300)
- `sync.invalidations` rejects a directory that isn't inside the project, like `""`, `.` or `../other`, as a config error.

### Fixed

- An rr that was killed within about a second of its command starting left that command running on the host. The host now stops it in that case too. If rr is gone before the command has started, it doesn't start. This needs a `ps` on the host that lists parent processes. (#351)
- `configs/schema.json` rejected settings that rr accepts and missed others, so editors flagged working `.rr.yaml` files. It covers every setting now, and a test compares it with the config rr reads. (#352)
- Two runs that found the same abandoned lock could both take the host. Only one gets it now.
- A machine whose clock was ahead of the host's could take over a lock that was still in use. A lock's age is measured by the host's clock now, unless the host has no working `stat`.
- `rr sync` didn't keep its lock fresh, so another run could take the host during a sync longer than `lock.stale`.
- A run that lost its lock, for example because the machine slept, could delete the next run's lock when it finished, and kept refreshing it until then.
- An `invalidations` entry like `""` or `../other` made a sync delete the whole remote project, or a directory next to it.

## [0.31.1] - 2026-12-28

### Added

- `defaults.hosts` in `.rr.yaml` is the `hosts:` list for every task that has none of its own, so keeping most tasks off a small machine takes one line. A task's own list replaces it, and `hosts: []` lifts it. `rr run` and `rr exec` don't use it.

### Changed

- With several hosts that are all busy, a run waits up to 5 minutes for one to free up. It used to give up after 1 minute, which is shorter than many test shards. The default of `lock.wait_timeout` is `5m` now, the same as `lock.timeout`. A `.rr.yaml` that sets it to more than zero keeps its own value, and that includes the `1m` that `rr init` and `rr setup` used to write. With `local_fallback: always`, a run whose hosts are held from this machine also waits up to 5 minutes before it falls back, where falling back is allowed.

### Fixed

- The `LOCK_HELD` error for several busy hosts no longer suggests `rr unlock --all`, which would free hosts that other runs are using. It points to `rr ps` and `lock.wait_timeout`.
- `rr <task> --repeat` ignored the task's `hosts:` and could run it on any of the project's hosts. It now stays on the task's hosts, and `--host` outside them is refused.
- `--repeat`, on a task or on `rr run`, skipped the `require:` check, so a missing tool looked like a failed test. It's reported as `DEPENDENCY_MISSING` now.
- The docs' pytest-split example lost tests in projects that use pytest-randomly: each shard shuffled the suite its own way, some tests never ran, and every shard passed. If you copied it, add `-p no:randomly` to the command.
- The docs said a host's `shell` applies to tasks. It only applies to `rr run` and `rr exec`, and tasks don't read `~/.bashrc` or `~/.zshrc` either. Set up a task's `PATH` with the host's `setup_commands` or `env`.
- `--help` for `rr status`, `rr monitor`, `rr host list`, `rr host remove` and `rr unlock --all` described things these commands don't do. `rr host remove` now says that it also deletes the host's remote directory.

## [0.31.0] - 2026-12-28

### Breaking Changes

Each of these has upgrade steps in [docs/MIGRATION.md](docs/MIGRATION.md).

- `ps`, `locks` and `hook` are rr commands now, so a task can't have one of those names.
- A lock directory the host can't create, write or remove is reported as `LOCK_FAILED`. It used to be `LOCK_HELD`, which now only means that another run holds the lock.
- A failed connection returns `SSH_TIMEOUT`, `SSH_AUTH_FAILED` or `SSH_HOST_KEY` when that's the reason, as the docs said. `rr run`, `rr exec` and `rr sync` used to return `SSH_CONNECTION_FAILED` for all of them. (#349)
- `rr provision` exits 1 when it can't check a host or an install fails. (#349)
- A sync removes more from the host than before: see "Hosts clean up after themselves" below.
- `setup:` on a `run` or `steps` task runs now. It used to be ignored, with a warning.
- `rr prune` takes each host's lock. A busy host is skipped and reported, and the command exits 1. The entries in its JSON have a reason, source and last sync.

### Added

- `shards: N` on a task splits its test suite over your hosts, with no subtasks to write. `rr test` runs N commands on whichever hosts are free, and `rr test path/to/file` stays one command on one host. rr adds `--shard=i/N`, which Vitest, Jest, Playwright and Bun understand, and other runners can use `{shard}` and `{shards}`. On such a task, `--shards N` splits a run with arguments too, and `--dry-run` shows the commands.
- `rr hook` sends coding agents to rr. List the local commands a task stands in for under `replaces:`, add `rr hook` as a `PreToolUse` hook in Claude Code or Codex, and an agent that types `npx vitest run a.test.ts` is given `rr test a.test.ts` instead. `RR_LOCAL=1` in front of a command runs it and the rest of its line locally. It lets through anything it can't read.
- `setup:` works on `run` and `steps` tasks. It runs before the task, once per host however many shards run there, so a host can install dependencies first. `rr setup` writes one for Node projects.
- `rr <task> --repeat N` takes the task's arguments, so you can repeat one flaky test file.
- `rr ps` (or `rr locks`) shows who holds each host, since when, and which runs are waiting, in order. It changes nothing on the hosts.
- Hosts clean up after themselves. After a sync, rr removes the directories next to the project's own that nothing needs: ones synced from this machine whose local directory is gone, and ones no sync or `rr exec` has used for 14 days. A directory that several checkouts or machines sync to only goes once it's idle. Before, it only removed this project's deleted worktrees. `defaults.prune_idle_days` in `~/.rr/config.yaml` sets the limit, and `sync.prune_worktrees: false` keeps a project's directories. Directories are deleted in the background, so a sync doesn't wait for a large `node_modules`.
- A parallel run shares its hosts. After each subtask, runs from other directories that are waiting for the host go first, so a short test run waits for one subtask instead of a whole suite. The run emits a `lock` `yielded` event and takes the host back after them. A host with nothing left to do is released right away.
- The result of a parallel or sharded run has `details.hosts`, the number of subtasks each host ran, and `details.summary`, the tests of all subtasks added up. `--pretty` prints both counts.
- JSON errors have a `cause` when the system or a tool underneath gave one, such as the line of a YAML error.
- Playwright, `node --test` and `bun test` runs report counts, failures and `no_tests` in the result, as pytest, Jest, Vitest and `go test` runs do. They're recognized through `npm test` and `bun run test` too.
- A run that waits for a host records its command and directory in the queue, and a host's lock records the directory of the run that holds it.

### Changed

- Parallel subtasks start longest first, going by earlier runs, so a slow one no longer starts last and holds up the run. A host takes the subtasks pinned to it before the ones any host can run. The times are kept in `~/.rr/history`.
- A subtask's `pull:` runs as soon as that subtask ends, while its host is still locked. It used to run after the whole task, when another run could already have replaced the files.
- Parallel tasks check `require` for each subtask. A host that's missing a tool only loses the subtasks that need it.
- When a parallel subtask moves to another host, `details.reason` can also be `lock_failed`, `lock_lost`, `sync_failed` or `missing_requirements`. These used to be reported as a connection problem or not at all.
- `rr setup` suggests `shards`, `replaces` and `rr hook` when the project doesn't use them yet, and its guide has a section on coding agents. It fails when the project's `.rr.yaml` is invalid.
- A run with `--passWithNoTests` that finds no tests reports `no_tests`. The exit code doesn't change.

### Fixed

Parallel runs and locking:

- In a parallel task, a host locked by another run took a subtask and held it until its lock freed, so the whole run waited for that host while others sat idle. A host now takes its lock before it takes a subtask. It joins if the lock frees in time, and the run ends without it if the other hosts finish first. `--pretty` prints who holds the lock. (#320)
- A parallel host that hit `lock.timeout` failed the subtask it held, and could keep taking and failing more. It now drops out with a `lock` `warn` event and leaves the queue to the other hosts. Subtasks fail with `LOCK_HELD` only when no other host may run them.
- Ctrl+C during a parallel run left out the subtasks that hadn't started. They're now in `details.failures` as `INTERRUPTED`.
- `rr run --repeat` ran at the project root even from a subdirectory or with `--cwd`. It now uses the directory a single run would. `--pull`, `--pull-dest`, `--tail` and `--probe-timeout` had no effect with `--repeat`, and are refused now. (#313)
- `--repeat` runs waited for a locked host without saying so. They now emit the same `lock` and re-queue events as parallel tasks, and exit 130 on Ctrl+C before anything has started.
- A lock directory that couldn't be created (not writable, disk full) looked like a lock held by an unknown run, so rr waited for all of `lock.timeout`. It now fails right away with the host's own message. With several hosts, that host is skipped with a warning. (#304)
- If a machine slept past `lock.stale` while it held a host, another run could take the lock, and the first run removed that lock when it woke up. rr now leaves a lock that names another run alone.
- `--stream` printed a task's output only once the task had ended. It now prints each line as it arrives. (#301)
- `--pull` and `pull:` released the lock before copying, so a waiting run could sync over the files being pulled. The lock is now held until the pull ends. Pulls also compare contents, so a file that changed without a new size or time is no longer skipped. (#290)
- A task with dependencies exits 130 when it's interrupted.
- A full disk on the host while a parallel run named its next subtask in the lock left that lock empty, and the run couldn't release it.

Sync:

- A host `dir` of `~`, `/` or a parent of the login user's home directory made sync delete everything there that wasn't in the project, `~/.ssh` included. rr now refuses to sync there, and refuses a `dir` containing characters the remote shell would expand. `rr host remove` makes the same check before it deletes anything. (#310)
- `rr sync` from a subdirectory replaced the whole remote project with that subdirectory. It now syncs the project root. (#289)
- Outside git, `${PROJECT}` was the name of the current directory, so runs from two projects' `src/` directories overwrote each other. It's now the name of the directory that holds `.rr.yaml`. (#316, #317)
- A `.gitignore` pattern such as `docs/build/` also kept `pkg/docs/build/` from being synced. Patterns with a slash are now tied to the `.gitignore`'s directory, as in git. (#302)
- A very long line of rsync output could stall a sync that held the lock. (#314)
- Cleanup removed the live worktree directories of a second clone of the same repository.
- A recreated container never cleaned up the worktree directories it had synced, because most slim images have no machine ID and the hostname changes. rr now keeps an ID in the clone for that case. (#287)

SSH:

- rr and rsync could reach different machines or users for one host. A user or port in the host's `ssh` entry now wins over `~/.ssh/config` for both, and `HostKeyAlias` is read. (#288, #299, #311)
- A remote command kept running after rr was killed or lost its connection. rr now stops the command and what it started, within about 3 seconds of the host noticing. (#235)
- A server that accepted the connection but never answered as SSH held rr forever. rr now gives up after `probe_timeout` and moves on to the next host. (#312)
- Parallel tasks ignored `probe_timeout` and always waited 5 seconds.
- `rr setup <host>` said to check that the host was up when the real cause was an unknown host key. It now shows the command that accepts the key, takes the name of a configured host, and says why a key copy failed. A warning printed by `ssh` no longer makes a working login look broken. (#349)

Monitor, logs, install:

- `rr monitor` showed a host as idle once its run was older than `lock.stale`, read macOS CPU too high, and could stop refreshing a host whose connection had dropped silently. (#298)
- `rr monitor` showed no GPU metrics on a host with several GPUs. It now combines them. (#259)
- With `--test-name-pattern`, `--test-skip-pattern` or `--test-only`, `node --test` counts each file without a selected test as a passing test. rr leaves those out of `summary`, and reports `no_tests` when nothing else ran.
- A failed `--repeat` run with `--pretty` suggested retrying tasks that don't exist, such as `rr test-1`.
- A failed pull reports its error in the event as an object with a code, like other errors, and includes what rsync said.
- `no_tests` was missing when a test-name filter was quoted (`npm test -- '-t' 'typo'`) and when Vitest or Jest, run through `npm test`, found no test files.
- `rr logs clean` and log retention could delete directories in `logs.dir` that rr hadn't created. (#303)
- `rr provision` printed installer output into its JSON, and `--pretty` said "All requirements satisfied" when it couldn't reach a host. (#349)
- The kubectl and AWS CLI installers downloaded a program for the wrong CPU on ARM Linux and Intel Macs. (#306)
- `rr update` failed with a permission error on Linux. On native Windows it failed after the download, and now says up front that it isn't supported. (#260, #305)
- The `go install` command that `rr update` suggests named a path with no program in it. (#315)
- `install.sh` exited 1 after a successful install. It also reads `RR_INSTALL_DIR` now, for installing somewhere other than `/usr/local/bin`.

### Security

- `rr update` and `install.sh` check the download against the release's `checksums.txt` and leave the installed rr alone if it doesn't match. (#305)

## [0.30.1] - 2026-12-28

### Changed

- Runs waiting for a busy host now queue, and the one that has waited longest goes next. Before, whichever run retried first got the lock, so a run could keep losing to newer ones until `lock.timeout`. This covers waits on one host and across several. rr 0.30 and older don't queue, so upgrade rr everywhere that shares a host.
- `timeout` on a `run` or `steps` task now stops it. It was read but ignored there, so a hung command held its host until someone noticed. The time starts when the command does, not while rr waits for a lock or syncs. The task exits 124 with the reason in `details.error`. `--repeat` applies it to each run. If you set `timeout` on such a task and it was too short, raise it.

### Fixed

- A remote command that ignored SIGINT kept running after its `timeout`, because closing an SSH session doesn't stop the command. rr now kills it.
- Ctrl+C on a remote command left its background processes running on the host. rr now stops them if the command exits within 3 seconds. A command that takes longer to clean up is left to finish, as before, and its background processes are left too.
- On a local host whose shell is zsh, Ctrl+C could cut off a command's cleanup when the command was part of a pipeline. In `pytest 2>&1 | tee test.log`, zsh exited when `tee` did, so rr took the run to be over and killed pytest during its teardown. zsh now waits for the whole pipeline, as other shells do.
- `--tag` picked the alphabetically first host with the tag and ignored the order of the project's `hosts:` list. It now takes the first tagged host in that order, as a run without `--tag` does.

### Changed

- Release binaries are built with Go 1.26.12, and building from source needs it. It fixes GO-2026-7049, GO-2026-7051 and GO-2026-7052 in `net/http`, which `rr update` reaches.

## [0.30.0] - 2026-11-14

### Added

- `--tty` on `rr run`, `rr exec` and single-host tasks runs the command on a remote terminal, the way `ssh -t` does, so `sudo` and other commands that prompt work. Run logs, `--tail` and test summaries still work. It's for people at a terminal: rr rejects it when stdin or stdout isn't one, with `--repeat`, on parallel tasks, on tasks with dependencies (unless `--skip-deps`), on `local: true` hosts and on Windows.
- rr reads `StrictHostKeyChecking`, `UserKnownHostsFile` and `GlobalKnownHostsFile` from `~/.ssh/config`, so hosts set up for `ssh` (a Lima VM's generated config, say) connect in rr too. `accept-new` records unknown keys, `no` skips the check, and `/etc/ssh/ssh_known_hosts` is now read when it exists. Host key errors name the files checked and give the `ssh-keygen -R` command for the right file and port. `--no-strict-host-key-checking` still wins.
- rr reads `IdentitiesOnly`: only the agent keys matching the host's `IdentityFile`s are offered, so an agent with many keys no longer uses up the server's `MaxAuthTries`. An `IdentityFile` can be the public key, with the private key in an agent such as 1Password, and agent-held certificates count for their key.

### Fixed

- A host's `IdentityFile` was never offered when the SSH agent was running but didn't hold that key. Agent keys and key files are now offered together, agent first.
- When a host's only alias fails to connect, the error keeps that connection's own advice (an untrusted or changed host key, an encrypted key) instead of generic network advice.
- Go test failures in the JSON result now include `file:line` and the failure message. Without `-v`, a second failing test no longer gets the first one's message, and parallel tests no longer take each other's locations.

### Changed

- Release binaries are built with Go 1.26.11, and building from source needs it. govulncheck flags GO-2026-6859 in `net/http` for 1.26.10; it's an HTTP server crash that rr, which only makes HTTP requests for `rr update`, can't hit.

## [0.29.4] - 2026-11-03

### Fixed

- Two runs could hold the same host's lock at once, and run their commands at the same time, on hosts whose `mkdir` is uutils coreutils (the default on Ubuntu 26). rr takes the lock by creating `rr.lock/`, and uutils `mkdir` can report success to both of two runs that race to create it. A run now holds the lock only once it has also created `rr.lock/info.json` with the shell's noclobber redirect, which only one run can do. A run that loses waits for the lock as usual. Older rr versions on such a host can still race each other, so upgrade rr everywhere that shares a host.

### Security

- Release binaries are built with Go 1.26.10, which fixes ten standard-library advisories rr can reach (GO-2026-6603, GO-2026-6605, GO-2026-6607, GO-2026-6608, GO-2026-6610 to GO-2026-6613, GO-2026-6617 and GO-2026-6809) in `net/http`, `net/textproto`, `crypto/tls` and `crypto/x509`. Building from source now needs Go 1.26.10.

### Documentation

- The docs are published at [rr.steamfield.io](https://rr.steamfield.io).

## [0.29.3] - 2026-10-05

### Fixed

- `brew upgrade` and `brew cleanup` on Homebrew 7 warned "Calling `postflight` is deprecated! Use `postflight_steps` instead" and asked you to report it to the tap. The cask now removes the macOS quarantine attribute in a `postflight_steps` block. The rr binary is unchanged; the warning stops once you upgrade to this release.

## [0.29.2] - 2026-10-04

### Added

- `ProxyJump` in `~/.ssh/config`. rr connects through the jump host as OpenSSH does, by running `ssh -W` to it, including chains (`a,b`), `user@host:port`, `[v6]:port` and `ssh://` jump hosts, and `ProxyJump none`. rr starts that `ssh` without a shell, in batch mode and detached from the terminal, so a prompt from any jump host fails with `ssh`'s reason instead of waiting on an answer rr can't give. A `ProxyCommand` on the same host wins (OpenSSH uses whichever appears first in the file), and `ProxyCommand none` now turns a proxy off rather than being run as a command. rr used to warn that `ProxyJump` was unsupported (once per probe, so `rr monitor` repeated it on every refresh) and dial the target directly, which fails when the jump host is the only way in.

### Fixed

- A failure in a jump host or `ProxyCommand` was reported as the target's: "SSH handshake ... didn't go through. Try: ssh <host>" when the proxy failed after the first 100ms, or "Check the remote host is running SSH" when it timed out. It now says "Couldn't reach 'X' through jump host 'J'" (or "through its ProxyCommand"), with what `ssh` printed as the cause and advice to check the jump host, then the target from it. `rr status`, `rr doctor` and the connect progress show it as, for example, "hostname not found via jump host 'bastion'". When the jump host gets through and the target refuses the handshake or hangs up, the error is the target's.
- SSH suggestions printed a literal `<host>` or `<hostname>` placeholder; they now name the host.
- A target's host key missing from `~/.ssh/known_hosts` (`knownhosts: key is unknown`) was an unknown failure with "Something went wrong during SSH setup". It's now `SSH_HOST_KEY`, with the `ssh -o StrictHostKeyChecking=accept-new <host> exit` command to accept it.
- "host key mismatch ... server sent ecdsa-sha2-nistp256 key" for a host that `known_hosts` knows by another key type. `ssh` records only the key it negotiated (usually ed25519), and rr asked for ecdsa first, so a host accepted with `ssh -o StrictHostKeyChecking=accept-new <host> exit` failed in rr. rr now asks for the key types `known_hosts` has for the host, as OpenSSH does.
- With several project hosts, "Couldn't connect to any host" dropped each host's failure. It now keeps them as the cause, so the error says why each alias failed.

## [0.29.1] - 2026-10-04

### Added

- A config warning for `setup:` on a task that isn't parallel. rr only runs a task's `setup` before parallel subtasks, so on any other task it was silently skipped. The warning suggests chaining it into `run`, making it the first step, or moving it to `defaults.setup`.

### Changed

- `rr update` on a Homebrew install runs `brew upgrade --cask rileyhilliard/tap/rr` (`brew reinstall` with `--force`). It used to replace the binary inside `Caskroom/rr/<old version>/`, which left Homebrew recording the old version. If brew finishes without installing the release, rr says so instead of reporting success. If you already ran `rr update` on a Homebrew install, run `brew upgrade --cask rileyhilliard/tap/rr` once so Homebrew records the right version.

### Fixed

- `rr status` picked its "Selected" host at random when several were reachable, and listed every global host. It now lists the hosts in the order runs try them and selects the first reachable one:
  - with `hosts:` (or `host:`) in `.rr.yaml`, the project's hosts in that order (`scope: project`)
  - in local mode (`local_fallback` on and no hosts), this machine only (`scope: local`)
  - otherwise every global host alphabetically (`scope: global`)

  The JSON adds `scope`, and `hosts` is in preference order. A nested worktree without `.rr.yaml` still gets the global hosts instead of `CONFIG_NOT_FOUND`.

## [0.29.0] - 2026-10-04

Three changes can break scripts and agents: runs on this machine report the local host's name when one is configured, a checkout nested inside another no longer picks up the outer checkout's `.rr.yaml`, and `--local` now overrides a task's `hosts:` list. They're marked Breaking under Changed, and [MIGRATION.md](docs/MIGRATION.md) has the upgrade steps.

### Added

- **Local host (`local: true`)** - A host entry can now be the machine rr runs on, in rotation with the remote hosts instead of only as a fallback. Give it `local: true` and no `ssh` or `dir`. It's tried in host order, takes the same lock as any host (at `<lock.dir>/rr.lock` on this machine), gets a worker in parallel tasks, and works with `--host`, `--tag`, `rr status` (JSON lists it under `project.in_place_hosts`), `rr doctor` (including `--path` and `--requirements`), `rr monitor`, `rr unlock`, and `rr provision`. Commands get its `setup_commands`, `shell`, and `require` checks like a remote host, and tasks also get its `env`. Commands start in the home directory like an SSH session, and don't re-source `~/.bashrc`/`~/.zshrc`, so an activated virtualenv or `nvm use` stays in effect. It runs in place in the local project directory: nothing is synced or path-rewritten, the sync phase is skipped with `reason: in_place`, `rr prune` reports it skipped, and output files land in the checkout. `pull:` and `--pull` copy from the project directory to the destination, or report the pull skipped (`reason: same_dir`) when the destination is the project directory. `rr sync` and `rr pull` never pick it, and naming it with `--host` is a config error. Only one host can be local, `local: true` with `ssh` or `dir` fails validation, and so does `local: true` on Windows, since the host runs commands through `/bin/sh`. A project with no `hosts:` list uses every global host, so adding a local host puts this machine in the rotation of every such project.
- **`rr host add --local`** - Adds this machine as a local host without the wizard: `rr host add --local --name dev [--tag fast] [--env K=V]`. It can't be combined with `--ssh` or `--dir`, and it refuses a second local host, naming the one you have. The interactive `rr host add` first asks whether the host is this machine or a remote one, and `rr init` offers "This machine (local, run in place)" in its host list. Both offers appear only while no host is local, and the name prompt rejects `local` and names already in use so you can retype.
- **A local job keeps its host locked after rr is killed** - A local host's command runs in its own session, so when rr is SIGKILLed (a harness timeout, the OOM killer) the job keeps running in the checkout. The lock now records the job's process group (`job_pgid` in `info.json`), and while that group is alive the lock is neither reclaimed as a dead holder nor treated as stale, however old its heartbeat. The next run waits for the job instead of starting beside it. `rr monitor` counts such a lock as held.
- **`lock` `waiting` event** - A run that finds its host's lock held emits one `{"phase":"lock","status":"waiting","host":"dev",...}` event before it waits. `details` has `message` (whose lock it is and how long rr will wait), `holders` (`host`, `user`, `pid`, `command`, `age_s`, `same_machine`) and `wait_timeout_s`, the same shape as the `connect` `waiting` event of a load-balanced wait. With `--pretty` the lock spinner shows the same message.
- **`INTERRUPTED` error code, exit 130** - Ctrl+C or SIGTERM while rr waits for a lock now stops the wait, both on a single host and in the load-balanced wait across hosts. Nothing runs, the error envelope says `INTERRUPTED` ("Stopped waiting for the lock on dev"), and rr exits 130, the same code as Ctrl+C during the command. The wait used to ignore the signal. An interrupted load-balanced wait never falls back locally, even with `local_fallback: always`. Agents shouldn't retry it: the user stopped the run.

### Changed

- **Breaking for agents: `--local`, local mode and `local_fallback` run on the local host** - With a local host configured, these runs go through it as `--host` would, instead of running bare in your terminal:
  - Structured output names the host (e.g. `dev`) as `host` on the connect events, the fallback `warn` event and the result, instead of `local`. `details.reason`, `details.local_reason` and `details.fallback` are unchanged, so match on those to tell why a run was local, not on `host == "local"`.
  - A `lock` phase now runs on that host (waiting up to `lock.timeout`, with a `lock` `waiting` event), and sync is skipped with `reason: in_place` instead of `local`.
  - The command gets the host's `setup_commands`, `shell` and `require` checks (a missing tool is now `DEPENDENCY_MISSING`) and the project's `defaults.setup`; tasks also get the host's `env`. It runs in its own session with no terminal, and a task runs at the project root (`rr run` still keeps the directory you ran it from).
  - A parallel task with `--local` uses the local host as its one worker, and runs every subtask on it, including ones pinned to other hosts with `hosts:` (see the task `hosts:` entry below).
  - When every host is locked and the local host is busy, rr waits for a host and then fails instead of falling back locally, even with `local_fallback: always`, including when `hosts:` or `--tag` left the local host out of the run.

  Without a local host, these runs behave as before: no lock, host `local`, sync skipped as `local`, the command attached to your terminal.
- **Breaking: the `.rr.yaml` search stops at the git top level** - rr walked up past the checkout's root looking for `.rr.yaml`, so a worktree created inside the main checkout (for example under `.claude/worktrees/`) without its own `.rr.yaml` loaded the main checkout's. That made the main checkout the project root: a local host ran the main checkout's code, and a remote host synced it. The search now stops at the directory holding `.git` (a directory, or the file of a linked worktree or submodule), including when you run rr from that directory. If the nearest `.rr.yaml` above it sits inside an enclosing git checkout, rr fails with `CONFIG_NOT_FOUND` naming the file it skipped and suggesting you commit or copy it into this checkout; `rr doctor` fails its `config_file` check with the same message. Commands that only read hosts (`rr monitor`, `rr status`, `rr host list`, `rr unlock`) use your global hosts instead of failing. A `.rr.yaml` in a plain directory above your repos (say `~/code/.rr.yaml` over the repo `~/code/foo`) is now ignored, and the repo uses your global hosts. Before, rr ignored it from the repo's subdirectories but loaded it when run from the repo's top-level directory; if you relied on that, copy the file into each repo. A subdirectory of one checkout still finds that checkout's `.rr.yaml`, and outside git the search still stops at your home directory.
- **A host can't be named `local`** - That name is what structured output reports for a bare local run, so a host called `local` couldn't be told apart from one. Config validation now rejects it (`CONFIG_INVALID`) and suggests a name like `dev`.
- **The lock timeout names the host** - `Lock timeout after 5m0s - someone else is using this remote` is now `Lock timeout after 5m0s - another run is using m4-mini`, and the "couldn't write the lock info file" suggestion points at the lock dir on that host instead of "the remote". The code is still `LOCK_HELD`.
- **`rr doctor` skips the SSH and rsync checks when every host is local** - With only local hosts in scope, a missing SSH key, SSH agent or rsync can't affect a run, so the `ssh_key`, `ssh_agent` and `rsync_local` checks don't run. A project with no hosts in scope still gets them.
- **`rr setup <local host>` fails clearly** - It used to start SSH key setup and stall on a prompt. It now fails with `CONFIG_INVALID`: "'dev' is a local host; there's no SSH to set up".
- **Host names in `--pretty` output** - The task summary ("Task 'test' completed on ...") names the host instead of its SSH alias. The exit 126 and 137 hints say "the host" instead of "remote", a failed run on a local host suggests checking your local environment instead of remote logs, and `rr monitor --help` says "hosts", not "remote hosts".
- **A failed phase event's `error` is one line** - It held the pretty-printed error, with its `✗`, the underlying cause and the suggestion on separate lines. It's now the error's message; the error envelope after it still has `code`, `message` and `suggestion`.
- **Breaking: task `hosts:` decides where a task runs, and `--local` overrides it** - A single task's `hosts:` list was only checked after rr had picked and locked a host, so a load-balanced run could take a host the task doesn't allow (or wait out its lock) and then refuse. rr now picks only among the task's hosts. `--host` naming another host is refused (`CONFIG_INVALID`) before any lock wait, with a suggestion naming an allowed host. `--local` and local mode now override a task's `hosts:` (single tasks and every parallel subtask), as they already override the project's `hosts:` list: a shared `.rr.yaml` can't name each person's local host, so `rr <task> --local` is how a pinned task runs on this machine. Before, a pinned single task refused `--local`, and a parallel one refused it only when a local host was configured. `--tag` on a pinned task fails up front (`CONFIG_INVALID`, naming the task's hosts) when only hosts outside the list carry the tag, and a tag no host has lists every host's tags. A pinned task no longer falls back to this machine unless its `hosts:` list names the local host: unreachable hosts fail with `SSH_CONNECTION_FAILED` naming them, and busy ones are waited for. It used to fall back, could wait out a busy local host's `lock.timeout`, and then refuse.
- **`rr monitor --hosts` can name any configured host** - It only matched hosts in the project's `hosts:` list, so naming the local host (or any host the project leaves out) silently showed nothing for it. It now looks names up among all global hosts, and fails with `HOST_NOT_FOUND` naming any that aren't configured instead of dropping them.
- **Plainer failure advice** - A failed bare `--local` run no longer suggests `ssh local`, an interrupted lock wait says rr was stopped instead of `context canceled`, `rr doctor` in a nested checkout repeats the `cp` command from the config search, and a host named `local` gets the rename advice as its suggestion.
- **Pulls after local runs copy the files** - `pull:` and `--pull` used to do nothing after a `--local` or `local_fallback` run. They now copy from the project directory to the destination, the same as after a run on a local host, and report the pull phase skipped (`reason: same_dir`) when the destination is the project directory. Parallel subtasks run with `--local` get their own `<dest>/<name>_<index>/` copy.

### Fixed

- **A parallel subtask could run on a host whose lock rr didn't get** - When a parallel worker's first subtask timed out waiting for its host's lock, the worker's later subtasks skipped the lock and ran anyway. They now fail with the same lock error.
- **A finished run could delete the next run's lock** - A run releases its lock when the command finishes and again when it cleans up. If another run took the lock in between, the second release removed that run's lock. Release now happens once, and later updates to the lock's `info.json` are skipped. A release whose removal fails is retried by the next one, instead of leaving the lock until it goes stale.
- **A local fallback ran the unreachable host's setup** - When no host could be reached and rr fell back locally, the fallback kept the last host's config, so that remote machine's `setup_commands` and `env` ran on this one. A fallback now uses the local host's config when there is one, and no host config otherwise.
- **Stopping a bare local run** - Without a local host, `--local`, local mode and `local_fallback` commands only stopped when the terminal's Ctrl+C reached them. Cancelling rr (SIGTERM, or a parallel subtask's timeout) now interrupts the command and kills it 3 seconds later if it's still running. For `rr run` and single tasks, a Ctrl+C reaches the command once, from the terminal: rr doesn't send a second SIGINT or kill it, so pytest teardown and `docker compose` shut down cleanly. A command rr hasn't started yet when you press Ctrl+C isn't started. Parallel subtasks still get SIGINT from rr as well.
- **A reused process group id could hold a local host's lock** - After rr and its job were gone, a new process that got the job's pid kept the lock held until `rr unlock`. The lock now records the job's start time (`job_started` in `info.json`), and a group leader that started later isn't taken for the job.
- **Parallel lock waits were silent** - A parallel run waiting on a busy host now emits a `lock` `waiting` event naming the holder, once per host, as single runs do. Ctrl+C while every subtask is still waiting for a lock exits 130 with `INTERRUPTED` instead of exit 1.
- **Setup-file hints** - The hint for a missing setup file now reads bash 5 (`bash: line 1: <path>: No such file or directory`) and dash (`.: cannot open <path>`) errors, and a bare local run no longer blames `defaults.setup`, which it doesn't run.
- **`rr monitor` on a Mac took seconds per host** - `netstat -ib` resolved every interface address to a host name, which took about 5 seconds per call on some networks, and a snapshot calls it twice. The metrics command now uses `netstat -ibn`. The parsed counters are unchanged.

## [0.28.0] - 2026-09-28

### Changed

- **`${PROJECT}` for a repo with no remote, used from a linked worktree** - Without an `origin` remote the name came from `--show-toplevel`, which in a linked worktree is the worktree's own directory. With worktree isolation off every worktree got its own name, and two repos with same-named worktrees shared one. The name now comes from the main checkout. If this is your setup, the first run after upgrading syncs into a new remote dir, and the old one is left behind.

### Fixed

- **Vitest runs reported no failures and wrong counts** - The jest formatter only understood jest's output. A vitest run's summary (`Tests  1 failed | 468 passed (469)`) and failure blocks (`FAIL  file > suite > test`) matched nothing, and `✓` file lines were counted as tests. Vitest is now recognized from its `Test Files` summary, even when the command doesn't name it (`npm test`, `bun run test`). Counts come from the `Tests` line, and each entry under Failed Tests and Failed Suites becomes a failure with its `file:line` and message. A file that fails to load counts as an error. This also covers vitest workspaces, tests vitest groups under one shared error, and a log holding several runs (only the last run counts).
- **Colored test output wasn't parsed** - Runners color their output when the remote gives them a TTY, and the escape codes broke every pattern. The run log is now stripped of ANSI codes before parsing, and a parallel subtask's `output_tail` is plain text.
- **A vitest `-t` filter that matched nothing looked like a pass** - Vitest skips every test and exits 0. With a test-name filter (`-t`, `--testNamePattern`) and every test skipped, the result now carries `no_tests` and the warning, like `pytest -k typo`. A suite that skips everything on purpose, without a filter, is left alone.
- **Long failure messages lost the part that differs** - Messages were cut at 500 bytes from the front. Matchers that dump a value (a DOM node, a large object) put the difference at the end. Long messages now keep the start and the end, with the middle elided.
- **Requirement checks missed tools on the host's PATH** - The check ran a bare `command -v` over SSH, without the rc files, host `setup_commands`, or shell that every rr command gets. Tools those put on PATH (bun, node, uv under `$HOME`) were reported missing on hosts that have them. The check now runs the way a run does. A failing setup command or host shell is reported as that, with its stderr, instead of every tool showing as missing, and an rc-file alias no longer counts as the tool.
- **`rr <task> --repeat N` passed `{args}` through literally** - A task like `vitest run {args}` got the literal `{args}`, so every repeat failed. Placeholders now expand as for a run with no args (`{args:-x}` gives `x`).
- **`rr run` from an unsynced subdirectory ran at the root without saying so** - When the subdirectory isn't on the remote (excluded from sync), the run still falls back to the project root, but now prints a warning on stderr naming the directory. Stdout and the exit code are unchanged.

## [0.27.2] - 2026-09-23

### Changed

- **A parallel failure entry's `error` is an object** - `details.failures[].error` was the pretty-printed error text (`✗ Lost the connection...\n\n  wait: ...`). It's now the same `{code, message, suggestion}` object as `details.error` on a single run, so agents can branch on `code`.

### Fixed

- **Worktree dirs from this machine weren't pruned after macOS renamed it** - Pruning skips `<repo>@<worktree>` dirs synced from another machine, and it told machines apart by hostname. macOS changes the hostname per network (`MacBookAir-5625.lan`, later `macbookair.lan`), so this machine's own stale dirs looked foreign and piled up on the runners. The `.rr-source` marker now records `machine_id`, a hash of the hardware UUID (macOS) or `/etc/machine-id` (Linux), and pruning and the `source_mismatch` warning compare that. Markers written before this still fall back to the hostname until the dir is synced again.
- **A task with `depends` or `steps` printed its stage or step display to stdout in structured mode** - The `━━━ Stage 1/2 ━━━` and `━━━ Step 1/2 ━━━` headers and completion lines went to stdout mixed into the commands' output. They now print only with `--pretty`, and structured stdout carries only the commands' own output.
- **A stolen lock was reported twice as plain text** - When rr took over a lock held by a dead rr process on this machine, it printed a log line and a `Warning:` line to stderr, breaking the JSON-only stderr in structured mode. The lock package no longer prints. The notice is one `lock` `warn` event with `host` and `details.message` (single runs, `rr sync`, and each parallel host), or one warning line with `--pretty`.
- **Spinners and progress bars animated into pipes and files** - With stdout not a terminal (`rr update | cat`, an agent capturing output), `rr update` and pretty-mode syncs wrote every animation frame. They now print only the final status line.

## [0.27.1] - 2026-09-23

### Fixed

- **`rr run` kept running after a failed `cd` or setup when the command had a `;`** - v0.27.0 grouped task commands so `;`, `||` and `&` stay inside them, but `rr run` builds its command separately and missed that. `rr run --cwd missing 'a; b'` skipped `a`, ran `b` at the project root, and reported success. The command, host `setup_commands`, and `defaults.setup` are now grouped the same way, so a failed `--cwd`, setup, or cd fails the whole run.
- **A dropped connection failed the parallel subtasks still waiting for that host** - When a host's connection died mid-run (a network drop, or the laptop sleeping), its worker kept the dead connection, and the next subtasks it took failed in microseconds with `Couldn't create an SSH session`. The worker now checks the connection before each subtask, giving up after 5 seconds if the host doesn't answer. If it's dead, the host is dropped for the rest of the run and the subtask moves to another host. If no host is left, the remaining subtasks fail with `all hosts unavailable`.
- **A command cut off by a dropped connection reported no cause** - It came back as `exit_code: -1` with no error. It now carries `Lost the connection before the command finished`: in `details.error` on the result of a single `rr run` or task (including one with `depends`), with `log_file` still set on runs that write a log, and in the failure entry of a parallel subtask. A command that exits 0 but whose output rr couldn't write locally (a full disk under `rr run ... > file`) used to report the same bare `-1`; it now fails with `COMMAND_FAILED` and says so.
- **Structured parallel runs printed the re-queue warning to stdout** - `⚠ <host> unavailable, re-queuing <task>` went to stdout as plain text, mixed into the subtasks' output. In the default and `quiet` output modes, structured runs now print nothing to stdout themselves and report the re-queue as a connect `warn` event with `details.task`, `details.error`, and `details.reason`: `connection_lost` or `connect_failed`. `--pretty` still prints the warning.

## [0.27.0] - 2026-09-23

Fixes for the bugs found while auditing the docs against the code. Several change what scripts and agents see, so read Breaking Changes and [MIGRATION.md](docs/MIGRATION.md) before upgrading.

### Breaking Changes

- **`rr doctor` exits 1 when a check fails** - It exited 0 whatever it found. Now it exits 1 on any failed check and 0 when there are only warnings, in both structured and `--pretty` modes. The envelope still says `success: true` (doctor ran), with the verdict in `data.summary.all_clear`. Checks were regraded first so only real blockers fail (see Changed).
- **Error codes are set where errors are created** - The public code used to be guessed from the message text, and it guessed wrong. A missing `.rr.yaml` or `--config` file is now `CONFIG_NOT_FOUND` (was `CONFIG_INVALID`), an unknown host name is `HOST_NOT_FOUND` (was `CONFIG_INVALID` or `CONFIG_NOT_FOUND`), and a missing local or remote rsync, a missing `ssh-copy-id`, or missing required tools is `DEPENDENCY_MISSING` (was `RSYNC_FAILED`, `SSH_CONNECTION_FAILED`, or `COMMAND_FAILED`).
- **The `-v` shorthand is gone** - The global `-v`/`--verbose` flag did nothing, and `-v` silently swallowed task arguments: `rr test -v` never passed `-v` to the task. `rr test -v` now fails with `CONFIG_INVALID` and a hint to use `rr test -- -v`, which passes `-v` through. `--verbose` still parses but is hidden and emits a `config` warn event; use `RR_DEBUG=1` for debug logs.
- **Host, task, and env names are case-sensitive** - Config keys were lowercased on load (see Fixed). They are now kept as written, so anything that relied on the lowercased form breaks: a project listing `hosts: [mybox]` for a global host `MyBox`, `rr build` for a task `Build`, or a command reading `$foo` for `env: {FOO: ...}`. Match the case used in the config.
- **`pull`, `logs`, and `provision` are reserved task names** - Tasks with those names already collided with the built-in commands. The error names the task and suggests a rename.
- **`rr tasks` validates the project config** - An invalid `.rr.yaml` now fails `rr tasks` with a non-zero exit and an error envelope on stderr, the same error `rr <task>` gives. It used to write error envelopes to stdout. A project with no hosts configured still lists its tasks.
- **Local runs report why they're local** - `--local` and local mode now emit a normal connect `complete` event with `host: "local"` and `details.reason` set to `local_flag` or `local_mode`, and the result carries the same value in `details.local_reason`. This covers `rr run --repeat` and parallel tasks too. They used to emit a connect `warn` event with `reason: hosts_unreachable`, which was wrong for those runs. Real fallbacks still warn, with `hosts_unreachable` or `all_hosts_locked`.

### Added

- **Config warnings** - Unknown keys, the removed `output:` section, the legacy `defaults.host`, `pull:` on a parallel task, and `output:` on a non-parallel task are reported instead of silently ignored. Each is emitted once per invocation: a `config` phase event with `status: "warn"` and `details.file`, `key`, `message`, and `suggestion` in structured mode, or a styled warning with `--pretty`. Configs that loaded before still load.
- **Subtask `pull:` works in parallel tasks** - It was accepted and never ran. After every subtask finishes, pass or fail, each subtask's files are pulled one at a time into `<dest>/<name>_<index>/`, the subtask's log file name without `.log` (`test:unit` at position 0 lands in `test-unit_0/`), from the host it ran on. Structured mode emits `pull` phase events with `details.task`. A failed pull is reported without changing the exit code. Nothing is pulled for local runs or after Ctrl+C. Subtasks that run on the same host share one remote directory, so they must write to distinct paths.
- **Parallel runs report sync notices** - Workers now sync through the same path as single runs, so lockfile invalidation, provenance warnings, and worktree pruning happen on parallel runs, and structured mode emits the same `sync` events (`invalidated`, `warn`, `pruned`) with a top-level `host` field.
- **The `--pretty` failure block shows for named tasks** - Single tasks now get the parsed test-failure block that `rr run` prints. Both it and the JSON `details.summary`/`details.failures` come from one parse of the run log.
- `rr doctor --requirements` checks that rsync is installed on each host.

### Changed

- **README and docs rewritten** - The README leads with running agents' test suites on dedicated hosts, and `docs/` was checked against the code: wrong defaults, missing commands and flags, and features that didn't exist are corrected.
- **Doctor grades checks by whether a run would fail** - A missing SSH agent, a missing default key file, or no `.rr.yaml` is a warning. A missing requirement is a failure, because `rr run` fails on it too. An unreachable host fails only when no host in scope is reachable and `local_fallback` wouldn't take over; otherwise it's a warning.
- **Doctor checks the project's hosts** - Inside a project, host checks cover only the hosts a run would use, not every global host. Outside a project they still cover every global host.
- **Doctor connects the way `rr run` does** - `--path` and `--requirements` race every SSH alias instead of dialing only the first, and an unreachable host is reported once, on its `host_<name>` check. Requirement suggestions point to `rr provision`, and checks whose fix did nothing no longer claim to be fixable.
- **Parallel subtasks get the same env and setup as single tasks** - Env merges host `env`, then `defaults.env`, then the task's `env` (later wins), and host `setup_commands` plus `defaults.setup` run after the `cd` into the project directory. Subtasks used to get only the task's `env` and the host's setup commands, run before the `cd`. Env values go through one command builder for single and parallel runs, local and remote: values are double-quoted, so `$HOME` and `$PATH` expand the same way everywhere (`PATH: "$HOME/.local/bin:$PATH"` used to arrive literally in parallel subtasks, local and remote), backticks and double quotes are literal, `\$` writes a literal dollar sign, the contents of `$(...)` run exactly as written, and exports are sorted by name. Env is exported after setup commands on every path, so local parallel setup commands no longer see it.
- The stale-lock default is 90s everywhere: the internal `DefaultConfig()` said 3m, and `rr init` now writes `stale: 90s`.
- Task `output` values are validated (`progress`, `stream`, `verbose`, `quiet`), including on parallel tasks.
- The missing-tools error suggests `--skip-requirements` only for `rr run` and `rr exec`; named tasks point to `rr provision` or the project's `require:` list.

### Fixed

- **Lockfile invalidation never deletes a directory it couldn't check** - When `stat` failed on an existing remote dir, its age was read as 0, so any newer lockfile triggered `rm -rf` on it. A stat failure now fails the sync with an error naming the dir, and deletes nothing.
- **A failed `cd` or setup step stops the task** - When a task had env vars, the command was joined to the setup chain with `;`, so it ran even if the `cd` into the project directory or a setup command failed: in the wrong directory, without its env, often exiting 0. A `||` inside a setup command or the task command could skip past a failure the same way. Each part is now its own group in one `&&` chain, so any failure stops the task with a non-zero exit.
- **Env vars are validated** - Host `env`, `defaults.env`, and task `env` keys must be valid shell variable names (letters, digits, underscores, not starting with a digit), and values can't contain an unclosed `${` or `$(`. Either problem fails validation with `CONFIG_INVALID` naming the key, where it used to break the command with a shell parse error. Keys are inserted unquoted into the remote `export`, so an invalid one either broke the command or changed what it ran.
- **Env var names keep their case** - Config keys were lowercased on load, so `env: {FOO: bar}` exported `foo=bar`. This hit host `env`, `defaults.env`, and task `env` (including parallel subtasks). Task and host names were lowercased too (`rr Build` wasn't found, and a project listing host `MyBox` got `HOST_NOT_FOUND`), and names containing a dot were split apart, so a task `test.unit` was dropped with an unknown-key warning. Keys are now kept exactly as written, and `rr host add` no longer rewrites `~/.rr/config.yaml` with lowercased keys. Unknown-key warnings name the key as written.
- **`rr doctor --pretty` says when it's only warnings** - The summary printed the failure symbol and "N issues found" even when every issue was a warning and doctor exited 0. It now reads "N failures found", "N warnings found" (with the warning symbol), or "N failures and M warnings found", and the failure symbol shows only when doctor exits 1.
- **Shell completions are current** - The packaged completions in `completions/` still offered `-v`/`--verbose` and were missing `prune`, `pull`, and other commands. They're regenerated, and `scripts/generate-completions.sh` now runs rr from an empty temp dir so a project's tasks never end up in them.
- **`--local` works with no hosts configured** - It failed with `CONFIG_INVALID: No hosts configured`. Project `local_fallback` with no `hosts:` listed now runs locally as documented (it was unreachable), and load-balanced runs fall back locally when every host is unreachable, setting `details.fallback` with `reason: hosts_unreachable`.
- **The exec event shows the command that ran** - A task using `{args}` reported the unexpanded `run:` string (`echo hi {args}`) in its exec event. The event, failure hints, and outcome parsing now use the command after arg rewriting.
- **Parallel tasks without `forward_args` reject flags with the `--` hint** - They failed with a bare cobra error. The error is `CONFIG_INVALID` and says to set `forward_args: true` and put task flags after `--`.
- An unknown command writes an error envelope to stderr in structured mode instead of plain text. When a task isn't registered because the config is missing or invalid, the envelope carries that config error (`CONFIG_NOT_FOUND`, `CONFIG_INVALID`); otherwise it's `COMMAND_FAILED`. Outside a project the config error keeps its code, and a near miss of a built-in command adds "Did you mean: X?" to its suggestion.
- The remote `cd` for parallel subtasks is quoted, so a remote dir with spaces or shell metacharacters works.
- Lockfile invalidation runs inside sync for every caller, including `rr sync` and parallel runs, and skips remote directories that don't exist, which stops the spurious "Invalidating stale node_modules/" notice when nothing was installed.
- **`rr sync` follows the output contract** - It drew spinners and printed its summary to stdout in every mode. Structured mode now emits `connect`, `lock`, and `sync` phase events on stderr and a final `result` event (`details.dry_run`), and leaves stdout empty. `rr sync --dry-run` lists what it would transfer and delete: in `details.transfer` and `details.delete`, or under "Would transfer:" and "Would delete:" with `--pretty`. It used to show nothing.
- **`--repeat` emits a result event** - Its sync notices also arrive as `sync` events instead of plain text on stdout. `rr run --repeat` and `rr <task> --repeat` printed the pretty summary in structured mode and no result. They now end with the same `result` event as parallel tasks (`total`, `passed`, `failed`, `failures`, `log_dir`, `no_tests`, `local_reason`).
- The `--pretty` parallel summary pointed a single failed subtask at a log file that doesn't exist; it now names the real `<name>_<index>.log`.

### Removed

- **The `output:` config section** - It was validated but never read, and accepted a `cargo` formatter that doesn't exist. It now produces a config warning; remove it from `.rr.yaml`.
- `rr doctor`'s never-wired remote checks (remote directory, write permission, stale lock). They quoted `~` so it didn't expand, measured staleness from lock start time, and suggested a flag that doesn't exist.

## [0.26.0] - 2026-09-06

Worktree remote directories now get cleaned up, and host-restricted subtasks are honored inside parallel groups.

### Added

- **`rr prune`** - Removes remote `<repo>@<worktree>` sync directories whose git worktree no longer exists locally. Worktree isolation gives every linked worktree its own remote copy (each with its own `node_modules`/`.venv`), and nothing reclaimed them, so a machine that churns through worktrees filled the remote disk. `--dry-run` lists candidates; `--host` targets one host; without flags it visits every project host.
- **`sync.prune_worktrees`** (default `true`) - Every sync prunes stale per-worktree directories on the host it just synced to, so the common case needs no command. Set `false` to keep them until `rr prune` is run. Pruning is best-effort: a failure warns and never fails a sync that succeeded.

### Security

- **`golang.org/x/crypto` 0.55.0 -> 0.56.0** - Fixes GO-2026-6354 and GO-2026-6355, two remote DoS advisories in `x/crypto/ssh` that rr reaches through `ssh.NewClientConn`. The fix requires Go 1.26, so the go directive moves to 1.26.8 and golangci-lint to 2.13.2.

### Changed

- `prune` joins the reserved task names, so a task can no longer shadow the new command.

### Fixed

- **Host-restricted subtasks are honored in parallel groups** - A subtask with `hosts:` was scheduled on any host in the pool; the restriction was only enforced for single-task runs. The scheduler now gives a worker to every host a restricted subtask needs, bounces a pinned task off workers that may not run it, and fails it with the restriction named when none of its hosts is available. `rr <parallel-task> --host`/`--tag` that excludes every host a subtask allows now fails up front instead of mid-run.

## [0.25.0] - 2026-07-30

Full product/architecture/performance round on `rr monitor`. Net: three inert config keys made functional, a metrics gap vs comparable tools closed, a scriptable snapshot mode, threshold alerts, large render speedups, and ~2,300 lines of dead code removed.

### Added

- **`rr monitor --once [--json]`** - One-shot fleet snapshot for scripts and agents. Double-samples delta-based sources (CPU%, network and disk rates) in a single SSH session, so the numbers are real on the first shot. `--json` emits a stable machine-readable document; without it you get a readable table.
- **New monitor metrics** - Disk usage (all platforms) and disk I/O rates (Linux), CPU temperature (Linux hwmon, package sensor preferred), per-core CPU heat strip (Linux), and uptime/OS/kernel in the detail header. macOS core count is no longer hardcoded to 0.
- **Threshold alerts** (`monitor.alerts`) - A metric crossing its critical threshold flashes the card border, adds a header badge, and rings the terminal bell; hysteresis (re-arm below warning) plus a per-host/metric cooldown prevent flapping. An optional `on_alert` hook runs locally with `RR_HOST`/`RR_METRIC`/`RR_VALUE` env vars (bounded at 10s) for wiring desktop notifications.
- **Visualization** - Up to 4 grid columns on wide terminals; terminals 40+ rows tall get taller card graphs and top-3 processes per card; Peak/Avg stats under detail CPU/GPU graphs; `p` cycles process sort (CPU/MEM/PID) in detail view; first Linux CPU sample shows "warming up" instead of a bogus 0%.

### Changed

- **Monitor render path is much faster** - Per-color style caching plus run-length merging of same-color spans: sparklines ~30x faster, gradient bars ~148x, full dashboard frame ~2.9x with ~10x fewer allocations. Card bodies are cached per host and only re-rendered when that host reports new data.
- **Half the SSH traffic per tick** - The lock check is folded into the batched metrics command: 2 sessions per host per tick instead of 4.
- **`rr run`/`exec` race SSH aliases in parallel** - The monitor pool's parallel dial-with-preference strategy moved to `internal/host/dial.go` and now backs the host selector too: aliases are tried concurrently (earlier entries preferred within a 500ms grace window) instead of stacking serial timeouts, and a total failure aggregates every alias error into one actionable message.
- **Monitor default interval standardized at 1s** - This was already the effective default via the flag; the config default now matches.
- Monitor docs (ARCHITECTURE.md, configuration.md, package docs) rewritten to match shipped behavior; documented-but-nonexistent flags/config removed (`--no-gpu`, `metrics:`, `gpu_timeout`, `gpu_temp`).

### Fixed

- **`monitor.interval`, `monitor.exclude`, and `monitor.thresholds` now work** - All three were documented and validated but never applied. Thresholds drive both header and graph coloring; `--hosts` wins over `exclude` on conflict. `monitor.timeout` parse errors now surface at config load instead of silently falling back.
- **Context-cancel leak in the collection loop** - Overlapping refresh rounds (e.g. pressing `r` mid-collection) now cancel independently instead of orphaning the earlier round's timer.
- Selection highlight no longer lags one data tick behind when moving between cards.
- rr's own metrics batch no longer appears in the top-processes list; header says "1 host" when it means one; a process's CPU% color accounts for core count (155% on a 10-core box isn't "critical").

### Removed

- Dead `internal/monitor/parsers/` subpackage (~1,300 lines, zero importers, a diverged duplicate of the live inline parsers), the legacy non-streaming collect path, five unused sparkline renderers, and the vestigial "slow" host status.

## [0.24.0] - 2026-07-30

### Breaking Changes

- **`rr run`/`rr exec` now run in the subdirectory you invoked them from.** Previously every ad-hoc command executed at the project root regardless of your shell's location. This matches what every other tool does (`make`, `pytest`, `npm test` all use your cwd) and is what "minimal surprise" requires, but commands written against the old behavior change meaning:

  ```bash
  cd backend
  rr run "make"                     # now needs backend/Makefile, not the root one
  rr run "cat ../README.md"         # root-relative paths need ../
  rr run --cwd . "make"             # explicit: restores the old behavior
  ```

  Note this cuts both ways: the old behavior silently ran a *different* Makefile than `cd backend && make` would locally. When a relative path fails, the `hint` detail names the directory it ran in and the fix. Named tasks are unaffected: `rr test` means the same thing from every directory.

### Added

- **Zero-test runs are called out** - A test run that collected nothing no longer looks identical to a clean suite: `details.no_tests` is set in the result envelope and pretty mode prints a warning. Exit codes are unchanged, so legitimate zero-test commands (`pytest --collect-only`, `go test -run NoMatch`, `jest --passWithNoTests`) keep working. Requires positive evidence in the output (a matched `no tests ran` / `collected 0 items` / `Tests no tests` line), never inference from the command string alone. Covers `rr run`/`rr exec`/tasks; parallel runs set `details.no_tests: true` and list the subtasks that collected nothing in `details.no_tests_tasks`.
- **`details.remote_cwd`** reports the subdirectory a command ran in (see Breaking Changes above), for both remote and local execution, so `local_fallback` can't make one command mean two things. The `cd` is soft: a directory that wasn't synced falls back to the project root rather than failing.
- **Relative-path failure hints** - When a relative path fails because it resolved from a different directory than you expected, the `hint` detail names both directories and the fix (the corrected path, or which `--cwd` to pass or drop). Only fires when the path actually exists in one location and not the other, so a genuine typo doesn't get an invented explanation.
- **Pipe-swallowed exit codes are flagged** - A piped zero-test run sets `details.piped_exit_code` and the warning points at the cause: without `pipefail` the shell reports the last stage's status, so a failing runner exits 0. Enable propagation per host with `shell: "bash -o pipefail -c"` (bash, not sh: dash lacks `pipefail`). rr does not inject `pipefail` itself, since `cmd | grep -q pattern` tolerates upstream failure on purpose.

### Fixed

- **Jest/vitest runs get a test summary** - `JestFormatter` implemented neither `GetTestCounts` nor `GetTestFailures`, so `details.summary` was omitted for *every* JS/TS run, passing suites included. Now populated from the parsed counts.
- **`--cwd` can no longer escape the project root on local runs** - The remote path rejected a traversing `--cwd`, but local and `local_fallback` execution applied it with only an existence check, so `rr run --local --cwd ../ "cat outside.txt"` ran outside the project and exited 0. Both paths now return the same structured error.
- **`rr init` documents `local_fallback` accurately** - The generated template described it as a boolean; it takes `never` / `on-unreachable` / `always` (booleans still accepted).

## [0.23.1] - 2026-07-26

### Fixed

- **Test summaries extract from quiet pytest output** - `details.summary` now parses the bare `5 passed in 4.20s` line that pytest `-q`/`-qq` emits (and filtered pipelines pass through); previously only the `==== ... ====` decorated summary was recognized, so quiet runs got no summary in the result envelope.
- **Bad explicit `--config` no longer falls back silently** - `rr --config /bad/path.yaml tasks` errored from an empty directory but silently listed tasks from a discovered `.rr.yaml` when one existed; it now fails either way.
- **Unknown task flags suggest `--`** - `rr test-opendata -k foo` died with a bare cobra "unknown shorthand flag" error; it now explains that rr parses flags first and suggests `rr <task> -- <args>` to pass flags through to the task.

## [0.23.0] - 2026-07-26

### Breaking Changes

- **Task args are now shell-quoted** - Extra args appended to single-command tasks are quoted before hitting the remote shell, so `rr test "-k foo bar"` arrives as one argument. Remote glob/variable expansion of appended args no longer happens; put globs in the task's `run` string if you need them.
- **Compound task commands reject blind arg appends** - A task whose `run` contains pipes, `&&`, redirections, `$()`, or backticks now errors when given extra args without an `{args}` placeholder. Previously the args silently landed on the last command in the pipeline (e.g. `grep` instead of `pytest`) and could produce false-green results. Add `{args}` (or `{args:-default}`) where the args belong.
- **Worktree remote dirs move on upgrade** - `${PROJECT}` in a linked git worktree now expands to `repo@worktree-name` instead of colliding with the main checkout. First sync from an existing worktree is a cold sync into the new directory; the old shared mirror is left behind (clean it up manually, e.g. `rr run "rm -rf ~/rr/<old>"` semantics apply). Opt out with `sync.worktree_isolation: false`.
- **Default excludes use bare patterns** - `.git/`, `.venv/`, `node_modules/` became `.git`, `.venv`, `node_modules` so linked worktrees (where `.git` is a file) and symlinked module dirs sync cleanly instead of failing with rsync exit 23. Bare patterns also match files with those names at any depth (e.g. a vendored fixture named `.git`). Custom `exclude` lists replace the defaults, so update yours too.
- **`local_fallback: always` waits before falling back** - When all hosts are locked by live processes, rr now waits up to `lock.wait_timeout` for a host to free up before running locally (previously it fell back instantly and silently). Slower in that corner case, but honest.

### Added

- **`{args}` placeholders in tasks** - `run: pytest {args:-.} -n 4 | tail -20` substitutes shell-quoted CLI args exactly where you want them; `{args:-default}` supplies a default when no args are given; `{{args}}` escapes to a literal.
- **Local path rewriting (on by default)** - `rr run`/`rr exec` rewrite absolute paths under the sync root to the remote project dir (tilde remote dirs become their `$HOME` form so rewrites expand after `=` and inside double quotes; single-quoted matches are left untouched); task args (including `forward_args` parallel tasks) rewrite to project-relative form. Rewrites are reported (`details.path_rewrites`); absolute paths outside the project draw a warning, and a leading `cd` into a local-only directory is rejected. Disable with `rewrite_paths: false` (global `defaults` or project).
- **Failure hints** - A failed remote command whose stderr shows `No such file or directory` with a local-looking path, or `not a git repository`, gets an explanation of the local-to-remote mapping (pretty: after the status line; structured: `details.hint`).
- **Run logs for single commands** - Every `rr run`/`rr exec`/task execution tees raw output to `~/.rr/logs/<name>-<timestamp>/output.log` (same retention as parallel logs) and reports `details.log_file`. Test summary (`details.summary`) and structured failures (`details.failures`) are extracted from the log - including in default structured mode.
- **`--tail N`** on run/exec and task commands reprints the last N log lines after the result envelope.
- **Broken-pipe tolerance** - SIGPIPE is ignored; when a consumer closes the pipe (`rr run ... | head`), rr stops writing to that stream instead of dying with exit 141, keeps logging, and notes `details.broken_pipe`. The ignored disposition is inherited by locally spawned commands (`--local`, local fallback), which then see EPIPE write errors instead of a SIGPIPE kill.
- **Dead-lock reclaim** - Locks held by dead processes on the same machine (verified via a per-machine token, never hostname alone) are stolen automatically with a warning instead of forcing manual `rr unlock` forensics.
- **Loud local fallback** - Falling back to local execution because hosts are locked now emits a warning event plus `details.fallback` (reason, wait time, per-host holders with pid/command/age) and repeats the warning after the pretty status line.
- **Leading-arg validation** - `rr run m4-mini make test` and `rr run test-backend -k foo` now error with the correct invocation instead of shipping a nonsense command string to the remote.
- **Sync provenance marker** - Each sync writes `.rr-source` (source path, hostname, branch, HEAD) on the remote and warns when a sync would overwrite a mirror owned by a different source tree or machine.
- **Worktree visibility** - `rr status` shows which remote directory the current tree syncs to per host; `rr doctor` warns when a linked worktree shares the main checkout's remote dir.
- **`local_fallback` modes** - `never` / `on-unreachable` / `always` replace the boolean (booleans still accepted: `true` = `always`, `false` = `never`); the project-level override now works on the all-hosts-locked path too.
- **Richer lock errors and `rr unlock --all`** - Lock conflicts show holder, pid, command, and age; `rr unlock --all` scopes to project hosts, probes in parallel, and supports structured output.

### Fixed

- **Parallel-task arg rejection now points at `forward_args`** - The error for passing args to a non-forwarding parallel task explains `forward_args: true` + `{args}` placeholders and warns that forwarded filters can leave subtasks with zero collected tests (pytest exits 4/5).
- **`lock.wait_timeout` default** was missing from config parsing; it now defaults to `1m`.
- **Lock timeout errors** no longer suggest the nonexistent `--force-unlock` flag.

### Documentation

- `defaults.setup` is documented: it prepends to task commands **and** ad-hoc remote `rr run`/`rr exec` (it already behaved that way for run).
- Worktree isolation, `{args}` placeholders, path rewriting, fallback modes, and the bare exclude patterns are covered in `docs/configuration.md` and the README.

## [0.22.3] - 2026-07-05

### Fixed

- **`.gitignore` negation now translates correctly into rsync filter rules** - `respect_gitignore` previously passed `--filter=':- .gitignore'` straight to rsync, but rsync's merge-file syntax has no per-pattern "!negation" - a bare "!" there means "clear every rule read so far," not "re-include this path." Any `.gitignore` using the common "ignore broadly, carve out an exception" idiom (e.g. `data/` + `!frontend/tests/mocks/data/`) silently dropped the excepted path from every sync, even though git itself correctly reported it as not ignored. `gitignoreFilterArgs()` now reads `.gitignore` directly and emits explicit rsync +/- filter rules, matching git's real negation semantics - including the case where an unanchored ancestor pattern (e.g. `mocks/`) poisons a deeper negated path regardless of the literal path used in the exception.

### Security

- Bumped Go toolchain to 1.25.11 to resolve stdlib CVEs

## [0.22.2] - 2026-06-24

### Fixed

- **Machine-mode parallel results now include failure details** - Previously, failed parallel tasks only emitted pass/fail counts (`{"failed":2,"passed":1,"total":3}`), making it impossible for piped consumers to identify which tests failed. The result event now includes a `failures` array with per-task test names, file locations, and assertion messages (parsed via existing pytest/jest/go formatters), with a raw output tail fallback for non-test commands.

## [0.22.1] - 2026-06-22

### Dependencies

- Bumped `golang.org/x/crypto` v0.48.0 -> v0.53.0
- Bumped `golang.org/x/term` v0.43.0 -> v0.44.0
- Bumped `golang.org/x/sys` v0.45.0 -> v0.46.0
- Bumped `golang.org/x/text` v0.37.0 -> v0.38.0
- Bumped `golang.org/x/net` v0.54.0 -> v0.56.0
- Bumped `actions/upload-artifact` v6 -> v7
- Bumped `actions/download-artifact` v7 -> v8

## [0.22.0] - 2026-06-22

Agent friction fixes from a review of 30 agent sessions.

### Breaking Changes

- **Parallel tasks reject extra args** - `rr <parallel-task> -k foo` used to drop the args silently and run the full group. It now errors, pointing to `rr run "<command> args"` for ad-hoc runs, or to `forward_args` (below).

### Added

- **`--no-phases`** - Suppresses the intermediate phase events on stderr (connect, sync, exec) and keeps the final result event, so callers capturing output don't need grep chains to strip phase noise.
- **`--cwd` on `rr run` and `rr exec`** - `rr run --cwd backend "pytest"` runs in a project subdirectory without the `cd backend && ...` quoting dance. A `--cwd` that resolves outside the project root is rejected.
- **`forward_args: true` on parallel tasks** - Appends CLI args, shell-quoted, to each subtask's command, so `rr test-backend -k bond` filters every shard. Multi-step subtasks are rejected with an error.

### Changed

- **Stale-lock default is 90s** (was 3m), three missed 30s heartbeats. Stealing a stale lock now prints a warning (a phase event in structured mode) instead of logging only at debug level.
- Lockfile invalidation notices ("Invalidating stale node_modules/") are structured phase events in machine mode instead of plain text on stdout.

### Fixed

- `rr monitor` has colors again. Making structured output the default in v0.21.0 turned colors off everywhere, including the TUI.

## [0.21.0] - 2026-05-10

### Security

- **Go toolchain bumped to 1.25.10** - Fixes 6 stdlib vulnerabilities (GO-2026-4971, GO-2026-4947, GO-2026-4946, GO-2026-4918, GO-2026-4870, GO-2026-4869) in net, crypto/x509, crypto/tls, net/http, and archive/tar.

### Breaking Changes

- **Structured output is now default** - `rr run`, `rr exec`, and all commands now emit structured JSON phase events to stderr and pass command stdout/stderr through undecorated. Human-readable output with spinners and colors is opt-in via `--pretty` / `-p`. The `--machine` / `-m` flag is kept for backward compatibility but is now a no-op (structured is already the default).
- **Lock stale timeout reduced from 10m to 3m** - With the new heartbeat mechanism, active locks are continuously refreshed. A lock without a heartbeat update for 3 minutes is considered dead and will be automatically reclaimed. The `lock.timeout > lock.stale` validation has been removed since these are now independent concepts.

### Added

- **Lock heartbeat mechanism** - Locks are now refreshed every 30 seconds via a background goroutine that touches the lock file's mtime. Stale detection uses mtime instead of creation timestamp, allowing much faster detection of dead processes (crashed agents, killed sessions). If SSH fails 3 consecutive heartbeat attempts, the heartbeat stops gracefully.
- **Respect .gitignore during sync** - New `respect_gitignore` config option (default: `true`) adds `--filter=':- .gitignore'` to rsync args. Patterns in `.gitignore` files are automatically applied as excludes, preventing accidental sync of large generated directories. Explicit `.rr.yaml` excludes take precedence (first-match-wins).
- **Auto-exclude AI agent directories** - `.claude/`, `.cursor/`, `.aider/`, `.copilot/` are now excluded from sync by default. These directories contain agent-local state (worktrees, conversation history, memory) that should never be synced to remote execution hosts.
- **`--pretty` flag** - New persistent flag (`-p`) opts into human-readable output with spinners, colors, and formatted summaries. Without it, output is structured for agent/CI consumption.
- **PhaseReporter interface** - Internal abstraction for dual-mode output. `StructuredReporter` emits JSON events to stderr; `PrettyReporter` wraps existing spinner/lipgloss UI.

### Changed

- **Default output mode** - All commands default to structured JSON output. Phase events (connect, sync, lock, exec) are emitted as JSON lines to stderr. Command stdout/stderr passes through undecorated to stdout/stderr.
- **`MachineMode()` semantics** - Now returns `true` by default (since structured is default). Commands that previously required `--machine` for JSON output now produce it without any flag.

## [0.20.0] - 2026-03-28

### Added

- **SSH `ProxyCommand` support** - rr reads `ProxyCommand` from `~/.ssh/config` and connects through it, so bastion hosts and SOCKS proxies work. The `%h`, `%p`, `%n`, `%r`, and `%%` tokens are expanded. `ProxyJump` isn't supported; rr detects it and warns with guidance on converting it to a `ProxyCommand`.

### Fixed

- **rsync uses your SSH config** - rsync's ssh subprocess now gets `-F ~/.ssh/config` when that file exists, so sync and pull pick up `ProxyCommand`, `IdentityFile`, and other per-host settings the way rr's own SSH connection does.

## [0.19.2] - 2026-02-13

### Fixed

- **Sync command now acquires lock** - `rr sync` previously skipped lock acquisition, allowing it to overwrite files on a remote host while another `rr run` or `rr <task>` was actively executing. Sync now follows the same Connect -> Lock -> Sync -> Release flow as other commands. Lock is skipped for dry-run mode and local connections. (#181, #182)

- **Defensive slice copy for dry-run flags** - Fixed a pre-existing issue where appending dry-run flags could mutate the shared config slice's backing array. Now uses `slices.Clone` before appending.

## [0.19.1] - 2026-02-13

### Fixed

- **Orchestrator deadlock on parallel task completion** - Fixed a circular channel deadlock in the orchestrator shutdown sequence that caused parallel tasks to hang indefinitely after all tasks completed. Workers waiting on `taskQueue` while the dispatcher blocked on `requeueChan` created a circular dependency. Added `allDone` signal channel to break the cycle. Also fixed unconsumed tasks in the queue when all hosts are unavailable not producing failure results. (#177, #178)

### Changed

- **Dependency updates** - Bumped `charmbracelet/bubbles` to v0.21.1, `go-viper/mapstructure/v2` to v2.5.0, `golang.org/x/crypto` to v0.48.0, `golang.org/x/term` to v0.40.0. Bumped Go toolchain to 1.24.13 to fix GO-2026-4337 (crypto/tls session resumption vulnerability). (#179)

## [0.19.0] - 2026-02-04

### Added

- **Provision command** - New `rr provision` command installs missing tools on remote hosts. Detects missing dependencies and offers to install them automatically.
- **Pull command** - New `rr pull` command downloads files from remote hosts to local machine. Useful for retrieving build artifacts, logs, or generated files.

### Fixed

- **Parallel task sync uses project root** - Parallel tasks now sync from the project root (where `.rr.yaml` is located) instead of the current working directory. Fixes sync issues when running tasks from subdirectories.
- **Graceful task re-queuing** - When a host becomes unavailable during parallel execution, tasks are now re-queued to other available hosts instead of failing immediately.

## [0.18.1] - 2026-01-27

### Added

- **Repeat flag for parallel tasks** - New `--repeat N` flag runs the same task N times in parallel, useful for detecting flaky tests. Example: `rr test --repeat 10` runs the test task 10 times concurrently across available hosts.
- **Duplicate tasks in parallel blocks** - Parallel task definitions can now include the same task multiple times. Previously duplicates were deduplicated; now each instance runs independently.

### Fixed

- **Config discovery error messages** - Improved error messages when `.rr.yaml` cannot be found, making it clearer what went wrong and how to fix it.

## [0.18.0] - 2026-01-26

### Added

- **Auto-discover project root** - Running `rr` from a subdirectory now works correctly. Config discovery walks up the directory tree to find `.rr.yaml`, similar to how git finds `.git`, npm finds `package.json`, and cargo finds `Cargo.toml`. Sync operations use the project root (where `.rr.yaml` is located) instead of the current directory. Fixes #154.

## [0.17.0] - 2026-01-26

### Added

- **Nested parallel tasks** - Parallel tasks can now reference other parallel tasks. When `rr` encounters a nested parallel reference, it flattens the task tree before execution. This makes maintaining large parallel task groups much easier. For example, `test: {parallel: [test-opendata, test-backend]}` where `test-opendata` is itself a parallel task with 3 subtasks will expand to all 4+ tasks running in parallel. Cycle detection prevents infinite recursion. Diamond dependencies are deduplicated. `--dry-run` shows the expanded task list. Fixes #145.

- **Parallel task setup phase** - New `setup` field for parallel tasks runs a command once per host before any subtasks execute. Avoids redundant work when multiple subtasks on the same host need shared setup (dependency installation, database migrations, etc.). Setup failure aborts all subtasks on that host. Works with both remote and local execution.

### Changed

- **Performance-based work-stealing** - Parallel task execution now tracks first-task completion time per host to identify slow hosts. Slow hosts wait before grabbing additional tasks, giving fast hosts priority. This improves work distribution across heterogeneous hosts (e.g., M4 vs M1 machines). Fixes #146.

## [0.16.0] - 2026-01-24

### Added

- **GPU monitoring in dashboard** - GPU utilization and temperature now display in host cards. Cards show GPU percentage with color-coded temperature (cyan normal, purple warm 70C+, pink hot 80C+).
- **Apple Silicon GPU support** - Monitors Apple M-series GPU utilization via `ioreg AGXAccelerator`. Works on macOS hosts with Apple Silicon chips.
- **GPU sparkline graphs** - Detail view shows 8-row braille sparkline for GPU utilization history, matching the CPU graph style.
- **Reorganized detail view layout** - CPU and GPU graphs now display side-by-side. Processes and Latency graphs are side-by-side below them.

### Changed

- **Card section order** - Reordered metrics in cards to: CPU, GPU, LAT, RAM, TOP, NET. Groups compute metrics (CPU/GPU) together.

## [0.15.0] - 2026-01-24

### Added

- **Task dependencies** - Define task execution order with `depends` field. Tasks run their dependencies first, then execute their own command. Supports linear chains (`depends: [lint, test, build]`) and parallel groups (`depends: [{parallel: [lint, typecheck]}, test]`).
- **Orchestrator tasks** - Tasks with only `depends` and no `run` command act as pure orchestrators, grouping other tasks without executing anything themselves.
- **Dependency CLI flags** - New `--skip-deps` flag skips dependencies and runs only the target task. New `--from <task>` flag starts execution from a specific task in the chain.
- **Remote environment bootstrap** - New `require` field declares tools that must exist before running commands. Supports project-level, host-level, and task-level requirements. Missing tools trigger actionable error messages with install suggestions.

### Fixed

- **CI test output** - Test failures now show all failure types in output instead of truncating.

## [0.14.2] - 2026-01-21

### Fixed

- **Latency calculation** - Monitor now displays actual SSH network latency (~75-100ms) instead of metrics collection time (~5000ms on macOS). Uses a lightweight probe command to measure real round-trip time. Fixes #131.

## [0.14.1] - 2026-01-21

### Added

- **Viewport scrolling in monitor list view** - When host cards exceed the terminal height, the list view now supports scrolling via mouse wheel, trackpad, or pgup/pgdn keys. A scroll percentage indicator appears in the footer when content is scrollable.

### Fixed

- **Cards not filling full width** - Removed the 70-character card width cap in wide terminal layouts so cards now fill the available space instead of leaving unused padding on the right.

## [0.14.0] - 2026-01-20

### Added

- **Command display in monitor** - Host cards and detail view in `rr monitor` now show the currently running task/command. Long commands are truncated with ellipsis based on card width.

### Changed

- **Latency colors** - "Normal" latency (50-200ms) now shows as cyan instead of yellow. Yellow felt like a warning, but normal latency is perfectly fine for VPN/regional connections.

## [0.13.0] - 2026-01-19

### Added

- **Latency tracking** - SSH connection latency is now measured and displayed in `rr monitor` with braille sparkline graphs showing historical trends.
- **Parallel SSH probing** - When multiple SSH addresses are configured for a host, all are tried concurrently. LAN addresses are preferred if they connect within 500ms of faster alternatives.
- **Latency graph coloring** - Latency graphs use threshold-based coloring: green (<50ms), yellow (<200ms), orange (<500ms), red (>=500ms degraded).
- **LAT section in detail view** - Host detail pages now show latency graph alongside CPU (50/50 split, collapses on narrow terminals).
- **Y-axis labels for graphs** - Latency and Network graphs now show y-axis scale labels for better readability.

### Changed

- **Load average labels** - Changed from cryptic `1.28 / 1.12 / 1.03` to descriptive `1.28 (1m) · 1.12 (5m) · 1.03 (15m)`.
- **Network graph coloring** - Network graphs now use a consistent accent color instead of the red/green gradient (high throughput isn't "bad").
- **Latency smoothing** - Latency graphs use moving average (window=5) to show trends instead of erratic spikes.
- **Latency graph scaling** - Latency graphs now use zero baseline so high latency (e.g., 950ms) appears high on the graph, not at the bottom.

### Fixed

- **Backoff for unreachable hosts** - Hosts that fail 3 consecutive times now enter a 30-second backoff period instead of being continuously retried every second. UI shows "Offline · retry in Xs" countdown.

## [0.12.0] - 2026-01-19

### Added

- **Streaming monitor updates** - Host cards in `rr monitor` now transition to monitoring state independently as each host connects, rather than waiting for all hosts. Fast hosts show metrics immediately while slow hosts continue connecting.
- **Connection retry feedback** - Cards now show "Attempt #N · X failed" during connection retries, with gen-z themed error messages ("host ghosted us", "left us on read", etc.).
- **Configurable monitor timeout** - Added `monitor.timeout` config option (default 8s) for per-host collection timeout.
- **SSH alias display** - Monitor cards show which SSH alias was used to connect (e.g., "via m4-tailscale").

### Fixed

- **Doctor command responsiveness** - `rr doctor` now shows loading state with progressive output as each check completes, instead of appearing frozen during slow checks.
- **Data race fixes** - Fixed potential data races in monitor streaming collection by moving state mutations to the Bubble Tea Update handler.

## [0.11.10] - 2026-01-14

### Changed

- **Code quality improvements** - Refactored codebase with DRY patterns: extracted common functions, consolidated duplicate code, improved naming consistency.

### Added

- **Test infrastructure** - Added test doubles (FakeSelector, FakeSyncer, FakeLockManager) for easier testing without real SSH connections.
- **Benchmarks** - Added performance benchmarks for lock operations (JSON serialization, expiry checks, file operations).
- **E2E test script** - Added `scripts/e2e-test.sh` for comprehensive CLI validation before releases.

## [0.11.9] - 2026-01-14

### Fixed

- **Duplicate task name handling** - Running the same task multiple times in parallel (e.g., for flaky test detection) now works correctly. Previously tasks were keyed by name alone, causing only the first task's state to update and log files to overwrite each other. Tasks are now tracked by unique index (`task#0`, `task#1`, etc.) and log files include the index (`task_0.log`, `task_1.log`).

## [0.11.8] - 2026-01-14

### Fixed

- **Monitor lock path detection** - Fixed `checkLockStatus` in monitor collector to check for `/tmp/rr.lock` instead of the old `/tmp/rr-*.lock` pattern. This completes the v0.11.7 per-host locking change.

## [0.11.7] - 2026-01-14

### Changed

- **Per-host locking** - Lock system changed from project-specific locks (`/tmp/rr-<hash>.lock`) to a single per-host lock (`/tmp/rr.lock`). This ensures only one rr task runs on a host at a time regardless of which project initiated it. Better reflects that remote execution is resource-intensive and should be exclusive per host.

### Fixed

- **Monitor lock detection** - `rr monitor` now correctly shows "running" status when any rr task is active on a host, not just tasks from the current project.

## [0.11.6] - 2026-01-14

### Added

- **Visual status indicators for `rr monitor`** - Host cards now show expressive state indicators:
  - **Idle** (green ◉) - Host is online and ready for tasks, shows "- idle"
  - **Running** (amber animated) - Host is actively running a task (locked), shows "- running 2m30s" with duration
  - **Offline** (red ◌) - Host is unreachable, shows "- offline"
  - Running state uses animated braille spinner (⣾⣽⣻⢿⡿⣟⣯⣷) with gen-z style color cycling

### Changed

- Refactored host selector to use `orderedHostNames()` helper, reducing code duplication
- CI test output now shows only failing tests for cleaner feedback

## [0.11.5] - 2026-01-14

### Fixed

- **Host priority for load-balanced workflows** - Multi-host scenarios now respect the host order from `.rr.yaml`. Previously `GetHostNames()` returned hosts alphabetically, causing the wrong host to be tried first.

## [0.11.4] - 2026-01-13

### Fixed

- **Host priority for single tasks** - Single task execution (non-parallel) now respects the host order from `.rr.yaml` instead of sorting alphabetically. This complements the parallel task fix in v0.11.3.

## [0.11.3] - 2026-01-13

### Added

- **Structured failure output** for parallel tasks - Detects pytest/go test/jest output and extracts specific test failures with file locations and error messages. Falls back to last N lines for unrecognized formats
- Logs path now points directly to the failed task's log file when exactly one task fails

### Fixed

- **Host priority ordering** - Hosts are now used in the order specified in `.rr.yaml` instead of random map iteration order
- CPU graph display on small terminal widths in monitor TUI

## [0.11.2] - 2026-01-13

### Fixed

- **Signal cancellation for parallel tasks** - Ctrl+C now properly terminates remote processes
  - Added `ExecStreamContext` to SSH client with context cancellation support
  - Sends SIGINT to remote process when context is cancelled
  - Signal handler in parallel CLI cancels context on SIGINT/SIGTERM

### Added

- Parallel test tasks in `.rr.yaml`: `test-all` (unit + integration) and `verify-all` (lint + all tests)
- Makefile now uses `rr` by default with automatic local fallback when unavailable

## [0.11.1] - 2026-01-13

### Added

- **Animated progress display** for parallel task execution
  - Braille spinner animation with color cycling (pink -> purple -> cyan -> green)
  - In-place terminal updates using ANSI cursor movement
  - Running tasks animate, completed tasks transition to final symbol without new lines
  - Syncing vs executing state distinction for clearer progress feedback
- Comprehensive documentation for parallel execution in README and configuration.md

## [0.11.0] - 2026-01-13

### Added

- **Parallel task execution** across multiple hosts with work-stealing queue for natural load balancing
  - Define parallel tasks in `.rr.yaml` with `parallel:` field listing subtasks to run concurrently
  - Tasks distributed across available hosts automatically
  - Supports `fail_fast`, `max_parallel`, and `timeout` configuration
- Multiple output modes for parallel execution:
  - `progress` (default): Live status indicators with spinners
  - `stream`: Real-time interleaved output with `[host:task]` prefixes
  - `verbose`: Full output shown when each task completes
  - `quiet`: Summary only
- CLI flags for parallel tasks: `--stream`, `--verbose`, `--quiet`, `--fail-fast`, `--max-parallel`, `--dry-run`, `--local`
- Log storage for parallel task output in `~/.rr/logs/<task>-<timestamp>/`
- Local execution fallback when no remote hosts are configured
- Distributed locking during parallel execution to prevent conflicts

### Fixed

- Shell quoting now uses single quotes with proper escaping to prevent command injection
- Buffer cap (1MB per task) to prevent unbounded memory growth during verbose output
- Accurate start time calculation from earliest task result
- HostsUsed slice is copied before sorting to avoid mutation

### Changed

- Multi-step commands now wrapped in subshells `(cmd)` for isolation
- Invalid timeout values now emit warnings instead of being silently ignored
- SSH connection errors now return descriptive messages instead of silent failures

## [0.10.1] - 2026-01-12

### Fixed

- Version comparison in update command now correctly handles semver (0.10.0 > 0.9.1)
  - Previously used string comparison which incorrectly treated 0.10.0 as older than 0.9.1
  - Now properly parses and compares version components numerically

## [0.10.0] - 2026-01-12

### Changed

- **BREAKING**: Removed `defaults.host` configuration option
  - Host prioritization is now determined by the order of hosts in the project's `.rr.yaml` hosts list
  - First listed host = highest priority, last listed = lowest priority
  - Simplifies configuration and makes host priority explicit in project config
- Simplified host selector logic to use list order directly
- Updated unlock command to use host picker when multiple hosts exist

### Removed

- `defaults.host` field from global config (`~/.rr/config.yaml`)
- `Default` field from host info and selector types
- Default host reordering logic in load balancer

## [0.9.1] - 2026-01-12

### Security

- Updated Go from 1.24.2 to 1.24.11 to address 14 stdlib vulnerabilities
  - crypto/x509: Certificate wildcard SAN bypass (GO-2025-4175)
  - crypto/x509: DoS via HostnameError.Error() (GO-2025-4155)
  - archive/tar: DoS via sparse file memory allocation (GO-2025-4014, GO-2025-4013, GO-2025-4012)
  - net/http: Multiple HTTP vulnerabilities (GO-2025-4011, GO-2025-4010, GO-2025-4009, GO-2025-3751, GO-2025-3750)
  - crypto/x509: Certificate verification issues (GO-2025-4008, GO-2025-4007)
  - os/exec: LookPath unexpected binary return (GO-2025-3956)
- Updated golang.org/x/crypto to v0.47.0 (fixes GO-2025-3749 SSH vulnerability)

## [0.9.0] - 2026-01-12

### Added

- Project-level `defaults` section in `.rr.yaml` to reduce task config verbosity
  - `defaults.setup`: Commands run before every task (e.g., `source ~/.local/bin/env`)
  - `defaults.env`: Environment variables applied to all tasks
  - Merge order: host env → project defaults → task env
- Multi-step task progress output showing step-by-step execution
  - Clear step headers with name and number (e.g., "Step 1/3: Build")
  - Command display and timing per step
  - Success/failure indicators for each step

### Fixed

- `rr run` now applies project `defaults.setup` consistently with task execution

### Changed

- Lowered Go version requirement from 1.24.11 to 1.24 for broader compatibility

## [0.8.0] - 2026-01-11

### Added

- New `rr tasks` command to list all available tasks with descriptions and commands
- Task argument passthrough: extra args passed to tasks are appended to the command
  - Example: `rr test tests/test_api.py` runs `pytest -v tests/test_api.py`
  - Only supported for single-command tasks, not multi-step tasks
- "tasks" and "unlock" added to reserved task names to prevent conflicts

### Changed

- Task commands now show `[args...]` in usage to indicate arg support
- Task help output includes example of argument passthrough

## [0.7.3] - 2026-01-11

### Added

- Claude Code plugin with `rr` skill for AI-assisted CLI usage
- Plugin installation via `claude /plugin install rileyhilliard/rr`

### Changed

- Documentation updated for global host config architecture (`~/.rr/config.yaml` + `.rr.yaml`)
- SSH setup guide now shows `IdentityFile` for explicit passwordless auth configuration
- Example configs split into global and project examples

## [0.7.2] - 2026-01-11

### Added

- New "default" sort order in monitor that shows online hosts first, then follows config priority order (default host, then fallbacks)
- Horizontal navigation keys (left/right/h/l) for host selection in monitor TUI
- VHS demo tapes reorganized to `tapes/` directory with new demos for doctor, init, failover, and tasks commands
- Mock rr binary for deterministic VHS demo recordings without requiring SSH
- `make demos` target for batch recording all demo GIFs

## [0.7.1] - 2026-01-11

### Added

- DNS and connection reset probe failure types for better SSH error categorization
- Host key mismatch errors now preserve original error for detailed suggestions
- Monitor cards show parsed error parts with word-wrapped suggestions for unreachable hosts

### Fixed

- Rsync progress parsing now handles carriage returns for real-time progress updates
- SSH config parsing continues reading Host blocks after Match blocks instead of stopping

### Changed

- Improved error suggestions to be more actionable and concise
- Updated troubleshooting docs with better host key verification advice

## [0.7.0] - 2026-01-11

### Added

- Multi-host project support: projects can now specify multiple hosts with `hosts:` (plural) for load balancing
- `ResolveHosts()` function with priority: CLI flag > project.Hosts > project.Host > all global hosts
- Init wizard multi-select for choosing which hosts a project can use
- Validation for hosts list (no duplicates, valid references)

### Changed

- Project config now generates `hosts:` list format instead of singular `host:`
- Empty hosts list means "use all global hosts" (backwards compatible)
- Improved test isolation across CLI test files

## [0.6.0] - 2026-01-11

### Added

- Global config separation: hosts now live in `~/.rr/config.yaml` (personal) while project config stays in `.rr.yaml` (shareable)
- `LoadGlobal()`, `SaveGlobal()`, `LoadResolved()` config functions
- `ResolveHost()` with priority: CLI flag > project.Host > global default > first alphabetically
- Migration guide in `docs/MIGRATION.md` for upgrading from v0.4.x

### Changed

- `rr host add/remove/list` now read/write global config instead of project config
- `rr init` creates project config without hosts, prompts to select from global hosts
- Project `.rr.yaml` uses `host: <name>` reference instead of inline host definitions

### Breaking Changes

- Hosts must be moved from `.rr.yaml` to `~/.rr/config.yaml`
- See `docs/MIGRATION.md` for upgrade instructions

## [0.5.0] - 2026-01-11

### Changed

- Overhauled UI to gen-z electric synthwave aesthetic

## [0.4.8] - 2026-01-11

### Changed

- Simplified monitor pool implementation for better performance

### Documentation

- Clarified usage of multiple machines in README

## [0.4.7] - 2026-01-11

### Added

- Contextual help for command failures with exit code explanations
- Troubleshooting suggestions for unexplained failures
- Tool installers for 25+ common tools (bun, uv, deno, yarn, pnpm, docker, kubectl, terraform, aws, gcloud, jq, ripgrep, fd, fzf, and more)

### Fixed

- Detection of missing tools when invoked via make/shell (e.g., `/bin/sh: line 1: uv: command not found`)

## [0.4.6] - 2026-01-11

### Added

- `rr unlock` command for manually releasing stale locks
- Signal handling improvements with proper cleanup on Ctrl+C

### Fixed

- SSH BatchMode for rsync hang issue
- Remote artifact cleanup when removing hosts
- macOS memory calculation accuracy
- Braille sparkline coloring in monitor graphs

## [0.4.5] - 2026-01-11

### Fixed

- Source `.bashrc`/`.zshrc` for proper PATH in remote commands

### Changed

- README updated with image instead of video

## [0.4.4] - 2026-01-11

### Added

- SSH setup guide as prerequisite documentation

### Fixed

- CPU usage calculation now uses delta instead of cumulative jiffies
- Progress bar timing slowed to 30 seconds for better UX
- Display host name instead of IP in status output
- Added linux_arm64 asset to TestFindAsset

## [0.4.3] - 2026-01-10

### Fixed

- Expand `${HOME}` to `~` for remote paths instead of local home directory

## [0.4.2] - 2026-01-10

### Added

- Interactive tool provisioning when commands fail on remote

### Fixed

- Improved command-not-found detection and guidance

## [0.4.1] - 2026-01-10

### Fixed

- Respect default host in load balancing mode

## [0.4.0] - 2026-01-10

### Added

- Load-balanced host selection: when multiple hosts are configured, work is distributed across available hosts instead of using subsequent hosts only as failover
- Non-blocking lock acquisition with `TryAcquire` for immediate lock status checks
- Round-robin waiting when all hosts are locked (configurable via `lock.wait_timeout`, default 1 minute)
- `local_fallback` now takes precedence: if true and all hosts locked, immediately runs locally without waiting
- Auto-detection of PATH differences between local and remote, with automatic `setup_commands` suggestions during `rr init`

### Changed

- Workflow phase order changed to Connect -> Lock -> Sync (avoids syncing to hosts that can't be locked)
- Shared golangci-lint version between CI and local via `.golangci-version` file

### Developer Experience

- Test coverage improved to 70.2%
- New integration tests for load balancing functionality

## [0.3.3] - 2026-01-09

### Security

- Bumped Go to 1.24.11 for security fixes

### Fixed

- CI release workflow now reads Go version from go.mod

## [0.3.2] - 2026-01-09

### Added

- PATH diagnostics for "command not found" errors with actionable suggestions

### Security

- Bumped Go to 1.24.4 for security fixes

### Fixed

- Use `${HOME}` instead of `~` for default remote directory (shell compatibility)
- Improved SSH server startup reliability in CI

### Changed

- CI dependencies updated (actions/setup-go v6, golangci-lint-action v9, upload-artifact v6)

## [0.3.1] - 2026-01-09

### Fixed

- Use `${HOME}` instead of `~` for default remote directory path expansion

## [0.3.0] - 2026-01-09

### Added

- `rr hosts` command for managing configured hosts
- `rr update` command for self-updating the CLI
- CI integration tests with SSH server in Docker
- Expanded test coverage across packages

### Changed

- Improved UX for host selection and error messages

## [0.2.2] - 2026-01-09

### Changed

- Use login shell by default for proper PATH setup on remote hosts
- Set coverage threshold to 50% with CI enforcement

## [0.2.1] - 2026-01-09

### Added

- `rr update` command for self-updating to the latest release

## [0.2.0] - 2025-01-09

### Added

- SSH mock testing infrastructure with virtual filesystem simulation
- `SSHClient` interface for dependency injection and testability
- Comprehensive lock system tests using mock infrastructure
- CI integration tests with GitHub Actions
- Test coverage reporting and enforcement

### Changed

- `host.Connection.Client` now uses `SSHClient` interface (enables mock injection)
- Lock helper functions accept interface instead of concrete type
- Upgraded Go dependencies

### Developer Experience

- Test coverage improved from ~50% to 55.6%
- Lock package coverage: 34% to 86.8%
- New `pkg/sshutil/testing` package for SSH simulation in tests

## [0.1.0] - 2025-01-08

### Added

- Initial release of Road Runner CLI
- `rr run` - Sync files and execute commands remotely
- `rr exec` - Execute commands without syncing
- `rr sync` - Sync files only
- `rr init` - Create configuration file interactively
- `rr setup` - Configure SSH keys for a host
- `rr doctor` - Diagnose configuration and connectivity issues
- `rr status` - Show connection and sync status
- `rr monitor` - Watch files and sync on changes
- Multi-host fallback with latency-based selection
- Local fallback when all remote hosts fail
- Atomic locking to prevent concurrent execution
- Task definitions with multi-step support
- Output formatters for pytest, Jest, Go test, and Cargo
- Shell completions for bash, zsh, fish, and PowerShell
- Comprehensive documentation (README, configuration guide, troubleshooting)

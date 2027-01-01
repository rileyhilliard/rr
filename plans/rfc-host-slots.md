# RFC: Host slots, so several runs can share one host

Status: approved by the user 2027-01-01, after two devils-advocate reviews (Opus, then Codex astra). Issue: #388. Code references are to `origin/main` at fcb2a3a.

## Problem

rr locks a host for one run at a time. Agents working in separate worktrees of one repo queue behind each other even when each runs a short test, the host has spare cores, and they sync to different directories.

One run per host stays the default. It's right for suites that use every core.

## What the user configures

```yaml
# ~/.rr/config.yaml: what the machine can take
hosts:
  runner:
    ssh: [runner.example.com]
    dir: ~/rr/${PROJECT}
    slots: 4            # runs or subtasks that may use it at once. Default 1

# .rr.yaml: what the task needs
tasks:
  test:
    run: pytest -n $(( $(nproc) / RR_SLOTS )) --port $(( 5400 + RR_SLOT ))
  bench:
    run: go test -bench=. ./...
    exclusive: true     # wants the host to itself. Default false
```

| Interface | Meaning |
|---|---|
| `hosts.<name>.slots` | Integer, 1 or more. An explicit `0` or a negative number is a config error, because other tools read 0 as "off" or "unlimited". Allowed on a `local: true` host. |
| `tasks.<name>.exclusive` | The task needs the host to itself. On a `parallel:` or sharded task, every subtask inherits it, which gives today's one-at-a-time behavior. In a `depends` chain, one exclusive task makes the whole run exclusive, because the chain runs under one lock. |
| `--exclusive` | The same for one run, on `rr run`, `rr exec` and tasks. `--exclusive=false` overrides the config. |
| `RR_SLOT` | The slot this run or subtask holds, from 0. No other run or subtask on the host has it at the same time. |
| `RR_SLOTS` | How many slots the host has while this runs: `slots` when sharing, 1 when exclusive. |

A slot belongs to a run or a subtask, not to each process. Commands in a `parallel` group inside `depends` run together under one lock today, so they share their run's `RR_SLOT`. Jenkins does the same: parallel steps in one build share its `EXECUTOR_NUMBER`. The docs will say to add an offset per task there.

Both variables are always set, so a task can use them on every host. Where nothing is coordinated (locking off, or a local run without a local host) they're 0 and 1 and promise nothing. They're exported before `setup_commands`, and rr's values win over `env:`.

### Decisions from the user

1. A run that says nothing takes one slot. `slots: 4` is the opt-in. (#388 proposed marking tasks as shareable instead.)
2. A run takes one slot or the whole host. No weights.
3. Subtasks and shards of one run fill free slots automatically, up to `max_parallel`.
4. rr provides a slot number, not sandboxing.
5. Two runs from the same checkout don't overlap. The second waits, and runs from other directories may pass it.
6. An idle host is preferred over a free slot on a busy one.

### How this lines up with other tools

| Decision | Precedent |
|---|---|
| The machine's owner sets one number | Jenkins executors, GitLab Runner `concurrent`, Buildkite `spawn` (default 1) |
| The name `slots` | Jenkins: "An executor is a slot for the execution of tasks". nextest: "slot number" |
| Sharing by default, heavy jobs opt out with `exclusive` | Slurm `--exclusive`, Bazel's `exclusive` tag |
| A small reusable index per job | Jenkins `EXECUTOR_NUMBER`, GitLab `CI_CONCURRENT_ID`, nextest `NEXTEST_TEST_GLOBAL_SLOT` |
| Refuse to share when clients disagree about capacity | Consul's semaphore: "semaphore limit conflict (lock: %d, local: %d)" |
| No new shared run passes a waiting exclusive one | Write-preferring and fair readers-writer locks |
| A waiting exclusive run holds back one host, not all | Batch schedulers reserve specific nodes for a waiting job |
| An exclusive run has `RR_SLOTS=1`, so `nproc / RR_SLOTS` is every core | Slurm: an `--exclusive` job "receives all CPUs and GRES on every node in the allocation" |
| `rr unlock <host>` releases every run, `--slot N` one | Slurm: `scancel -w <node>` cancels every job using that node, `scancel <id>` one |
| `{shard}` in `pull:` | GitLab: variables work in `artifacts:paths`, and each parallel job has a `CI_NODE_INDEX` |

Three deliberate differences. Jenkins and GitLab give concurrent jobs of one project separate workspaces; rr makes the second run wait, because a new directory means a cold dependency install and worktrees already give people separate ones. Slurm can backfill short jobs in front of a waiting large one because jobs declare time limits; rr doesn't know how long a command takes, so a waiting exclusive run leaves slots idle until the host drains. And shards of one run overlap in one directory, as in a local parallel runner (nextest, `make -j`), where CI gives each job its own. A tool that clears its output directory can then remove another shard's files: Playwright's blob reporter deletes the existing content of `blob-report` before it writes.

## Behavior

**Joining.** A run gets in when the host is free, or when all of these hold:
- the host is being shared, with the same `slots` value as this client's
- a slot is free
- no active run's directory is the same as this one's, inside it, or around it
- the queue lets it (see Queue)

**Runs that share a remote directory.** The directory rule goes by where files land on the host, not by checkout. One run's sync would otherwise change the source under another's test. These runs take turns, however many slots are free:
- worktrees of a project with `sync.worktree_isolation: false`, which all sync to `<repo>`
- two clones of one repo, or two machines, with the same `dir`
- a host `dir` without `${PROJECT}`
- `rr exec`, which doesn't sync but runs in that directory

The wait message gives the reason: `runner has free slots, but a run from ~/code/app-fix is using ~/rr/app. Worktrees share that directory because sync.worktree_isolation is false`. Turning isolation on is what lets them overlap. On a `local: true` host each worktree runs in its own checkout, so the setting doesn't matter there.

**Runs that need an empty host.** In the rest of this document that means an exclusive run, a run whose `slots` value differs from the one in force, and any run of an older rr.

**Different `slots` values.** The run that finds the host free sets the capacity until the host is empty again. A client with another value, `slots: 1` included, waits for the host to empty, then opens it with its own value. Its wait message names both numbers.

**Queue.** Arrival order, as today, with these additions:
- Each ticket's JSON says what the run needs: a slot, with its `slots` value, or the whole host. It also has the directory as the host resolves it. A ticket that doesn't say is from an older rr and needs the whole host.
- A ticket that can't go yet because its directory is in use, or because a run of that directory is coming back to the host, is set aside. It keeps its place, and doesn't count as waiting in any rule below.
- An older rr's ticket behind one that's set aside doesn't count either, when the older rr can't tell it's set aside. It knows only exact directory names, so it waits for that ticket, and waiting for it in turn would leave all of them stuck. It counts again once the ticket ahead can go. This extends a rule `contenders` already has for tickets without a directory (`queue.go:217-245`).
- A shared run may go when every counted ticket ahead of it also wants a slot with the same value, and there are more free slots than such tickets.
- The ticket's file name doesn't change, directory hash and `w`/`r` flag included. rr 0.32 reads both from the name, and without them an old and two new runs can end up waiting for each other (`queue.go:184,202-219`).

**Waiting on several hosts.** A run queues on every busy host, as today. A run that needs an empty host would then hold back new runs on all of them, though it will use one. So it marks one ticket as the one it's counting on: the host with the fewest active runs, or the first in order. On the others, runs may still join a host that is already being shared. If one of those empties anyway, it takes that one in normal queue order. If its chosen host drops out, it picks another.

**Choosing a host.** rr goes through the hosts in order looking for an idle one, then goes through those with a free slot. An exclusive run only does the first pass.

**Cleanup.** A sync removes unused directories beside its own. On a shared host it must not remove one that another run is using. The move to the trash happens under the host mutex, after checking the active runs' directories. A run registers its directory before it syncs, so one that's just joining is covered. `rr prune` and `rr host remove` take the host exclusively, as now.

**Commands.** `rr sync` takes one slot. `rr pull` takes none, as now.

**`local_fallback: always`.** Falling back at once or waiting first depends on whether a holder is on this machine. That now looks at every active run.

## On the host

An exclusive lock keeps today's format exactly. With `slots: 1` everywhere, only the tickets' JSON gains fields, and older versions ignore them.

A shared lock uses the same directory with more in it:

```
<lock.dir>/
  rr.lock/
    info.json          the group, for older rr versions. Every sharing run touches it
    shared             the capacity, "4"
    runs/<dir key>/    one per run
      info.json  key.*  job.*  removing.*    as in an exclusive rr.lock
      dir              the run's directory as the host resolves it
      slot.0  slot.2   the slots it has, each with its command
      group.<id>       on a local host, one per live process group
      retired          there once a takeover has begun
  rr.mutex.<n>         held for milliseconds while the above changes
  rr.queue/            tickets
```

**The group's `info.json`** has pid 0, the user, hostname and machine token of the run that opened it, and the command `shared by several rr runs`. An older rr calls a holder dead from its pid, which 0 never is, or stale from the file's age, so it waits as long as any sharing run is alive. Its view of who holds the host is only right while the opener is there. Newer versions read `runs/` instead.

**`<dir key>`** is a hash of the directory as the host resolves it (`pwd -P` on the nearest existing parent), so `~/rr/app` and `/home/me/rr/app` count as one. That costs one extra round trip, only when `slots` is over 1.

**The mutex** is a lock file made the usual way: write a file with the shell's pid, then hard-link it to `rr.mutex.<n>`, which fails if that exists. All its holders are processes on the same host, so a waiter can check whether the owner is alive instead of guessing from age. A guard counts as left behind only when all of these hold:
- its process is gone, or is younger than the guard, which means the pid was reused
- it's more than a few seconds old, since the last command of a killed shell can still be running
- it still names the same process when read again after that check

Left-behind guards are skipped for the next number, never deleted, as in `removeLockHeldBy`. That function's own rule, a one-minute age limit, isn't safe here: a shell that's paused for longer comes back to find a second owner. Where `ps` can't say how old a process is, a guard whose pid is alive is never skipped. A run that can't get the mutex in time treats the host as busy and tries again at its next poll.

**Joining writes the whole run directory elsewhere first** and moves it into `runs/` with one rename under the mutex, so a run is either complete or not there.

**Reused as it is:** heartbeat (plus a touch of the group's file), the lost-lock check, `UpdateCommand`, and recording and stopping jobs over SSH. They work on "the lock's directory", which becomes the run's.

**Not reusable as it is: removal.** `removeLockHeldBy` renames a lock to a name beside it, which would leave the run and its slots inside `runs/`, and it stops jobs in the same command, which takes seconds. So a takeover has three steps:
1. Under the mutex: check that the run is stale, and mark it `retired`. From here it has lost the host for good. A late heartbeat changes nothing, and its next check reports the lock as lost.
2. Outside the mutex: stop its jobs, with the run directory's own guard as today. If one can't be stopped, the run stays and keeps its slots and directory, and the next run tries again.
3. Under the mutex: move the run directory out of `rr.lock`, and if `runs/` is empty now, remove the group. Delete the moved files afterwards.

If rr stops partway, the next run carries on from the mark. A normal release, or a dead run with no jobs left, only needs step 3. Slots live in the run directory, so the move frees them together.

**A command that can't be recorded doesn't start**, under any lock. Today it runs anyway, for example on a full disk (`jobs.go:139-154`), and a takeover would then free the directory while it's still going.

**Repair.** Opening writes `shared` first. A command killed partway while opening or closing can leave an `rr.lock` with `shared` but without `runs/` or `info.json`. Whoever holds the mutex next finishes the job.

### Evidence

A throwaway prototype of join, leave and recovery ran under dash, bash and zsh on macOS, with 8 workers each, mixed `slots: 4`, `slots: 2` and exclusive clients, and random `kill -9` during joins and leaves. It was run again for the mutex described above. That found a fault in its first version, which let two owners in under all three shells and is why a guard is read twice. With that fixed:
- All 4 slots filled up, and exclusive runs got the host 37 times.
- There was no overlap, duplicate slot, shared directory, excess run or half-made run.
- A mutex holder frozen for longer than the limit kept others out, and a killed one didn't.

What it doesn't show: the queue rules (the test pauses new arrivals by itself while an exclusive run waits, and without that exclusive runs starved), takeover, Linux, real SSH latency, and older clients. Phase 1 has to test all of these.

## Parallel and sharded runs

Today one `hostWorker` per host owns the connection, lock, sync and setup, and runs one task at a time. It splits in two:
- **Host session**, one per host: connection, lock, sync, setup, heartbeat.
- **Lane**, one per slot the run has: takes a task, runs it, pulls its files, reports it.

**Setup.** Tasks in one run can have different `setup` commands, which change the directory other lanes are testing in. So the session runs a setup only while none of its lanes runs a subtask: when one is needed, lanes finish what they have and wait for it. Each still runs once per host.

**Starting lanes.** The first lane syncs; others start after that. Subtasks spread over hosts before doubling up: a second lane opens on a host only when more tasks are pending than there are hosts still able to take a first one. The scheduler's estimate of when a host is free becomes the time its first lane is free.

**Letting others in.** After each subtask a lane looks at the counted tickets, which leaves out runs of its own directory:
- If one needs an empty host and is counting on this one, the lane stops and no lane starts another subtask. When the last lane is done, the session releases the host and queues to come back, as a yield does today.
- Otherwise, if more tickets want a slot than there are free slots, the lane gives its slot back.
- A session takes an extra slot only when no counted ticket is waiting.

**Exclusive subtasks.** The session lets its lanes finish, releases, and queues again for the whole host. It never upgrades in place, because two runs upgrading at once would wait for each other forever. To avoid switching back and forth, a session finishes the tasks of its current kind first.

**Subtasks that pull the same files.** A host pulls a subtask's files before starting the next one, so shards that all write `report.xml` work today. With lanes, shard 1's pull could fetch shard 5's half-written report, and nothing would look wrong. So subtasks whose `pull:` sources could overlap don't run together on a host, and each keeps its paths until its pull is done. Sources could overlap when the part of one before its first wildcard is the same as the other's, or is a start of it: `reports/*.xml` and `reports/a.xml` could, `a.xml` and `b.xml` couldn't. rr warns when this keeps subtasks apart.

Shards share their task's `pull:`, so a sharded task that pulls anything would never overlap. To fix that, `{shard}` and `{shards}` work in `pull:` (`src` and `dest`) as they do in `run:`, and `report-{shard}.xml` lets shards run together. In a run that isn't split they're 1, as in `run:`.

**At most 5 lanes per host.** They share one SSH connection, and sshd allows 10 sessions on it by default. rr needs up to 4 for the watcher, heartbeat, load sampler and lock commands. Stopping a command opens one more, to list its processes (`exec.go:189,331`), so those go one at a time per connection. More than 5 slots are still useful for separate runs. A connection per lane would mean another SSH login approval each.

## What people see

`rr ps` fields, per host:

| Field | Meaning |
|---|---|
| `status` | `busy` when anyone holds the host, as now |
| `holders[]` | Every active run, with its `slots` held |
| `holder` | The longest-running one, so existing scripts keep working |
| `slots` | The capacity in force now. This client's value when the host is free |
| `free_slots` | Slots a new run from this client and directory could take now. 0 when a ticket that needs an empty host is ahead, or the `slots` values differ |
| `waiting[].exclusive` | That run needs an empty host |

- Results and the `lock` event: `slot` and `slots`.
- Waiting messages list every holder and say why the run can't join.
- `rr monitor`: used and total slots, with each run's command.
- `rr unlock <host>` releases everything there, as now, and lists what it released. `--slot N` releases one run.
- `rr doctor` warns when `slots` is set but `lock.enabled: false` makes it meaningless. Its warning about `worktree_isolation: false` also says those worktrees can't share slots.

## Error model

| What fails | What the caller sees |
|---|---|
| `slots` isn't a positive integer | `CONFIG_INVALID`, naming the host |
| No slot before `lock.timeout` or `lock.wait_timeout` | `LOCK_HELD`, listing the holders and the reason: full, same directory, different `slots`, or an exclusive run |
| Can't write in `lock.dir`, or can't record a command | `LOCK_FAILED`, or the host is skipped when there are others |
| `rr.lock` belongs to another login user | Counts as busy. The run waits, since it can't join |
| The host can't resolve the run's directory | `LOCK_FAILED`. Guessing could let two runs into one directory |
| Run was taken over or unlocked | `lock_lost: true`, as now, for that run only |

## Corner cases

| Case | What happens |
|---|---|
| Two runs join at once | The mutex orders them. They get different slots |
| Two runs of one directory join at once | The second finds it taken and waits |
| The last run leaves while another joins | The mutex orders them. The joiner either gets in first or opens the host again |
| One project's directory is inside another's | They take turns, since the parent's sync could delete the child's files mid-run |
| A laptop sleeps while sharing | After `lock.stale` its run is taken over. The others keep going. Until then it holds its slot |
| rr is killed on this machine | Its run is reclaimed at once, when its jobs are done, as now |
| All sharing runs go stale and an older rr takes the host | It removes the lock but doesn't know about the recorded jobs, so a command could still be running. Update rr on every machine that shares a host |
| An older rr is waiting | Its ticket needs the whole host, so no new run passes it, on every host it waits for. The exception is under Queue |
| Ctrl+C while the command is still cleaning up | The run keeps its slot until that's done, for up to 90 seconds, as now |
| A `setup` creates one database per slot | It runs once per host, so it has to cover all `RR_SLOTS`, or the command creates its own. Documented |
| The mutex holder is paused | Nobody else changes the lock until it goes on. Runs already going aren't affected |
| Subtasks write the same file without pulling it | They can now do it at the same time. New with `slots` above 1. Documented, with `{shard}`, `RR_SLOT` or `exclusive` as the fix |
| Every run uses all cores | Each gets slower. Documented, with `RR_SLOTS` or `exclusive` as the fix |
| Commands in a `depends` group on a local host, and rr is killed | Each has its own `group.<id>`, so the run stays until all are done |
| `--repeat N` | Repeats are subtasks, so they can overlap in one directory. `--exclusive` stops that |
| Projects with different `lock.dir` values | They still don't see each other, as now |

## Not included

Weights, backfill, CPU or memory limits, containers, a `TMPDIR` per run, `slots: auto`, and a directory copy per slot. `exclusive` doesn't rule out adding weights later.

## Phases

1. **Two worktrees share a host.** `slots`, `exclusive`, `RR_SLOT`, the shared lock, queue rules, per-run takeover, safe cleanup, host choice and fallback for single runs, and reading every holder, so that `rr ps`, `rr unlock` and waiting messages are right from the start. Parallel runs take one slot per host, and already follow the rules for letting others in, or one could keep a run that needs an empty host waiting. Cleanup has to be here, or a sync could delete a directory in use. Before the lock format is final: tests of the queue and takeover rules, on Linux, and with a real rr 0.32 binary in the queue, as holder and as waiter. Demo: two worktrees run at once on one host, an exclusive run waits for both, and two worktrees with `worktree_isolation: false` take turns.
2. **Parallel runs use slots.** Sessions and lanes, exclusive subtasks, pulls, estimates. Demo: 8 shards on a 4-slot host run 4 at a time, and a waiting exclusive run gets in after the current ones.
3. **The rest of the tooling.** `rr monitor`, `rr unlock --slot`, `rr doctor`, docs and end-to-end checks.

Nothing is released until all three are done.

## Existing bugs fixed first

Two gaps exist today with exclusive locks. They're fixed for every lock, as the first commits of this work:
- On a local host, commands in a `depends` group overwrite each other's `job_pgid`. If rr is killed, the host can be freed while one still runs (`lock.go:821-832`).
- Over SSH, a command that can't be recorded still runs (`jobs.go:139-154`).

## Confirmed by the user

- `rr unlock <host>` keeps releasing everything.
- `RR_SLOTS` is 1 for an exclusive run.
- A waiting exclusive run leaves slots idle on one host while it drains.
- Existing sharded tasks on a host where someone sets `slots` above 1 start overlapping without a change to the project, except those that pull the same files. The docs say so, with Playwright as the example.
- `{shard}` in `pull:` is part of this work.

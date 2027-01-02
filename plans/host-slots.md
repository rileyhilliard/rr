# Plan: host slots

Skill: deliver. Profile: deliver. On resume, re-read shared/lane-dag.md before anything else.
plan_graph: /Users/riley/.claude/plugins/cache/claude-essentials/ce/6.4.1/shared/scripts/plan_graph.py
Started: 2027-01-01. Timebox: none. Landing branch: deliver/host-slots.
Gate: `timeout 1500 /private/tmp/claude-501/-Users-riley-Projects-rr/d11a32b4-c3a4-4620-9e9b-de1049c064e8/scratchpad/bin/rrmain verify --exclude-host prod --exclude-host mbp`. Filtered tests: `timeout 1200 /private/tmp/claude-501/-Users-riley-Projects-rr/d11a32b4-c3a4-4620-9e9b-de1049c064e8/scratchpad/bin/rrmain test --exclude-host prod --exclude-host mbp -- <package> -run '<regex>'`. Typecheck: `go build ./... && go vet ./... && go vet -tags integration ./tests/...`.
Runner: `/private/tmp/claude-501/-Users-riley-Projects-rr/d11a32b4-c3a4-4620-9e9b-de1049c064e8/scratchpad/bin/rrmain` (rr built from main, because the installed one has no --exclude-host; remote hosts m4-mini and m1-mini, shared with other runs; it queues by itself).
Worktree setup: `go build ./...`.

## Spec

`plans/rfc-host-slots.md` is the approved spec. Read it in full. A host in `~/.rr/config.yaml` can have `slots: N`, and then up to N runs or subtasks use it at once. `exclusive` asks for the whole host.

In scope: everything in the RFC. Out of scope: its "Not included" section.
Assumptions: implementation lanes write their own tests from the case list in their brief.
Error model: the RFC's table.

## Rules for every lane

- Tests run through rr on m4-mini or m1-mini, never on prod and never with a bare `go test` on this machine: `timeout 1200 /private/tmp/claude-501/-Users-riley-Projects-rr/d11a32b4-c3a4-4620-9e9b-de1049c064e8/scratchpad/bin/rrmain test --exclude-host prod --exclude-host mbp -- ./internal/lock -run 'TestX|TestY'`. Start it in the background if it takes over a minute. rr waits for a free host by itself. Never run `rr unlock`, never poll `rr ps`, `rr monitor` or `rr status` in a loop, never run bare `golangci-lint`.
- Keep runs few: only the tests you changed or could have broken. A test that needs several shells runs them in parallel and finishes in seconds.
- Errors are structured (`internal/errors`), with a code from the RFC's error model and a suggestion the user can act on.
- Shell that runs on hosts has to work in dash, bash, zsh and sh, with GNU and BSD tools. No `local`, no arrays, no unquoted globs that may not match (zsh stops at one), no reliance on word splitting of variables (zsh doesn't).
- Match the style of the surrounding code: comments say why in plain words, short sentences, no em dashes, nothing about the change or the task. Doc comments start with the name.
- Commits are Conventional Commits. Lefthook runs on commit and can't handle a file that's only partly staged.
- Real dependencies in tests: real shells against temp directories (see `connIn`, `scriptedConn`, `queueScriptClient`, `freeLocalLock` in `internal/lock/*_test.go`), no mocks of our own packages.

## Contracts (scaffold commit)

    internal/config/types.go        Host.Slots, Host.SlotCount, TaskConfig.Exclusive
    internal/exec/slot.go           exports RR_SLOT and RR_SLOTS in front of a command (done)
    internal/lock/
      hoststate.go                  what a host says about its lock and queue, in one round trip
      mutex.go                      the host mutex, as shell
      shared.go                     takes, changes and gives up a share of a host
      admission.go                  whether a run may go now, and what the line needs; pure
      usage.go                      who has a host and who waits, for people; Wait and its wording
      queue_info.go                 QueuedRun, a ticket's content
      lock.go                       Acquire, TryAcquire, Lock and its slot methods; wires the above
    internal/parallel/schedule.go   which subtask a host runs next; pure
    internal/sync/prune.go          PruneOptions.GuardRemoval

On the host, under `lock.dir`: the layout in the RFC's "On the host", with these settled details:
- `slot.<n>` files are empty. The run's command is in its `info.json` only.
- There is no `group.<id>` file. A local host's jobs are `jobs` in `info.json` (`LockInfo.Jobs`).
- The group's `info.json` has an extra field `shared` with the capacity, so that a reader of that file alone can tell a shared lock.
- `runs/<dir key>`: the key is a hash of the resolved directory, so one directory can't be in `runs/` twice.
- A ticket from a version with slots always has `real_dir`. One without it is an older rr's.

## Phases

### Phase 1: the parts

Demo: the packages' tests. Nothing uses a shared lock yet.
Scaffold: 7a5bb8cb6c21ede4577460b2f57757d6cf46626a
Test cases: in each brief.

| Lane | Size | Owns files | Reads | Tests | Model | Status | Branch | Done when |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| a | L | internal/lock/hoststate.go, internal/lock/hoststate_test.go, internal/lock/mutex.go, internal/lock/mutex_unix_test.go, internal/lock/shared.go, internal/lock/shared_unix_test.go, internal/lock/shared_script.go, internal/lock/realdir.go, internal/lock/realdir_test.go, internal/lock/takeover.go, internal/lock/takeover_unix_test.go, internal/lock/hoststate_script.go, internal/lock/join_script.go, internal/lock/sharing_stress_unix_test.go | plans/rfc-host-slots.md, internal/lock/remove.go, internal/lock/claim.go, internal/lock/queue.go | | opus | merged | deliver/host-slots-1a | its tests pass under sh, dash, bash and zsh |
| b | M | internal/lock/admission.go, internal/lock/admission_test.go, internal/lock/demand.go, internal/lock/demand_test.go, internal/lock/usage.go, internal/lock/wait_text.go, internal/lock/wait_text_test.go | plans/rfc-host-slots.md, internal/lock/queue.go, internal/lock/queue_info.go | | opus | merged | deliver/host-slots-1b | its tests pass |
| c | M | internal/config/, internal/cli/, internal/exec/, internal/require/ | plans/rfc-host-slots.md, internal/cli/workflow.go, internal/cli/task.go | | opus | merged | deliver/host-slots-1c | its tests pass |
| d | M | internal/parallel/ | plans/rfc-host-slots.md, internal/parallel/schedule.go, internal/parallel/host_loop.go | | opus | merged | deliver/host-slots-1d | its tests pass |

#### Lane a brief

- Goal: the shell and Go that read a host's lock and change a shared one. Nothing calls it yet; lane 2a wires it into Acquire.
- Interface: the stubs in `hoststate.go`, `mutex.go` and `shared.go`. Keep the signatures unless one can't work, and then say so. `plans/host-slots-prototype/` has working shell for the mutex, join and leave: `lib.sh` is the mutex that passed (the first one didn't), `drive3.py` the stress test. Use it as the starting point and not as the style.
- Behavior, mutex:
  - As in the RFC: hard link of a file with the shell's pid to `rr.mutex.<n>`. Left behind means process gone or younger than the guard, and guard older than a few seconds, and still the same pid when read again. Left-behind guards are skipped for the next number, never deleted while anyone could be using the mutex. Where `ps` can't say how old a process is, a live pid is never skipped.
  - A script gets the mutex within about 10 seconds or exits with `exitMutexBusy`. It polls about every 50 to 100 ms where `sleep` takes fractions, otherwise every second.
  - The mutex is released on every exit of the script, TERM, INT and HUP included. Temp files of killed attempts (`rr.mutex.new.*`) and old guards don't pile up: say how you clean them without a race.
  - A host without hard links in that directory (`ln` fails for another reason than existence) reports `exitLockFailed`, not busy.
- Behavior, `joinShared`, under the mutex after writing the whole run directory elsewhere (name it so that `readHostState` and older versions ignore it, and clean up those of killed joins):
  1. No `rr.lock`: make it, write `shared` first, then `runs/`, then claim `info.json` with `set -C` as `claimInfo` does. An older rr takes `rr.lock` with mkdir and no mutex, so either step can lose to it: then leave its lock alone, remove only what this run put there, return joinHeld.
  2. `rr.lock` with `shared`: same capacity, else joinHeld. Repair a half-open or half-closed one (`shared` without `runs/` or `info.json`) first.
  3. Another `rr.lock`: joinHeld.
  4. An overlapping directory among `runs/*/dir`, retired ones included, or a live `r` ticket of `info.Dir` unless resuming: joinSameDir. Compare directories by component: `/a/b` overlaps `/a` and `/a/b/c`, not `/a/bc`. `/` overlaps everything. Reuse `eachTicket` and `dirHash` as `resumeGuard` does.
  5. Lowest free slot, counting retired runs' slots as taken. None: joinFull.
  6. Publish with one rename. keyCommand ran before, in the run directory.
  - The group's `info.json`: pid 0, this run's user, hostname and machine token, `Started` now, command `shared by several rr runs`, and `shared: N`. Check in `info.go` how 0.32 judges such a file: `IsDeadLocalHolder`, `IsLocalProcess`, `SameMachine`, `Ended` and the stale fallback have to say "alive" while the mtime is fresh. `info.go` isn't yours: marshal a struct that embeds `LockInfo`.
- Behavior, `readHostState`: one round trip that prints the lock (kind, capacity, each run's key, dir, slots, retired, heartbeat age by the host's clock, raw info.json), the tickets as `liveTickets` does (own refreshed and rewritten if its content differs, expired and dead local ones left out and removed unless readOnly), and dir resolved. Any file can vanish while it's read: that run is then left out, or read as unreadable, never an error. Frame the output so that no content can be taken for structure. Content limits as in `maxTicketBytes`. An info file that's unreadable has nil raw but still counts as a run with its slots. Tickets come back in `liveTickets` order with their content parsed like `describeTicket`.
- Behavior, resolving dir (`realdir.go`): `pwd -P` of the nearest existing parent plus the rest, `~` and a relative dir from the login directory, trailing slashes and `.`/`..` in the part that doesn't exist handled lexically. A dir that exists but can't be entered resolves through its parent. Nothing resolvable is an ErrLockFailed error. On a case-insensitive filesystem `pwd -P` may keep the case as typed: two spellings are then two directories unless you can settle it cheaply (`/bin/pwd -P`, or comparing with `-ef` under the mutex). Report what you did.
- Behavior, `leaveShared`: under the mutex, only if the run's `info.json` is `holder` and it isn't retired, move the run directory to a name outside `rr.lock`, close the group when `runs/` is empty (an order that a kill partway leaves repairable, and never removes a lock that an older rr just took), delete afterwards. left is false when it isn't ours any more.
- Behavior, `takeOverShared`: the RFC's three steps. Mark `retired` under the mutex after checking holder and staleAfter; stop or check its jobs outside the mutex with the run directory's own guard, reusing `removal`'s guard logic and `jobsMode.step`; then move it out under the mutex. With checkJobs or stopJobs and a job left: removed false. checkJobs is for a run that ended: don't mark it retired while its jobs run, because a run that's `Stopping` keeps its place. An interrupted takeover (retired, no guard) is finished by the next caller. A group whose last run went is closed.
- Behavior, `addSlot` and `dropSlot`: under the mutex, only on a run that isn't retired and has the expected directory. `dropSlot` refuses the last slot (ErrLockFailed, a bug).
- Every command that changes something has to be safe when it runs late, after rr gave up on it and someone else has the host: check holder or directory again under the mutex.
- Older versions: with 0.32, `rr.lock` is removed by `removeLockHeldBy` (rename of the whole thing) when the group's `info.json` is stale, and by `rr unlock` with `rm -rf`. Any step of yours can find `rr.lock` gone.
- Test cases: two joins at once get different slots; capacity reached; other capacity; whole-host lock; same dir, parent, child, sibling with a common prefix; symlinked dir; resuming ticket of the same dir; retired run keeps slot and dir; last leave closes the group; leave when someone else's run is there; join racing the last leave; older rr's mkdir racing the open (a loop with a real `mkdir`+`claimInfo` command); each half-open and half-closed state repaired; takeover of a stale run with a running job (real process), one whose job can't be stopped, one interrupted after the mark; a mutex holder that's stopped (SIGSTOP) keeps others out, one that's killed doesn't; unwritable lock dir; full directory names with spaces and quotes; run directory info unreadable. One stress test, under each shell there is, at most 10 seconds: workers join and leave with kills in between, and it checks that no slot or directory is held twice and the count never exceeds the capacity.
- Mutations: the mutex skips a guard without reading it again; `leaveShared` removes the group without checking `runs/`; the directory comparison is a plain string prefix; a takeover that frees the slot before the job is stopped.
- Out of scope: when to join, take over or leave; anything in lock.go, queue.go, yield.go, heartbeat.go.
- Done when: the tests pass on m4-mini or m1-mini (macOS), and the same test binary passes in a Linux container (`GOOS=linux go test -c`, then run it in `debian:stable-slim` with dash, bash and zsh installed; Docker runs on this machine, and such a container is the one exception to "no tests on this machine". Remove the container after).
- Review: `lane`, because this is a saved on-host format that older and newer versions share.

#### Lane b brief

- Goal: the rules for who goes next, as pure functions over `hostState`, and the words for why a run waits.
- Interface: the stubs in `admission.go` and `usage.go` (`Wait.Describe`, `Usage.FreeSlots`; `ReadUsage` stays a stub for lane 2b). Move `demand` to `demand.go` and the wording to `wait_text.go` if the files get long. Every ticket in `hostState.tickets` is alive and in line order.
- Rules, in the RFC's words under "Queue" and "Waiting on several hosts". Settled details:
  - A ticket with `RealDir` is from a version with slots, one without is an older rr's and needs the whole host. `Slots` under 2 needs the whole host too.
  - Set aside: a ticket with `RealDir` that overlaps the directory of a run on a shared host (retired runs count too); and a ticket that isn't resuming while a resuming ticket has the same `dirHash` or an overlapping `RealDir`.
  - An older rr's ticket doesn't count when a set-aside ticket is ahead of it that 0.32's own rules (`contenders` in queue.go) would still wait for. 0.32 skips only a non-resuming ticket whose exact dirHash has a resuming one. A ticket with no dirHash at all waits for everything ahead of it.
  - `Elsewhere` tickets don't count while the host is shared. On a free host and under one run's lock they do.
  - `admit`: whole lock: WaitHeld. idleOnly and the host is shared: WaitHeld. A run's directory overlaps, or a resuming ticket other than its own wants the directory back and r isn't resuming: WaitSameDir. Shared and r needs it whole: WaitExclusive. Shared at another value: WaitSlotsValue. `noPlace` skips the line. Counted tickets ahead: on a shared or free host r goes when it and all of them share at the same value and free slots (r.slots on a free host) exceed their number. Otherwise WaitFull when no slot is free, else WaitInLine. r that needs the host whole goes on a free host when nobody counted is ahead.
  - `demand(self)`: counted tickets as above, without those of self's directory (same dirHash or overlapping RealDir). self has the whole host: any of them means DemandHost. Shared: any that needs the host empty (whole, or another value) means DemandHost; else more of them than free slots means DemandSlot.
  - `dirsOverlap`: by path component. `/` overlaps everything. An empty dir is unknown and overlaps nothing, but equal dirHashes still count as the same.
- `Usage.FreeSlots`: free slots minus counted tickets that want one; 0 as documented on it. `SlotCount` of the connection when the host is free. Base it on `hostState`, which has `dir` resolved.
- `Wait.Describe`: one sentence without a full stop, for the cases in the RFC ("Runs that share a remote directory", "Different `slots` values"). It names the host, the reason, and the holders: the first two with `LockInfo.Describe` and then "and N more". For `slots_value` it has both numbers. For `same_dir` it names the directory and the other run's command; the CLI adds the advice about `sync.worktree_isolation`. For one exclusive holder keep today's wording as it is in `lockWaitMessage` in `internal/cli/workflow.go` ("the lock on X: ..."). Unknown holders read "holder unknown".
- Test cases: a table per rule, with one row per branch and a near miss; then the RFC's stuck cases as whole-queue rows: an exclusive run waiting behind 3 sharers isn't passed by a later sharer; a set-aside ticket is passed; old ticket behind a set-aside new one; old, exclusive and resuming tickets of overlapping directories together. Add a property test: for thousands of random queues with a fixed seed (mix of old, new, sharing at 2 values, exclusive, resuming, elsewhere, overlapping dirs), simulate runs finishing and check that everybody gets in eventually, never more than capacity at once, never overlapping directories, and no sharing run passes a counted exclusive one. Model 0.32's side with `contenders`. This test is the point of the lane; if it finds a hole in the rules above, fix the rule and report it.
- Mutations: set-aside tickets still count; the old-ticket exception removed; `free > ahead` written as `>=`; Elsewhere ignored on a free host.
- Out of scope: reading from the host, writing tickets, calling any of it.

#### Lane c brief

- Goal: the config keys, the flags, and the slot variables in every command's environment.
- Config:
  - `hosts.<name>.slots`: 1 or more, explicit 0 or negative is a config error naming the host (the field is a pointer for that), also on `local: true` hosts. A non-integer fails like other typed fields do. Find every place that validates, copies, merges, prints or documents host fields in Go code (host add/list/show, `rr status`, init, migrations), and carry it where siblings like `shell` or `require` are carried.
  - `tasks.<name>.exclusive`. Allowed on every kind of task.
  - `{shard}` and `{shards}` in `pull:` (`src` and `dest`) as in `run:`. Filled per shard in `shardInfos`; 1 and 1 in every run that isn't split (single runs, `--local`, repeats, dry run, a plain `rr <task>` of a task with `shards:`). Same rule as `SingleRun` for a task without `shards:`, where the text stays as it is. Cover each path where a task's `Pull` is read (`grep -rn '\.Pull' internal/cli`).
- Exclusive:
  - `--exclusive` on `rr run`, `rr exec` and every task command, sharded and parallel ones included. `--exclusive=false` overrides the config. It's an error nowhere: with `--local` and no local host it does nothing.
  - A single run is exclusive when its task is, or when any task in its `depends` chain is, recursively, parallel groups too.
  - In a parallel or sharded run a subtask is exclusive when it, its parent at any level, or anything in its own `depends` is. Set `parallel.TaskInfo.Exclusive`; lane d uses it. `--repeat` too.
  - `WorkflowOptions.Exclusive` goes to every `lock.Acquire`, `lock.TryAcquire` and `lock.JoinQueue` of that run as `lock.WithExclusive(...)`. `rr prune` and `rr host remove` pass `WithExclusive(true)`. `rr sync` doesn't.
- Slot variables: every command a run executes is wrapped with `exec.Slot.Export`, and its env goes through `Slot.Env` first, so rr's values win over `env:` from hosts, tasks and project. The slot comes from `ctx.Lock.Slot()` (nil-safe, 0 of 1 for now). Paths: `rr run`, `rr exec`, single tasks, steps, `setup`, `depends` stages, local runs with and without a local host, `--tty`, `--repeat`. `internal/parallel` is lane d's. `exec.ExecuteOptions` or the like gets a Slot field. Requirement checks and provisioning don't need it. Don't put the exports into the command that's shown, logged, matched for the test framework, or recorded in the lock.
- Output: the `lock` phase's `complete` event and the result's `details` get `slot` and `slots`, only when the host has more than one slot configured or the lock is shared, so existing output stays the same. Single runs here; lane d owns subtask results' types but not their JSON in `internal/cli`, which needs `slot`/`slots` per subtask from a `TaskResult.Slot rrexec.Slot` field that lane d adds: leave that for phase 3.
- `rr doctor`: nothing here.
- Mutations: `--exclusive=false` ignored when the config says true; exclusive in a nested `depends` group missed; env's `RR_SLOT: 9` wins; `{shard}` filled in `src` but not in `dest`.
- Out of scope: docs, the loadbalance passes, wait wording, `rr ps`/`unlock`/`monitor`.

#### Lane d brief

- Goal: the scheduler can hand one host several subtasks at once. The host loop still runs one at a time; lane 3b changes that.
- Interface, in `schedule.go` (split pure helpers into `internal/parallel/pull_overlap.go` and `internal/parallel/hold.go`):

      // hold is how a host's lock is held, which decides what may run there.
      type hold int
      const (
          holdWhole  hold = iota // one subtask at a time
          holdShared             // several, up to the host's slots
      )
      newSchedule(tasks []TaskInfo, hosts []string, maxRunning int, slots map[string]int) *schedule
      holdFor(host string) (h hold, ok bool)        // how to lock host for what it would run next; ok false when nothing may run there
      take(host string, h hold) *scheduledTask      // the host's next subtask, its first or one beside those it runs
      outlookFor(host string, h hold) outlook       // plus otherHold: what's left for host needs its lock held the other way
      finish(task)                                  // as now, but the task keeps its pull paths
      pulled(task)                                  // its files are here, or it had none
      keptApart() bool                              // whether pull paths ever kept a host from starting a subtask beside another

- Behavior:
  - A host with 1 slot is always held whole and runs everything in today's order. All existing scheduler tests keep passing with at most a changed signature.
  - On a host with more slots, holdWhole gets only exclusive subtasks and holdShared only the others. `holdFor` goes by the task the host would run next. A host goes on with its current kind while there are subtasks of it; then `otherHold`.
  - Another subtask beside those a host runs: only when held shared, fewer than min(slots, 5) run there (name the 5: sshd allows 10 sessions on one connection and rr needs up to 5 itself), no pull overlap with one that runs there or still pulls, and more subtasks are pending that could start than hosts could still take a first one. Such a host is up, not held up, runs nothing, and may run one of them; it doesn't need a worker yet. So subtasks spread before they double up.
  - `maxRunning` still bounds all running subtasks over all hosts.
  - `planned` and `busyFor`: a host's next free moment is when its first lane frees, with min(slots, 5) lanes for shared and one for whole. Assigning a task fills the lane that's free first.
  - Pull overlap (`pullsOverlap(a, b []config.PullItem) bool`): a literal path compares by component (equal, inside or around), one with a wildcard (`*`, `?`, `[`) by its text before the first wildcard, as the RFC says. `./a` is `a`, `a/` is `a`. An absolute or `~` path against a relative one can't be told apart: overlap. Two tasks without pulls never overlap. A subtask that overlaps waits for a later turn; another that doesn't overlap may go before it on that host.
  - While a subtask can't start only because of an overlap, `outlookFor` says mustWait, and `pulled` wakes the waiting host.
- `host_loop.go`, `worker.go`, `orchestrator.go`: keep one at a time. Before locking, ask `holdFor`, lock with `lock.WithExclusive(h == holdWhole)`, take with that hold, and on `otherHold` release and lock again the other way (`WithReturn` applies). Call `pulled` after `afterTask`. `newSchedule` gets `config.Host.SlotCount()` per host. `lock.Lock.Slot()` goes through `rrexec.Slot.Export` and `Slot.Env` into `fullCommand` and `local_worker.go`, setup commands included; `TaskResult` gets `Slot rrexec.Slot`. Don't change the shown or logged command.
- Test cases: a row per behavior above; spread before doubling with 3 hosts and 2, 3, 4 and 7 subtasks; one host held up; exclusive and shared mixed on one host and on two; max_parallel 2 on a 4-slot host; overlap keeps apart and `pulled` frees; estimates with lanes; a putBack while another subtask of the host runs; no subtask is ever lost or run twice under random take/finish/putBack/exclude/markDown sequences (fixed seed).
- Mutations: the spread rule off by one; `finish` frees pull paths; an exclusive subtask handed to a shared host; `atLimit` counted per host.
- Out of scope: running lanes concurrently, `AddSlot`, `Demand`.

### Phase 2: two runs share a host

Demo: two worktrees run at once on one host, an exclusive run waits for both, and two worktrees with `worktree_isolation: false` take turns.
Depends on: phase 1
Scaffold: bee2baad2690d635b9ec8858aa8080d3fa711f4c

| Lane | Size | Owns files | Reads | Tests | Model | Status | Branch | Done when |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| a | L | internal/lock/lock.go, internal/lock/attempt.go, internal/lock/abandoned.go, internal/lock/slots.go, internal/lock/yield.go, internal/lock/heartbeat.go, internal/lock/queue.go, internal/lock/claim.go, internal/lock/remove.go, internal/lock/info.go, internal/lock/errors.go, internal/lock/scaffold.go, internal/lock/share_run_unix_test.go, internal/lock/share_line_unix_test.go, internal/lock/slots_unix_test.go, internal/lock/lock_test.go, internal/lock/lockdir_test.go, internal/lock/wait_test.go, internal/lock/stalled_test.go, internal/lock/stalled_regressions_test.go, internal/lock/release_test.go, internal/lock/queue_test.go, internal/lock/yield_test.go, internal/lock/testing/ | plans/rfc-host-slots.md, internal/lock/hoststate.go, internal/lock/shared.go, internal/lock/admission.go | | opus | merged | deliver/host-slots-2a | its tests pass |
| b | M | internal/lock/held.go, internal/lock/held_unix_test.go, internal/lock/usage.go, internal/lock/read_usage.go, internal/lock/read_usage_unix_test.go, internal/lock/release_runs.go, internal/lock/release_runs_unix_test.go, internal/lock/holder_test.go, internal/lock/queue_info.go, internal/lock/queue_info_test.go, internal/cli/ps.go, internal/cli/ps_text.go, internal/cli/ps_test.go, internal/cli/unlock.go, internal/cli/unlock_test.go, internal/cli/commands.go | plans/rfc-host-slots.md, internal/lock/hoststate.go, internal/lock/shared.go | | opus | merged | deliver/host-slots-2b | its tests pass |
| c | M | internal/lock/guard_removal.go, internal/lock/guard_removal_unix_test.go, internal/sync/, internal/cli/sync.go, internal/cli/workflow.go, internal/cli/lock_wait.go, internal/cli/lock_wait_test.go, internal/cli/shared_cleanup_unix_test.go, internal/parallel/worker.go | plans/rfc-host-slots.md, internal/lock/mutex.go, internal/lock/shared.go | | opus | merged | deliver/host-slots-2c | its tests pass |
| d | M | internal/monitor/, internal/cli/monitor.go, internal/cli/monitor_once.go, internal/cli/monitor_once_test.go, internal/cli/monitor_watch.go, internal/cli/doctor.go, internal/cli/doctor_test.go, internal/doctor/ | plans/rfc-host-slots.md, internal/lock/shared.go | | opus | merged | deliver/host-slots-2d | its tests pass |

#### Lane a brief

- Goal: `Acquire`, `TryAcquire`, `Yield`, `Release` and the rest of `Lock` work on shared hosts. Lanes b, c and d work at the same time on reading usage, cleanup and monitor.
- One attempt at a host, for both `Acquire` and `TryAcquire`:
  1. `readHostState` with the run's ticket. One round trip replaces today's stat, cat and queue reads.
  2. Take over what's abandoned: a whole lock as `stealAbandonedLock` does today (same rules, warnings and thresholds), and each run of a shared lock by the same rules through `takeOverShared`: ended runs once their jobs are done, or after `leftoverLimit`; others when their heartbeat is older than `lock.stale`; a run someone began to take over is finished at once. Keep one copy of these rules.
  3. `admit`. If it says no, that reason becomes the `Wait`.
  4. Take it: `takeFreeLock` for a whole host, unchanged on the host, `joinShared` for a share.
- A run shares when `conn.Host.SlotCount() > 1` and `WithExclusive` isn't set.
- With `slots: 1` everywhere nothing changes on the host except tickets' JSON: same files, same warnings, same events, same order. The existing tests are the proof, so change one only where it depends on which commands are sent or how many, and name each in your report.
- Tickets: `JoinQueue` and every other ticket writer fill `Slots` and `RealDir`. Refreshing rewrites a ticket whose content changed. `CountOn(false)` sets `Elsewhere`. A dir that can't be resolved is an ErrLockFailed error for a run that wants to share, and for a whole-host run the ticket carries the dir as it is.
- `Lock`: for a share, `Dir` is the run's own directory, so the heartbeat, `stillOurs`, `UpdateCommand`, `SetJobPGID`, job records and `Stopping` work on it. The heartbeat also touches the group's `info.json`, only while the run is still there. A retired run counts as lost at the next check, whatever its `info.json` says. `Release` uses `leaveShared`; a command still cleaning up keeps the run, marked `Stopping`, with its slots and directory, as today.
- `Slot`, `Shared`, `AddSlot`, `DropSlot`, `Demand` as documented on the stubs in lock.go. `AddSlot` takes none while a counted ticket wants a slot or the host: reading the state and then adding under the mutex is good enough. Safe to call from several goroutines. All of them are no-ops on a nil lock and on a whole-host lock, except that `Demand` answers DemandHost when `Yield` would yield.
- `Yield` on a share: gives up all its slots when `demand` isn't DemandNone, writes its `r` ticket first (behind the last counted ticket, as today), and comes back with one slot. Runs of its own directory are held back meanwhile: that's the `r` ticket check in `joinShared`. `yielded` is false when nobody needs anything from it.
- `ErrLocked` from `TryAcquire` becomes a `*HeldError{Wait Wait}` with `errors.Is(err, ErrLocked)` still true, so load balancing knows why.
- The lock timeout error: code ErrLock, `Lock timeout after 5m0s: <Wait.Describe>`, and advice that fits the reason: for one holder as today; never advise `rr unlock` when that would stop several healthy runs without saying so; for `slots_value` to set the same value on every machine; for `same_dir` nothing about slots. `ForceRelease` and the readers in held.go are lane b's.
- Race: an exclusive run that finds the host free can lose it to an older rr or a joiner between reading and mkdir. That's today's `exitLockHeld`: try again.
- Test cases, with real shells and two or more `Connection`s on one temp lock dir: two dirs share and get slots 0 and 1; third waits at slots 2 and goes when one leaves, in line order; same dir waits although a slot is free, and others pass it; parent and child dirs; `slots` 2 against 4; exclusive waits for sharers, and a later sharer waits for the exclusive one; an exclusive holder blocks sharers; killed local sharer reclaimed at once, with its job still running only after that ends; stale sharer taken over while the other keeps its slot and its heartbeat; the one taken over reports `Lost` and its `Release` leaves everybody alone; last sharer leaves and an older rr's `mkdir` takes the host; an old rr waiting (today's ticket format, no JSON fields) holds new sharers back; yield for an exclusive run, for a sharer when full, not for a run of its own directory; yield and resume keeps same-directory runs out; AddSlot, DropSlot, Demand; ctx ends in each kind of wait; Stopping run on a shared host; a host with `slots: 1` leaves no `shared`, `runs` or `rr.mutex.*` files behind.
- Mutations: heartbeat touches only its own file (the group goes stale under the others); takeover of one stale sharer removes `rr.lock`; the exclusive run ignores tickets; `Release` of a retired run frees a slot someone else has.
- From lane 1b: a run whose `slots` is 1 by config (not by `--exclusive`) that meets a shared host waits for WaitSlotsValue, so the message has both numbers; `request` can't tell them apart, so you do. The simulation in admission_test.go calls `contenders` and `resumingDirs`: if they have to go from queue.go, move them into that test file, they're what 0.32 does. `demand` already judges the line as it will be after the yield, so `joinToResume` shouldn't do that again.
- From lane 1a: a shared lock can be left without any run by a removal that was cut short, and then an exclusive run would wait forever: call `closeEmptyShared` when the state shows one. `keyCommand` runs inside the new run directory, so its key path has to be relative. A `retired` run has lost the host, so `stillOurs` has to look for that file too. `info` of the caller is changed by `joinShared` (`Started`), and the raw JSON it wrote is what `leaveShared`, `addSlot` and `dropSlot` compare, so keep those bytes up to date after every write of `info.json` (`UpdateCommand`, `SetJobPGID`, `Stopping`).
- Lane 1a's author fixes five review findings in mutex.go, join_script.go, shared.go, shared_script.go and takeover.go while you work, without changing a signature. Don't touch those files.
- Review: `lane`, because every run depends on it.

#### Lane b brief

- Goal: everybody who asks who has a host gets every holder: `rr ps`, `rr unlock`, and the read functions in held.go.
- `ReadUsage(conn, cfg)`: from `readHostState` in read-only mode. Leaves out stale runs, and ended ones with no job left (as `IsHeld` decides it, asking about jobs only for runs that have ended). Holders sorted by `Started`, oldest first. `Waiting` in line order. A whole lock without readable info is Held without Holders. `Usage.FreeSlots` (lane 1b) reads only `Usage.state`, so runs that are left out have to be left out there too, and a stale whole lock makes the state free.
- `IsLocked`, `IsHeld`, `GetLockInfo`, `GetLockHolder`, `Find`, `Holder`, `ListQueue`: same meaning for a shared lock. `GetLockInfo` gives the longest-running live run, never the group's placeholder. Build them on ReadUsage where that's simpler, and delete the ones nobody calls any more (search the whole repo, tests and `internal/lock/testing` included). Keep the number of round trips of `rr ps` at or below today's.
- `ReleaseRuns(conn, cfg, slot *int) (released []Holding, err error)` in release_runs.go replaces `ForceRelease` in the CLI (remove that function from lock.go in your report's change list if nothing else uses it; lock.go is lane a's). nil slot: everything, as `rr unlock` does today, whatever the state, stale and half-open locks included. With a slot: only the run that has it, moved out under the mutex; the others stay. A slot nobody has is an ErrHostNotFound-style answer, no error code for "locked": report `not_locked` with the slots that are in use. On a host held whole, slot 0 is that run.
- `rr unlock [host] --slot N`: needs one host (error with `--all`, or with several hosts and none named). JSON per host gets `released: [...]` with each run's user, hostname, command, dir, slots, next to today's `holder` (the longest-running). Pretty lists each run on its own line when there's more than one.
- `rr ps` JSON: the fields in the RFC's table, nothing renamed or removed. `holders[]` entries have PsRun's fields plus `slots`. `holder` is `holders[0]`. `slots` and `free_slots` are always there on hosts that answered. `waiting[]` gets `slots_wanted`? No: only `exclusive` (it needs an empty host). Pretty: today's line for a host held whole or with `slots: 1`. For a shared one: `mini: busy, 2 of 4 slots used` and a line per run below it, then the waiting ones. Update `--help` text and examples.
- Test cases: every state from 1a's list read back (shared with 0, 1, n live runs; one stale; one ended with and without a job; retired; group half open); ps JSON for free, whole, shared, exclusive waiting, other slots value; unlock all, one slot, free slot, slot of a whole lock; unlock while a run joins.
- A run that has the whole host is reported with `slots: [0]` and the host with capacity 1, as `rr monitor` does (lane 2d, `internal/monitor/lock_section.go`). Its rules for which runs count are the same ones you need: keep the two in agreement.
- Lane 1a's author fixes review findings in shared.go, shared_script.go, takeover.go, join_script.go and mutex.go while you work, without changing a signature. Don't touch those files; put new shell in yours. Removing one run is `leaveShared`'s or `takeOverShared`'s job already.
- Mutations: the group's placeholder shown as a holder; a stale sharer counted in used slots; `--slot` removes the group while another run is there.

#### Lane c brief

- Goal: cleanup never removes a directory in use on a shared host, and single runs say why they wait.
- `GuardRemoval` in guard_removal.go: as documented on it. Under the mutex it resolves target like run directories are resolved, compares with every `runs/*/dir` except this run's own (retired ones included), and only then runs the script, still under the mutex. It also refuses a directory that the run itself works in or that contains it. `moveToTrashScript` is instant (a rename), so holding the mutex is fine; say so where it's called. When the lock is gone or retired, it refuses too.
- sync: `moveToTrash` uses the guard. `inUse` means the directory is skipped silently, isn't reported as removed, isn't an error, and the pass goes on. `SyncOptions.GuardRemoval` reaches `Prune`. Set it in `internal/cli/sync.go`, `internal/cli/workflow.go` and `internal/parallel/worker.go` from the run's lock next to `HoldsLock`. Look for everything else a sync deletes outside its own directory, and everything that assumed the lock means nobody else is on the host (`grep -rn "HoldsLock\|holds the\|host's lock" internal`): fix what breaks with sharing, in your files, and report the rest. `rr prune` and `rr host remove` hold the whole host and need no guard.
- Wait wording for single runs in `internal/cli/workflow.go`, moved to `internal/cli/lock_wait.go`: `lockWaitMessage` uses `Wait.Describe`; events get `reason`, `slots` and all holders in `details.holders` (today's fields per holder, plus `slots`), with today's output unchanged for a host held by one exclusive run. For `same_dir`, when the project has `sync.worktree_isolation: false`, or the host's `dir` has no `${PROJECT}`, add the sentence from the RFC. `internal/parallel/worker.go`: `reportLockWait` and `reportYield` get the same wording.
- Test cases: run A in directory X on a shared host, run B's sync wants to prune X (gone worktree): X stays, B's sync succeeds; same with X's subdirectory and parent; A finished: X is pruned; A joins while B prunes; guard with quotes and spaces in names; the wait message per reason; JSON of the waiting event for one holder unchanged.
- Mutations: the guard checks before taking the mutex; the guard ignores retired runs; a skipped directory is reported in `pruned`.

#### Lane d brief

- Goal: `rr monitor` shows used and total slots with each run, and `rr doctor` knows about slots.
- The collector reads the lock in the last section of one batched command. Extend that section for a shared lock: per run its heartbeat, idle check (as `idleLine` does), slots and `info.json`. Keep it one shell command that works in every login shell rr supports, cheap enough to run every second or so, and bounded in output. A run counts by the same rules as today (stale, ended and idle ones don't). The placeholder in the group's `info.json` is never shown.
- `HostLockInfo` gets every run. TUI: with one run that has the host whole, today's look. Shared: `2/4 slots` and a line per run with command and duration, in the card as far as it fits ("+1 more") and in full in the detail view. Follow the existing layout helpers and their width tests. JSON of `rr monitor --once` and `--watch`: today's fields stay and mean the longest-running run; add `slots`, `slots_used` and `runs[]`.
- doctor: warns when a host has `slots` over 1 while `lock.enabled: false` makes it meaningless, and the existing `worktree_isolation: false` warning also says those worktrees can't share slots. Both with the existing check types and a fix the user can act on.
- Test cases: section parsing for free, whole, shared with 1 and 3 runs, one stale, one ended, garbage and truncated input, commands with newlines and quotes; the command run for real under sh, dash, bash and zsh against a lock dir made with the files from the plan's Contracts; card and detail at narrow and wide widths.
- Mutations: placeholder shown as a run; a stale run counted; the section separator inside a command splits the section.

### Phase 3: parallel runs and host choice

Demo: 8 shards on a 4-slot host run 4 at a time, and a waiting exclusive run gets in after the current ones.
Depends on: phase 2

| Lane | Size | Owns files | Reads | Tests | Model | Status | Branch | Done when |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| a | M | internal/cli/loadbalance.go, internal/cli/loadbalance_wait.go, internal/cli/loadbalance_slots_unix_test.go, internal/cli/loadbalance_test.go, internal/cli/loadbalance_wait_test.go, internal/cli/workflow.go, internal/cli/lock_wait.go | plans/rfc-host-slots.md, internal/lock/usage.go, internal/lock/queue.go | | opus | merged | deliver/host-slots-3a | its tests pass |
| b | L | internal/parallel/, internal/cli/parallel.go, internal/cli/parallel_pull.go, internal/cli/parallel_test.go, internal/cli/parallel_slots_unix_test.go | plans/rfc-host-slots.md, internal/parallel/schedule.go, internal/parallel/host_loop.go, internal/lock/slots.go | | opus | merged | deliver/host-slots-3b | its tests pass |
| c | M | tests/integration/ | plans/rfc-host-slots.md, tests/integration/README.md, tests/integration/parallel_yield_test.go | | opus | merged | deliver/host-slots-3c | its tests pass |

#### Lane a brief

- Goal: a run with several hosts takes an idle one first, then a free slot, and waits on the right ones.
- `tryHosts`: first pass over the hosts in order with `WithIdleOnly`, keeping connections; the second pass over those that are shared with something free, in the same order. A host that's refused in pass one for a reason that a second try can't change (held whole, other value, same dir) isn't asked again in pass two: `HeldError.Wait` says so. An exclusive run does one pass. One host or `--host` needs one attempt, not two. Hosts after the first idle one aren't contacted, as today.
- Waiting: joins every busy host's queue. A run that needs an empty host (exclusive, or another value: per host, it depends on that host's `Slots`) counts on one: the host with the fewest active runs, ties by order; `CountOn(false)` on the others. If that host drops out of the wait, it picks again. A sharing run counts everywhere.
- Messages and errors: per host all holders and the reason. `holders[]` in events and errors has one entry per holder with `host` and `slots`, and `reason` per host. Keep today's output for hosts with one exclusive holder. Refresh the spinner's text when who holds the hosts changes, if that's cheap with what each poll returns.
- `resolveAllLockedAction` and `machineBusy`: any holder on this machine counts, on every host.
- Test cases: idle second host beats a free slot on the first; free slot on the first beats a full second; exclusive skips a shared host and waits; counting on the one with fewest runs, and picking again after it drops; another run joins the host that isn't counted on, and can't join the one that is; fallback `always` with a holder on this machine who isn't the longest-running one; same directory on host one goes to host two.
- Mutations: pass two before pass one is over; the exclusive run counts on all; `machineBusy` looks at the first holder only.

#### Lane b brief

- Goal: one parallel run uses several slots of a host at once.
- Structure: one goroutine per host stays in charge (the session: connection, lock, sync, setup, heartbeat, decisions) and owns all its state. A lane is a goroutine that runs one subtask in one slot and reports back to it: command, output, result, pull. The session starts a lane when `schedule.take` gives it a subtask and it has a slot for it: a slot of its own that's free, else `AddSlot`. So no locks are needed around sync and setup state.
- Order per session: lock for `holdFor`; sync once before the first lane; `setup` commands only while no lane runs, as the RFC says (finish those running, run the setup, go on); `CheckTask` as today.
- After each subtask: `Demand`. DemandHost: start nothing more, let lanes finish, pull, then `Yield`. DemandSlot: give one slot back with `DropSlot`, or `Yield` when it's the only one. Also look while waiting for lanes, every few seconds at most, so an exclusive run that comes while all lanes are busy is noticed when the first one ends, not later.
- A slot that's free and has nothing to run goes back after `slotSettleTime`-like patience. The last one goes with the lock, as today.
- `RR_SLOT` is the lane's slot. Setup gets the session's first slot. An exclusive subtask gets 0 of 1.
- Exclusive subtasks: `otherHold`, then release and lock again as a yield does, never in place.
- Everything that assumed one task per host: `UpdateCommand` names all running subtasks (`lint, test`); `hostWorker.sampler` (load per subtask: with several at once it's the host's load during that subtask, say so in the doc comment); `reportUnavailable` and `leaveWithTask` for several subtasks in hand when the connection dies or the lock is lost (each goes back exactly once, the host is reported once); `failedCheck`; `othersAtWork`; fail-fast and Ctrl+C stop every lane and wait for them; `afterTask`'s pull runs while the lane keeps its slot and its pull paths; output and summary with several tasks running on one host; `PhaseDurations` per host stay sums of wall time that don't count overlapping lanes twice where that would mislead (say what you chose); history timing: a duration measured beside others is longer, so check what `history.go` feeds the scheduler and the `--pretty` estimates, and record it the same way, since the next run will share again.
- From lane 1d: an idle host without a worker still holds back a second subtask on the others, so call `startSpares` when a lane gets mustWait. Call `pulled` after every `finish`. `take` decides in one step, so asking from several goroutines is safe.
- SSH sessions: at most 5 lanes. Canceling opens another session to stop a command (`pkg/sshutil/exec.go`): those go one at a time per connection, in `internal/parallel`, unless sshutil already does. sshd's default MaxSessions is 10.
- A warning, once per run, when `keptApart()` says pulls kept subtasks from running together: names the task and suggests `{shard}` in `pull:`, or different paths.
- CLI: `slot` and `slots` per subtask in the JSON results when the host has more than one slot, and in the subtask events.
- Test cases, with a local host with slots and real commands: 8 subtasks on 4 slots, never more than 4 at once, each slot number free of overlap (the commands themselves record start and end per `RR_SLOT`); two hosts spread first; setup runs once and alone; two different setups; an exclusive subtask runs alone; an exclusive run from another process gets in after the running subtasks and the parallel run comes back; a sharing run from another directory gets a slot; pulls with the same path stay correct and apart, with `{shard}` they overlap; fail-fast; Ctrl+C with 4 lanes leaves nothing running and no lock; lock lost with 3 lanes; connection lost with 3 lanes over SSH to the in-process server; max_parallel 2 on 4 slots; `slots: 1` output byte for byte as before.
- Mutations: setup while a lane runs; DemandHost ignored until the queue of subtasks is empty; a lane's slot dropped before its pull is done; two lanes with one slot number.

#### Lane c brief

- Goal: proof on real SSH, on Linux, and with an old rr.
- The Docker SSH server of `./scripts/ci-ssh-server.sh`. Tests run the built binary (`buildRRBinary`, `runRRBinary`), each with its own `lock.dir`.
- rr 0.32.2: built once per test run from the tag when the repository has it, else downloaded? CI checks out shallow: use `go install github.com/rileyhilliard/rr/cmd/rr@v0.32.2` into a temp GOBIN, which works everywhere with the module proxy. No skips (CI fails on them).
- Test cases: two checkouts share the host and overlap in time (the commands record it on the host), with slot numbers 0 and 1; same checkout twice takes turns; exclusive in between; 0.32.2 holds the host and a new run with slots waits for it and then goes; new runs share and 0.32.2 waits, gets in when they're gone, and no new run passes it; 0.32.2 and new runs with overlapping directories and a resuming one don't get stuck; a sharer whose machine is gone (kill -9 of rr with its SSH connection) goes stale with a short `lock.stale` and only its command is stopped; a sync that prunes leaves a directory that's in use; a 12-shard run on a host with 8 slots stays within sshd's session limit; `rr ps`, `rr unlock --slot`.
- A stress test of at most 30 seconds: 6 clients, slots 3, random mix of sharing, exclusive and kills, checking from the commands' own records that slots and directories never overlap and nobody waits forever.
- Keep the whole set under about 90 seconds of wall time: run tests in parallel with separate lock dirs.

### Phase 4: docs and end-to-end checks

Demo: `./scripts/e2e-test.sh` passes, and the docs explain `slots`, `exclusive`, `RR_SLOT` and `RR_SLOTS`.
Depends on: phase 3

| Lane | Size | Owns files | Reads | Tests | Model | Status | Branch | Done when |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| a | M | docs/, README.md, CHANGELOG.md, plugins/, .claude/CLAUDE.md, internal/cli/setup_guide.md | plans/rfc-host-slots.md | none, prose | opus | merged | deliver/host-slots-4a | every document that says how hosts are shared is right |
| b | S | scripts/e2e-test.sh | plans/rfc-host-slots.md | the script itself | opus | pending | | the script passes |

#### Lane a brief

- Started before the code it describes is merged: the RFC is the source for behavior, and the code in the base for names, flags and messages that are there. Write for the finished feature. Don't quote output that isn't built yet beyond what the RFC fixes; list every such claim in your report, so it can be checked against the real thing at the end.
- Load the `ce:writer` guidance (/Users/riley/.claude/plugins/cache/claude-essentials/ce/6.4.1/skills/writer/SKILL.md, The Engineer persona) and `~/.claude/skills/ai-slop-writing/SKILL.md`. Plain words, no marketing, no em dashes.
- Find every place that says a host runs one thing at a time, describes the lock, `rr ps`, `rr unlock`, `rr monitor` or `rr doctor` output, lists `RR_*` variables, `{shard}`, task or host keys, or `max_parallel` (grep, not memory). Fix what slots change; leave the rest alone.
- docs/configuration.md is the main place. A section "Running several things on one host" that starts from what the user has and wants: when it helps (suites that wait or use a few cores, memory to spare) and when it doesn't (a suite that already uses every core just gets slower); `slots` on the host; how to pick N (measure one run's peak memory and CPU, leave headroom, start with 2); `RR_SLOT` for ports, databases and temp dirs, with one example each; `RR_SLOTS` to divide cores, with why it's 1 in an exclusive run; `exclusive` and `--exclusive[=false]`; who waits for whom (same remote directory, `worktree_isolation: false`, a dir without `${PROJECT}`, different `slots` values, older rr); parallel tasks and shards fill free slots on their own, at most 5 on one host, and what that changes for an existing sharded task: shards now overlap in one directory. Playwright's blob reporter empties `blob-report` before it writes, so show the fix with `{shard}`. `{shard}` in `pull:`, and that subtasks pulling overlapping paths are kept apart. A `setup` or `setup_commands` that makes one database per slot has to cover them all, as setup runs once per host. Commands in a `depends` parallel group share one slot. Worth a table of "what you see" to "what to do" in docs/troubleshooting.md.
- Update rr on every machine that shares a host before setting `slots`, and why: an older rr needs the host empty, and one that takes over a stale shared host doesn't stop the old jobs.
- CHANGELOG under [Unreleased]: Added for users, in the file's style, with (#388), plus Fixed entries for the two bugs in the RFC's "Existing bugs fixed first". Anything in docs/MIGRATION.md? Only if an existing setup behaves differently without touching its config; check the RFC and say what you found.
- docs/ARCHITECTURE.md and .claude/CLAUDE.md: the lock layout on the host, sessions and lanes, the placement rules. Keep CLAUDE.md's entries as short as their neighbors. Plugin skill (plugins/rr/): what an agent needs: the config keys, flags, `slot`/`slots` in results, `reason` and holders in waiting events, `rr ps` fields, `rr unlock --slot N`. Follow the repo's rule for the plugin's version if there is one.
- docs/examples/global-config.yaml: `slots`, commented like its neighbors.
- site/ isn't yours. Report the statements there that slots make false.

#### Lane b brief

- Goal: the end-to-end script covers slots on a real host without changing the user's `~/.rr/config.yaml`.

## Log

- Plan critique skipped: the RFC had two (Opus, Codex astra), and all 20 findings are in it.
- Two existing bugs from the RFC are fixed in the first two commits.
- 1b accepted: a run is also set aside behind an earlier ticket whose directory overlaps its own, or a run in /a could starve behind /a/b and /a/c. `demand` judges the line as it will be once the run has yielded. `Wait.Describe` is a phrase that follows "Waiting up to 5m for".
- Lane 2d started before phase 1 was done: it needs only the on-disk layout. Its base is the commit named in its prompt, not phase 2's scaffold.
- 2d accepted: in the monitor's JSON a run with the whole host reports `slots: 1` and `runs[0].slots: [0]`. `rr ps` (2b) must report the same. The worktree warning mentions slots only for hosts that have more than one.
- Lane 1a's review: five findings, all fixed (d3ec265). Phase 1's gate passed.
- Phase 1's review: four findings. A setup that can't be recorded should take the host out, and the missing test for that rule: in lane 3b, which owns host_loop.go. `$PWD` behind a symlink for bare local commands: fixed. Monitor hides retired runs and runs without info.json: rejected, because a retired run is a stale one, and rr has always left those out of `ps` and the monitor since the next run takes them over.
- Lane 3b started before 2a landed, against the doc comments in lock.go. It gets a message when 2a has landed.
- Lane 4b is written by the orchestrator (`test_slots` in scripts/e2e-test.sh), not run yet: it needs 2a, 2b and 3b.
- 2c accepted, with two files more (`internal/parallel/lock_wait.go` and its test). `reason` and `slots` are left out of a waiting event when one run has the host and the other wants all of it.
- 2b accepted, with `internal/cli/unlock_outcome.go` more. A lock that can't be read now shows as busy with an error, where it showed as free. A slot nobody has is `not_locked` with `slots_in_use`, exit 0.
- 2a accepted (5bac801) with new files acquire.go, acquire_options.go, update.go, occupants.go. Its review: nested directories on a local host must not conflict (fixed by claiming `<dir>/.` there), a test for where SSH jobs are recorded, unchanged events at slots: 1, and Yield's WithExclusive. All four are being fixed on top. Nested directories on a syncing host at `slots: 1` now take whole turns instead of yielding: accepted, since it needs one host `dir` inside another.
- The prototype shell in `plans/host-slots-prototype/` is for lane 1a and goes away before the PR, as does this plan.
- 2a's follow-up (f43d66d) and 3b (67c7eff) merged. 3b's choices: with locking off a host runs one subtask at a time; `Demand` is asked before a freed slot is used again and every 5s; stops go in turns of 700ms; a host's `exec_s` counts overlap once.
- Decided: `slots: 0` stays silent in `rr host list` and `rr ps`, as other invalid host settings do there; `rr run` and `rr doctor` report it.
- The stress test for kills flaked when a kill left `removing.<n>`, which blocks for a minute, as it did before slots. The test now shortens that.
- 3c merged (ec2d3d3). It deleted two mocked integration tests that the new host read can't answer. Choosing between two hosts isn't in the integration tests: it needs a second SSH server, and the pool tests in internal/cli cover it.
- The full gate passed at 15f4ccd. Final review, split in three: 7 blocks and 14 follow-ups. All go to fix lanes, except that `--tag` keeps picking one host (documented).
- The three review fix lanes are merged (938bd45, 0726541, and the CLI lane). Their diffs were read by the orchestrator instead of a fix review by an agent; the second QA run works on that build (rr-dev4).
- First QA run (rr-dev3, about 450 runs): no slot or directory used twice, nothing failed from running at once. Its seven findings go to three lanes: logins and logs, waiting texts and events, sync/config/listings. Decided: a host with N slots gets N times the login allowance, at most 5 times; keep_runs leaves logs alone for an hour; a sync after another checkout used the directory compares checksums.

## Follow-ups

- Docs (4a) were written before the code. Check against the finished tool: `rr ps` fields and pretty output; `rr monitor` `runs[]`, `slots_used`; `rr unlock --slot` `released[]` and its refusal with `--all`; waiting events' `reason` (also `held`), `slots`, one reason per host; the timeout error names every holder; `slot`/`slots` in results, `lock` `complete` and subtasks; the pull overlap warning; the Playwright example (`--output` is from memory).
- Two sharing runs can install the same missing tool at once (`internal/exec/provision.go`): check what happens.
- `.claude-plugin/plugin.json` version bump goes with the release.

- qa2 lane merged (3da072b): case-insensitive directory and pull claims, `--repeat` with `max_parallel`/`pull:`, one sync recheck after yield and release, `rr sync` waiting event.
- words lane merged (61521ae): who is ahead and why, next run in `yielded`, `lock_busy`, timeout wording, slot number in the takeover warning, second look for the second waiter, `LOCK_FAILED` on a full disk.
- Interface check against Jenkins, GitLab, nextest, Jest, GNU parallel (owner's question, 2027-01-01): `slots`/`exclusive` in config and `RR_SLOT`/`RR_SLOTS` in the environment stay. To do after the words and qa2 lanes are merged, before the PR:
  - Done: JSON: `slots` is always a count. The lists of slot numbers (`holders[].slots`, `released[].slots`, monitor `runs[].slots`, unlock `slots_in_use`) become `held_slots`. Monitor's `slots_used` becomes `used_slots`, next to `free_slots`. Includes lock event holders, tests/integration/slots_tools_test.go, scripts/e2e-test.sh, the plugin's reference docs, ARCHITECTURE.md.
  - Done: per-slot database example moved to `run`; "turn it on" steps in configuration.md and the skill; website and docs/claude-code.md mention slots.
  - After QA 3: check "When slots help" and "Choose the number of slots" against the measured times and memory (docs and skill).

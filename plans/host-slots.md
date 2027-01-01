# Plan: host slots

Skill: deliver. Profile: deliver. On resume, re-read shared/lane-dag.md before anything else.
plan_graph: /Users/riley/.claude/plugins/cache/claude-essentials/ce/6.4.1/shared/scripts/plan_graph.py
Started: 2027-01-01. Timebox: none. Landing branch: deliver/host-slots.
Gate: `timeout 1500 /private/tmp/claude-501/-Users-riley-Projects-rr/d11a32b4-c3a4-4620-9e9b-de1049c064e8/scratchpad/bin/rrmain verify --exclude-host prod --exclude-host mbp`. Filtered tests: `timeout 1200 /private/tmp/claude-501/-Users-riley-Projects-rr/d11a32b4-c3a4-4620-9e9b-de1049c064e8/scratchpad/bin/rrmain test --exclude-host prod --exclude-host mbp <package> -run '<regex>'`. Typecheck: `go build ./... && go vet ./... && go vet -tags integration ./tests/...`.
Runner: `/private/tmp/claude-501/-Users-riley-Projects-rr/d11a32b4-c3a4-4620-9e9b-de1049c064e8/scratchpad/bin/rrmain` (rr built from main, because the installed one has no --exclude-host; remote hosts m4-mini and m1-mini, shared with other runs; it queues by itself).
Worktree setup: `go build ./...`.

## Spec

`plans/rfc-host-slots.md` is the approved spec. Read it in full. A host in `~/.rr/config.yaml` can have `slots: N`, and then up to N runs or subtasks use it at once. `exclusive` asks for the whole host.

In scope: everything in the RFC. Out of scope: its "Not included" section.
Assumptions: implementation lanes write their own tests from the case list in their brief.
Error model: the RFC's table.

## Rules for every lane

- Tests run through rr on m4-mini or m1-mini, never on prod and never with a bare `go test` on this machine: `timeout 1200 /private/tmp/claude-501/-Users-riley-Projects-rr/d11a32b4-c3a4-4620-9e9b-de1049c064e8/scratchpad/bin/rrmain test --exclude-host prod --exclude-host mbp ./internal/lock -run 'TestX|TestY'`. Start it in the background if it takes over a minute. rr waits for a free host by itself. Never run `rr unlock`, never poll `rr ps`, `rr monitor` or `rr status` in a loop, never run bare `golangci-lint`.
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
Test cases: in each brief.

| Lane | Size | Owns files | Reads | Tests | Model | Status | Branch | Done when |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| a | L | internal/lock/hoststate.go, internal/lock/hoststate_test.go, internal/lock/mutex.go, internal/lock/mutex_unix_test.go, internal/lock/shared.go, internal/lock/shared_unix_test.go, internal/lock/shared_script.go, internal/lock/realdir.go, internal/lock/realdir_test.go, internal/lock/takeover.go, internal/lock/takeover_unix_test.go | plans/rfc-host-slots.md, internal/lock/remove.go, internal/lock/claim.go, internal/lock/queue.go | | opus | pending | | its tests pass under sh, dash, bash and zsh |
| b | M | internal/lock/admission.go, internal/lock/admission_test.go, internal/lock/demand.go, internal/lock/demand_test.go, internal/lock/usage.go, internal/lock/wait_text.go, internal/lock/wait_text_test.go | plans/rfc-host-slots.md, internal/lock/queue.go, internal/lock/queue_info.go | | opus | pending | | its tests pass |
| c | M | internal/config/, internal/cli/, internal/exec/, internal/require/ | plans/rfc-host-slots.md, internal/cli/workflow.go, internal/cli/task.go | | opus | pending | | its tests pass |
| d | M | internal/parallel/ | plans/rfc-host-slots.md, internal/parallel/schedule.go, internal/parallel/host_loop.go | | opus | pending | | its tests pass |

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

| Lane | Size | Owns files | Reads | Tests | Model | Status | Branch | Done when |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| a | L | internal/lock/lock.go, internal/lock/acquire.go, internal/lock/slots.go, internal/lock/yield.go, internal/lock/heartbeat.go, internal/lock/queue.go, internal/lock/claim.go, internal/lock/remove.go, internal/lock/info.go, internal/lock/share_run_unix_test.go, internal/lock/queue_test.go, internal/lock/yield_test.go | | | opus | pending | | |
| b | M | internal/lock/usage.go, internal/lock/read_usage.go, internal/lock/read_usage_unix_test.go, internal/lock/release_runs.go, internal/lock/release_runs_unix_test.go, internal/cli/ps.go, internal/cli/ps_text.go, internal/cli/ps_test.go, internal/cli/unlock.go, internal/cli/unlock_test.go, internal/monitor/, internal/cli/monitor_once.go, internal/cli/doctor.go, internal/doctor/ | | | opus | pending | | |
| c | S | internal/sync/, internal/cli/sync.go, internal/cli/workflow.go, internal/cli/prune_guard_unix_test.go | | | opus | pending | | |

### Phase 3: parallel runs and host choice

Demo: 8 shards on a 4-slot host run 4 at a time, and a waiting exclusive run gets in after the current ones.
Depends on: phase 2

| Lane | Size | Owns files | Reads | Tests | Model | Status | Branch | Done when |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| a | M | internal/cli/loadbalance.go, internal/cli/loadbalance_wait.go, internal/cli/loadbalance_slots_unix_test.go, internal/cli/loadbalance_test.go, internal/cli/workflow.go | | | opus | pending | | |
| b | L | internal/parallel/, internal/cli/parallel.go, internal/cli/parallel_pull.go | | | opus | pending | | |
| c | M | tests/integration/ | | | opus | pending | | |

### Phase 4: docs and end-to-end checks

Demo: `./scripts/e2e-test.sh` passes, and the docs explain `slots`, `exclusive`, `RR_SLOT` and `RR_SLOTS`.
Depends on: phase 3

| Lane | Size | Owns files | Reads | Tests | Model | Status | Branch | Done when |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| a | M | docs/, README.md, CHANGELOG.md, plugins/, scripts/e2e-test.sh, .claude/CLAUDE.md | | | opus | pending | | |

## Log

- Plan critique skipped: the RFC had two (Opus, Codex astra), and all 20 findings are in it.
- Two existing bugs from the RFC are fixed in the first two commits.
- The prototype shell in `plans/host-slots-prototype/` is for lane 1a and goes away before the PR, as does this plan.

## Follow-ups

package lock

// Reads who has a host. Everyone who asks goes by the same rules, those of
// Acquire: a run that gave no sign of life for lock.stale doesn't have the host
// any more, and neither does one that has ended, once its commands have too. The
// next run takes their places.

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// anyDir is for reading a lock when it doesn't matter which directory the
// asking run works in. Every host has this one.
const anyDir = "/"

// ReadUsage reads who has conn's host and who waits for it. It only reads.
//
// It returns an ErrSSH error when the command can't run on the host, and an
// ErrLockFailed error when the lock or the queue can't be read. When that's only
// the queue, it also returns the usage, without Waiting.
func ReadUsage(conn *host.Connection, cfg config.LockConfig) (*Usage, error) {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return nil, err
	}
	a := background(conn)
	state, err := a.readHolders(cfg, runDir(conn))
	if err != nil {
		return nil, err
	}
	if a.noAnswer != nil {
		return nil, a.noAnswer
	}
	err = a.checkQueue(cfg, state)
	if err != nil && !errors.IsCode(err, errors.ErrLockFailed) {
		return nil, err
	}
	return newUsage(state), err
}

// newUsage sums up what was read from a host.
func newUsage(state *hostState) *Usage {
	usage := &Usage{Holders: state.holdings(), Held: state.kind != lockFree, state: *state}
	switch state.kind {
	case lockWhole:
		usage.Slots = 1
	case lockShared:
		// The capacity is 0 when its file is broken.
		usage.Slots = max(state.capacity, len(state.slotsInUse()))
	}
	for i := range state.tickets {
		usage.Waiting = append(usage.Waiting, state.tickets[i].run)
	}
	return usage
}

// readHolders is readHostState without the runs that don't have the host any
// more. Without any left, the host is free. Errors are those of readHostState.
func (a *asker) readHolders(cfg config.LockConfig, dir string) (*hostState, error) {
	state, err := a.readHostState(cfg, dir, nil, true)
	if err != nil {
		return nil, err
	}
	state.leaveOutStale(cfg.Stale)
	a.leaveOutEnded(cfg, state)
	return state, nil
}

// checkQueue returns an error when state has no tickets because the queue can't
// be read. A host that nobody has waited for has no queue directory.
func (a *asker) checkQueue(cfg config.LockConfig, state *hostState) error {
	if len(state.tickets) > 0 {
		return nil
	}
	answer, err := a.ask(fmt.Sprintf("q=%q\n"+`[ ! -e "$q" ] || ls "$q/" >/dev/null`, queueDir(cfg)))
	if err != nil {
		return commandError(err, fmt.Sprintf("Couldn't read the queue on %s", a.conn.Name))
	}
	if answer.ExitCode != 0 {
		return errors.New(errors.ErrLockFailed,
			fmt.Sprintf("Couldn't read the queue on %s: %s", a.conn.Name, strings.TrimSpace(string(answer.Stderr))),
			fmt.Sprintf("Check that %s on that host is a directory you can read.", queueDir(cfg)))
	}
	return nil
}

// occupants returns every run in the lock. One that has the whole host comes
// without a key and slots.
func (s *hostState) occupants() []sharedRun {
	switch {
	case s.kind == lockShared:
		return s.runs
	case s.kind == lockFree, isGroupInfo(s.holder):
		return nil
	}
	run := sharedRun{raw: s.holder, heartbeat: s.heartbeat}
	if info, err := ParseLockInfo(s.holder); err == nil {
		run.info = info
	}
	return []sharedRun{run}
}

// keepOccupants leaves out the runs that keep says no to. With none left, the
// host is free.
func (s *hostState) keepOccupants(keep func(sharedRun) bool) {
	kept := slices.DeleteFunc(slices.Clone(s.occupants()), func(run sharedRun) bool { return !keep(run) })
	if len(kept) == 0 {
		*s = hostState{tickets: s.tickets, dir: s.dir}
		return
	}
	if s.kind == lockShared {
		s.runs = kept
	}
}

// leaveOutStale leaves out the runs that the next one takes over: those without
// a sign of life for longer than staleAfter, if that's set, and those that are
// being taken over already.
func (s *hostState) leaveOutStale(staleAfter time.Duration) {
	s.keepOccupants(func(run sharedRun) bool { return !run.retired && !run.silentSince(staleAfter) })
}

// silentSince reports whether the run's last sign of life is longer ago than
// limit, if that's set. Where the host can't tell, the run's start counts. A run
// with a command that still runs on this machine is never silent.
func (run sharedRun) silentSince(limit time.Duration) bool {
	if limit <= 0 {
		return false
	}
	silence := run.heartbeat
	if silence < 0 {
		if run.info == nil {
			return false
		}
		silence = run.info.Age()
	}
	return silence > limit && (run.info == nil || !run.info.HasLiveLocalJob())
}

// leaveOutEnded leaves out the runs that have ended and have no command left on
// the host. It only asks about those that have ended.
func (a *asker) leaveOutEnded(cfg config.LockConfig, state *hostState) {
	var ended []string
	for _, run := range state.occupants() {
		if run.info != nil && run.info.Ended() {
			ended = append(ended, run.key)
		}
	}
	if len(ended) == 0 {
		return
	}
	idle := a.withoutJobs(cfg, ended)
	state.keepOccupants(func(run sharedRun) bool { return !slices.Contains(idle, run.key) })
}

// withoutJobs returns those of the runs with these keys that have no command
// running. A host that can't say doesn't make a run idle.
func (a *asker) withoutJobs(cfg config.LockConfig, keys []string) (idle []string) {
	const answerPrefix = "jobs "
	var cmd strings.Builder
	for _, key := range keys {
		cmd.WriteString(sshutil.CheckJobs(fmt.Sprintf("%q", occupantDir(cfg, key))) + "\necho " + answerPrefix + "$?\n")
	}
	answer, err := a.ask(cmd.String())
	if err != nil {
		debugf("couldn't ask %s which runs have a command left: %v", a.conn.Name, err)
		return nil
	}
	next := 0
	for line := range strings.Lines(string(answer.Stdout)) {
		code, ok := strings.CutPrefix(strings.TrimSpace(line), answerPrefix)
		if !ok || next == len(keys) {
			continue
		}
		if code != fmt.Sprint(sshutil.JobsRunning) {
			idle = append(idle, keys[next])
		}
		next++
	}
	return idle
}

// occupantDir is where a run's files are: the lock directory itself for the run
// that has the whole host, which has no key.
func occupantDir(cfg config.LockConfig, key string) string {
	if key == "" {
		return LockDir(cfg)
	}
	return filepath.Join(LockDir(cfg), "runs", key)
}

// isGroupInfo reports whether an info.json stands for all the runs that share a
// host (see groupInfo). It says so even where the rest of the shared lock is
// gone, as when an older rr is just deleting it.
func isGroupInfo(raw []byte) bool {
	var group groupInfo
	return json.Unmarshal(raw, &group) == nil && group.Shared > 0
}

// slotsInUse returns the slots that the runs in the lock have, lowest first.
func (s *hostState) slotsInUse() []int {
	slots := []int{}
	for _, h := range s.holdings() {
		slots = append(slots, h.SlotNumbers()...)
	}
	slices.Sort(slots)
	return slots
}

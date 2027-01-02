package lock

// Takes a host, or a share of it, from runs that are gone.

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock/script"
)

// leftoverLimit is how long a command may go on after its run ended (stopped by
// Ctrl+C, or killed) while another run waits for the host. It's from the last
// sign of life of its run, and applies where lock.stale is longer or off: that's
// for runs that may still be there.
const leftoverLimit = 90 * time.Second

// clearance is what came of taking a host from the runs that are gone.
type clearance struct {
	cleared bool // it ended a run, or removed a lock that nobody is in
	tried   bool // it asked the host for that. If it didn't work, another run may have been faster

	// failure is why the host couldn't clear a shared lock, nil when it could. It's
	// about stuck, a run, or about a lock without any when that has no key.
	failure error
	stuck   sharedRun
}

// note adds how one attempt to end run went.
func (c *clearance) note(run sharedRun, done bool, err error) {
	c.tried = true
	c.cleared = c.cleared || done
	c.failure, c.stuck = err, run
}

// failureIn returns why the host can't clear its shared lock, if what it couldn't
// clear is in state too, which is from after that. Else another run did it.
func (c *clearance) failureIn(state *hostState) error {
	isStuck := func(run sharedRun) bool { return run.key == c.stuck.key && bytes.Equal(run.raw, c.stuck.raw) }
	isStillEmpty := c.stuck.key == "" && len(state.runs) == 0
	if state.kind == lockShared && (isStillEmpty || slices.ContainsFunc(state.runs, isStuck)) {
		return c.failure
	}
	return nil
}

// clearAbandoned takes the host's lock, or shares of it, from the runs in state
// that are gone, and removes a shared lock that nobody is in.
func (a *asker) clearAbandoned(cfg config.LockConfig, state *hostState, warn func(string)) clearance {
	switch {
	case state.kind == lockWhole:
		// A group's info.json without the rest of its lock too: whoever was
		// removing that may be gone, and then it would stay forever.
		return a.takeAbandoned(cfg, state.wholeRun(), warn)
	case state.kind == lockShared && len(state.runs) == 0:
		return a.clearEmptyShared(cfg)
	}

	var all clearance
	for _, run := range state.runs {
		one := a.takeAbandoned(cfg, run, warn)
		all.cleared, all.tried = all.cleared || one.cleared, all.tried || one.tried
		if one.failure != nil {
			all.failure, all.stuck = one.failure, one.stuck
		}
		// Each run needs the mutex, and waits for it as long as this one did.
		if a.ctx.Err() != nil || a.noAnswer != nil || isMutexHeld(one.failure) {
			break
		}
	}
	return all
}

// clearEmptyShared removes a shared lock without runs. No run would ever give it
// up, so one that wants the whole host would wait for it forever.
func (a *asker) clearEmptyShared(cfg config.LockConfig) (c clearance) {
	closed, err := a.closeEmptyShared(cfg)
	if err != nil {
		debugf("couldn't remove the empty lock on %s: %v", a.conn.Name, err)
	}
	c.note(sharedRun{}, closed, err)
	return c
}

// takeAbandoned takes run's place from it when it's gone, and reports that to warn.
//
//   - A run that ended, a dead process on this machine or one that was stopped
//     (LockInfo.Stopping), loses the host as soon as none of its commands runs
//     there any more, and after leftoverLimit in any case.
//   - Any other run loses it when it was silent for longer than cfg.Stale. It may
//     only be asleep.
//   - One that another run began to take over has lost it already.
//
// In any case, whatever the run still has running is stopped first. If that
// isn't possible it keeps its place. So does one with a live job on this
// machine: its rr may be dead, but its job isn't.
func (a *asker) takeAbandoned(cfg config.LockConfig, run sharedRun, warn func(string)) (c clearance) {
	info, stale := run.info, cfg.Stale
	ended := info != nil && info.Ended()
	if ended && !run.retired {
		debugf("a run on %s has ended (pid %d), attempting removal", a.conn.Name, info.PID)
		if removed, _ := a.end(cfg, run, 0, script.CheckJobs, &c); removed {
			if !info.Stopping { // else it's a normal end, only later
				warnf(warn, "Warning: removing %s on %s held by dead local process (%s)", run.whatItHas(), a.conn.Name, info.Describe())
			}
			return c
		}
		if isMutexHeld(c.failure) {
			return c
		}
		if stale <= 0 || stale > leftoverLimit {
			stale = leftoverLimit
		}
	}

	switch {
	case !run.retired:
		if !run.silentSince(stale) {
			return c
		}
	case info != nil && info.HasLiveLocalJob():
		return c
	default:
		stale = 0
	}
	removed, stopped := a.end(cfg, run, stale, script.StopJobs, &c)
	if !removed && !stopped {
		return c
	}
	debugf("took the %s on %s (holder: %s, stopped its command: %t)", run.whatItHas(), a.conn.Name, holderName(run.raw), stopped)
	switch {
	case stopped && run.retired:
		warnf(warn, "Warning: stealing stale %s on %s and stopping its command (holder: %s)", run.whatItHas(), a.conn.Name, holderName(run.raw))
	case stopped && ended:
		warnf(warn, "Warning: stopped '%s' on %s, which ran on for over %s after its run ended (%s)", ShortCommand(info.Command), a.conn.Name, stale, info)
	case stopped:
		warnf(warn, "Warning: stealing stale %s on %s and stopping its command, no sign of life for over %s (holder: %s)", run.whatItHas(), a.conn.Name, stale, holderName(run.raw))
	case !ended || !info.Stopping:
		warnf(warn, "Warning: stealing stale %s on %s (holder: %s)", run.whatItHas(), a.conn.Name, holderName(run.raw))
	}
	return c
}

// end removes run if it's still the same one, and was silent for longer than
// staleAfter when that's set, and notes in c how that went. After a failure the
// other one keeps its place, and the next look tries again.
func (a *asker) end(cfg config.LockConfig, run sharedRun, staleAfter time.Duration, jobs script.Jobs, c *clearance) (removed, stopped bool) {
	var err error
	if run.key == "" {
		removed, stopped, err = a.removeLockHeldBy(cfg, run.raw, staleAfter, jobs)
	} else {
		removed, stopped, err = a.takeOverShared(cfg, occupantDir(cfg, run.key), run.raw, staleAfter, jobs)
	}
	if err != nil {
		debugf("couldn't take the %s on %s from %s: %v", run.whatItHas(), a.conn.Name, holderName(run.raw), err)
	}
	c.note(run, removed || stopped, err)
	return removed, stopped
}

// whatItHas is what run has of the host, for messages: "lock", "slot 2" or
// "slots 0, 3".
func (run sharedRun) whatItHas() string {
	switch {
	case run.key == "":
		return "lock"
	case len(run.slots) == 0: // it's broken
		return "slot"
	case len(run.slots) == 1:
		return fmt.Sprintf("slot %d", run.slots[0])
	}
	numbers := make([]string, len(run.slots))
	for i, slot := range run.slots {
		numbers[i] = strconv.Itoa(slot)
	}
	return "slots " + strings.Join(numbers, ", ")
}

// warnf reports to warn, which can be nil.
func warnf(warn func(string), format string, args ...any) {
	if warn != nil {
		warn(fmt.Sprintf(format, args...))
	}
}

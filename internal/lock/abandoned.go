package lock

// Takes a host, or a share of it, from runs that are gone.

import (
	"fmt"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
)

// leftoverLimit is how long a command may go on after its run ended (stopped by
// Ctrl+C, or killed) while another run waits for the host. It's from the last
// sign of life of its run, and applies where lock.stale is longer or off: that's
// for runs that may still be there.
const leftoverLimit = 90 * time.Second

// clearAbandoned takes the host's lock, or shares of it, from the runs in state
// that are gone, and removes a shared lock that nobody is in. It reports
// whether it did any of that, so that state is out of date.
func (a *asker) clearAbandoned(cfg config.LockConfig, state *hostState, warn func(string)) bool {
	switch {
	case state.kind == lockWhole:
		// A group's info.json without the rest of its lock too: whoever was
		// removing that may be gone, and then it would stay forever.
		return a.takeAbandoned(cfg, state.wholeRun(), warn)
	case state.kind == lockShared && len(state.runs) == 0:
		return a.clearEmptyShared(cfg)
	}

	cleared := false
	for _, run := range state.runs {
		taken := a.takeAbandoned(cfg, run, warn)
		cleared = cleared || taken
		if a.ctx.Err() != nil || a.noAnswer != nil {
			break
		}
	}
	return cleared
}

// clearEmptyShared removes a shared lock without runs. No run would ever give it
// up, so one that wants the whole host would wait for it forever.
func (a *asker) clearEmptyShared(cfg config.LockConfig) bool {
	closed, err := a.closeEmptyShared(cfg)
	if err != nil {
		debugf("couldn't remove the empty lock on %s: %v", a.conn.Name, err)
	}
	return closed
}

// takeAbandoned takes run's place from it when it's gone, and returns whether it
// did. It reports that to warn.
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
func (a *asker) takeAbandoned(cfg config.LockConfig, run sharedRun, warn func(string)) bool {
	info, stale := run.info, cfg.Stale
	ended := info != nil && info.Ended()
	if ended && !run.retired {
		debugf("a run on %s has ended (pid %d), attempting removal", a.conn.Name, info.PID)
		if removed, _ := a.end(cfg, run, 0, checkJobs); removed {
			if !info.Stopping { // else it's a normal end, only later
				warnf(warn, "Warning: removing %s on %s held by dead local process (%s)", run.whatItHas(), a.conn.Name, info.Describe())
			}
			return true
		}
		if stale <= 0 || stale > leftoverLimit {
			stale = leftoverLimit
		}
	}

	switch {
	case !run.retired:
		if !run.silentSince(stale) {
			return false
		}
	case info != nil && info.HasLiveLocalJob():
		return false
	default:
		stale = 0
	}
	removed, stopped := a.end(cfg, run, stale, stopJobs)
	if !removed && !stopped {
		return false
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
	return true
}

// end removes run if it's still the same one, and was silent for longer than
// staleAfter when that's set. A failure is no reason for this run to stop: the
// other one then keeps its place, and the next look tries again.
func (a *asker) end(cfg config.LockConfig, run sharedRun, staleAfter time.Duration, jobs jobsMode) (removed, stopped bool) {
	var err error
	if dir := occupantDir(cfg, run.key); run.key == "" {
		removed, stopped, err = a.removeLockHeldBy(dir, run.raw, staleAfter, jobs)
	} else {
		removed, stopped, err = a.takeOverShared(cfg, dir, run.raw, staleAfter, jobs)
	}
	if err != nil {
		debugf("couldn't take the %s on %s from %s: %v", run.whatItHas(), a.conn.Name, holderName(run.raw), err)
	}
	return removed, stopped
}

// whatItHas is what run has of the host, for messages.
func (run sharedRun) whatItHas() string {
	if run.key == "" {
		return "lock"
	}
	return "slot"
}

// warnf reports to warn, which can be nil.
func warnf(warn func(string), format string, args ...any) {
	if warn != nil {
		warn(fmt.Sprintf(format, args...))
	}
}

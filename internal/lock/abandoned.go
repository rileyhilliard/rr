package lock

// Takes a host, or a share of it, from runs that are gone.

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
)

// leftoverLimit is how long a command may go on after its run ended (stopped by
// Ctrl+C, or killed) while another run waits for the host. It's from the last
// sign of life of its run, and applies where lock.stale is longer or off: that's
// for runs that may still be there.
const leftoverLimit = 90 * time.Second

// tenant is a run that had the host, or a share of it, when this run looked.
type tenant struct {
	raw       []byte        // its info.json as it was; nil when unreadable
	heartbeat time.Duration // how long ago it was last alive; negative when unknown
	retired   bool          // another run has begun to take it over
	what      string        // what it has, for messages

	// remove ends the run if it's still the same one, and was silent for longer
	// than staleAfter when that's set.
	remove func(staleAfter time.Duration, jobs jobsMode) (removed, stopped bool, err error)
}

// clearAbandoned takes the host's lock, or shares of it, from the runs in state
// that are gone, and removes a shared lock that nobody is in. It reports
// whether it did any of that, so that state is out of date.
func (a *asker) clearAbandoned(cfg config.LockConfig, state *hostState, warn func(string)) bool {
	switch state.kind {
	case lockWhole:
		return a.takeAbandoned(cfg, tenant{
			raw: state.holder, heartbeat: state.heartbeat, what: "lock",
			remove: func(staleAfter time.Duration, jobs jobsMode) (bool, bool, error) {
				return a.removeLockHeldBy(LockDir(cfg), state.holder, staleAfter, jobs)
			},
		}, warn)
	case lockShared:
		if len(state.runs) == 0 {
			return a.clearEmptyShared(cfg)
		}
	}

	cleared := false
	for i := range state.runs {
		run := &state.runs[i]
		taken := a.takeAbandoned(cfg, tenant{
			raw: run.raw, heartbeat: run.heartbeat, retired: run.retired, what: "slot",
			remove: func(staleAfter time.Duration, jobs jobsMode) (bool, bool, error) {
				return a.takeOverShared(cfg, filepath.Join(LockDir(cfg), "runs", run.key), run.raw, staleAfter, jobs)
			},
		}, warn)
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

// takeAbandoned takes o's place from it when it's gone, and returns whether it
// did. It reports that to warn.
//
//   - A run that ended, a dead process on this machine or one that was stopped
//     (LockInfo.Stopping), loses the host as soon as none of its commands runs
//     there any more, and after leftoverLimit in any case.
//   - Any other run loses it when its heartbeat stopped for longer than
//     cfg.Stale. It may only be asleep.
//   - One that another run began to take over has lost it already.
//
// In any case, whatever the run still has running is stopped first. If that
// isn't possible it keeps its place. So does one with a live job on this
// machine: its rr may be dead, but its job isn't.
func (a *asker) takeAbandoned(cfg config.LockConfig, o tenant, warn func(string)) bool {
	info, err := ParseLockInfo(o.raw)
	if err != nil {
		info = nil
	}
	stale := cfg.Stale
	ended := info != nil && info.Ended()
	if ended && !o.retired {
		debugf("a run on %s has ended (pid %d), attempting removal", a.conn.Name, info.PID)
		if removed, _ := a.end(o, 0, checkJobs); removed {
			if !info.Stopping { // else it's a normal end, only later
				warnf(warn, "Warning: removing %s on %s held by dead local process (%s)", o.what, a.conn.Name, info.Describe())
			}
			return true
		}
		if stale <= 0 || stale > leftoverLimit {
			stale = leftoverLimit
		}
	}

	if o.retired {
		stale = 0
	} else if !silentTooLong(o.heartbeat, info, stale) {
		return false
	}
	if info != nil && info.HasLiveLocalJob() {
		debugf("a job of %s is still running on this machine, not stale", info)
		return false
	}
	removed, stopped := a.end(o, stale, stopJobs)
	if !removed && !stopped {
		return false
	}
	debugf("took the %s on %s (holder: %s, stopped its command: %t)", o.what, a.conn.Name, holderName(o.raw), stopped)
	switch {
	case stopped && o.retired:
		warnf(warn, "Warning: stealing stale %s on %s and stopping its command (holder: %s)", o.what, a.conn.Name, holderName(o.raw))
	case stopped && ended:
		warnf(warn, "Warning: stopped '%s' on %s, which ran on for over %s after its run ended (%s)", ShortCommand(info.Command), a.conn.Name, stale, info)
	case stopped:
		warnf(warn, "Warning: stealing stale %s on %s and stopping its command, no sign of life for over %s (holder: %s)", o.what, a.conn.Name, stale, holderName(o.raw))
	case !ended || !info.Stopping:
		warnf(warn, "Warning: stealing stale %s on %s (holder: %s)", o.what, a.conn.Name, holderName(o.raw))
	}
	return true
}

// end removes o. A failure is no reason for this run to stop: o then keeps its
// place, and the next look tries again.
func (a *asker) end(o tenant, staleAfter time.Duration, jobs jobsMode) (removed, stopped bool) {
	removed, stopped, err := o.remove(staleAfter, jobs)
	if err != nil {
		debugf("couldn't take the %s on %s from %s: %v", o.what, a.conn.Name, holderName(o.raw), err)
	}
	return removed, stopped
}

// silentTooLong reports whether a run gave its last sign of life longer ago than
// stale. Where the host can't say when that was, it goes by when info says the
// run started. Without either it's never silent for too long: better to wait
// for a run that may be there than to break in on it.
func silentTooLong(heartbeat time.Duration, info *LockInfo, stale time.Duration) bool {
	if stale <= 0 {
		return false
	}
	if heartbeat < 0 {
		return info != nil && info.Age() > stale
	}
	return heartbeat > stale
}

// warnf reports to warn, which can be nil.
func warnf(warn func(string), format string, args ...any) {
	if warn != nil {
		warn(fmt.Sprintf(format, args...))
	}
}

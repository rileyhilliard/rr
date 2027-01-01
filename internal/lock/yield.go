package lock

// Gives a held lock to runs that are waiting for the host, and takes it back.

import (
	"context"
	"fmt"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// resumeWaitLimit is how long a run that yielded waits to get the host back,
// and one that let it go for want of work (see WithReturn). It isn't lock.timeout: the runs it let in may be long, and a run shouldn't
// fail for having let them in. A var so tests can shorten it.
var resumeWaitLimit = time.Hour

// Yield releases the host to runs waiting from other directories, then takes
// it back once they've had their turn. Runs of l's own directory are held
// back meanwhile, so they don't change its files.
//
// l stays the same lock throughout: afterwards its heartbeat runs if it ran
// before, and callbacks holding l keep working. Its jobs (SetJobPGID) are
// cleared. yielded is false, and l was never let go, when nobody else could
// use the host or the ticket to come back couldn't be written.
//
// If another run stole the lock (this machine slept past lock.stale), Yield
// leaves that run alone and waits in line like after any yield. yielded is
// then true, whether or not anyone was queued: the host was someone else's.
//
// WithWaitFunc, WithWarnFunc and WithSlowFunc work as in Acquire. WithContext
// is ignored: ctx decides when to stop. Don't call l's other methods while
// Yield runs; to stop it, cancel ctx.
//
// It returns an ErrInterrupted error when ctx is done first, an ErrLock error
// when the host doesn't come back within an hour, an ErrLockFailed error when
// the host refuses the lock or l was already released, and an ErrSSH error
// when a lock command can't run. An error before the lock is given up leaves
// it for Release to try again.
func (l *Lock) Yield(ctx context.Context, cfg config.LockConfig, opts ...AcquireOption) (yielded bool, err error) {
	if l == nil || !host.HasClient(l.conn) || l.Info == nil {
		return false, nil // no lock to give up, as when locking is off
	}
	options := &acquireOptions{}
	for _, opt := range opts {
		opt(options)
	}
	a := &asker{conn: l.conn, ctx: ctx, slow: options.slowFunc}
	defer func() {
		if err == nil {
			err = a.noAnswer
		}
		if errors.IsCode(err, errors.ErrInterrupted) && ctx.Err() != nil {
			err = resumeInterruptedError(l.conn.Name, ctx.Err())
		}
	}()
	info, state := l.infoForResume(a)
	if a.noAnswer != nil {
		return false, a.noAnswer
	}
	if state == lockReleased {
		return false, errors.New(errors.ErrLockFailed,
			"Can't yield the lock on "+l.conn.Name+": this run already released it",
			"This is unexpected - please report this bug!")
	}

	// The ticket is written before the lock is released and removed after
	// it's ours again, so there's no moment when a run of this directory
	// could take the host without seeing that we're coming back.
	ticket, err := a.joinToResume(cfg, info, state == lockStolen)
	if err != nil || ticket == nil {
		return false, err
	}
	defer ticket.leave(a)

	hadHeartbeat := l.heartbeatRunning()
	if err := l.release(a); err != nil {
		return false, err
	}
	if err := a.waitForLock(cfg, info, options, resumeWaitLimit, ticket); err != nil {
		return true, err
	}
	l.resumeWith(info)
	if hadHeartbeat {
		l.StartHeartbeat()
	}
	return true, nil
}

// resumeInterruptedError is InterruptedError for a run that was already under
// way: it's waiting to go on, not to start.
func resumeInterruptedError(hostName string, cause error) error {
	return errors.WrapWithCode(stopReason{cause}, errors.ErrInterrupted,
		fmt.Sprintf("Stopped while waiting to get %s back", hostName),
		"Tasks that finished before this keep their results.")
}

// joinToResume takes a place in line behind the runs that could use the host
// if this one, described by info, let go of it. It returns nil when there are
// none, or when the ticket can't be written.
//
// With stolen set there's no lock to keep, so even a ticket that couldn't
// be written comes back, without a place as with JoinQueue.
func (a *asker) joinToResume(cfg config.LockConfig, info *LockInfo, stolen bool) (*Ticket, error) {
	live, err := a.liveTickets(cfg, nil)
	if err != nil && !stolen {
		debugf("couldn't read the queue on %s, keeping the lock: %v", a.conn.Name, err)
		return nil, a.noAnswer
	}

	// Ask who could go with our ticket already at the back of the line.
	ownDir := dirHash(info.Dir)
	live = append(live, ticketPlace{resuming: true, dirHash: ownDir})
	someoneWaits := false
	var lastEpoch int64
	for _, place := range contenders(live) {
		if place.dirHash != ownDir {
			someoneWaits = true
			lastEpoch = max(lastEpoch, place.epoch)
		}
	}
	// With nobody to yield to, there's no wait to interrupt. A parallel
	// run can check between tasks even after the user stopped it.
	if !someoneWaits && !stolen {
		return nil, nil
	}
	if err := a.ctx.Err(); err != nil {
		return nil, resumeInterruptedError(a.conn.Name, err)
	}

	ticket := a.joinQueue(cfg, newQueuedRun(info.Command, info.Dir, true), lastEpoch)
	if ticket.name == "" && !stolen {
		return nil, a.noAnswer
	}
	return ticket, nil
}

// lockState is what became of a lock since it was taken.
type lockState int

const (
	lockHeld     lockState = iota // still this run's, as far as can be told
	lockReleased                  // Release gave it up
	lockStolen                    // another run took it, or it was unlocked
)

// infoForResume returns the info to take the lock back with, and whether
// it's this run's now. The info is l's own, without its jobs, which are over by
// then. It's nil when l is already released.
func (l *Lock) infoForResume(a *asker) (*LockInfo, lockState) {
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	if l.released {
		return nil, lockReleased
	}
	state := lockHeld
	if _, held, err := l.stillOurs(a); err != nil {
		debugf("yielding on %s: %v", l.conn.Name, err)
	} else if !held {
		state = lockStolen
	}
	next := *l.Info
	next.Dir = runDir(l.conn)
	next.Jobs, next.JobPGID = nil, 0
	next.JobStarted = time.Time{}
	return &next, state
}

// resumeWith makes l the held lock again, with info as written to the host.
func (l *Lock) resumeWith(info *LockInfo) {
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	l.Info = info
	l.released, l.lost = false, false
}

// heartbeatRunning reports whether StartHeartbeat was called and not stopped.
func (l *Lock) heartbeatRunning() bool {
	l.heartbeatMu.Lock()
	defer l.heartbeatMu.Unlock()
	return l.heartbeatStop != nil
}

package lock

// Gives a held lock to runs that are waiting for the host, and takes it back.

import (
	"context"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// resumeWaitLimit is how long a run that yielded waits to get the host back,
// and one that let it go for want of work (see WithReturn). It isn't lock.timeout:
// the runs it let in may be long, and a run shouldn't fail for having let them
// in. A var so tests can shorten it.
var resumeWaitLimit = time.Hour

// Yield releases the host to runs waiting from other directories, then takes
// it back once they've had their turn. Runs of l's own directory are held
// back meanwhile, so they don't change its files.
//
// On a shared host it gives up all its slots if the runs in line need any of
// them (see Demand), and comes back with one.
//
// The run comes back the way it took the host: for all of it if that was with
// WithExclusive, whatever opts say, and else as the host's config has it.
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
	options := newAcquireOptions(opts)
	a := &asker{conn: l.conn, ctx: ctx, slow: options.slowFunc}
	defer func() {
		if err == nil {
			err = a.noAnswer
		}
		if errors.IsCode(err, errors.ErrInterrupted) && ctx.Err() != nil {
			err = resumeInterruptedError(l.conn.Name, ctx.Err())
		}
	}()
	info := l.infoForResume()
	if info == nil {
		return false, errors.New(errors.ErrLockFailed,
			"Can't yield the lock on "+l.conn.Name+": this run already released it",
			"This is unexpected - please report this bug!")
	}

	// The ticket is written before the lock is released and removed after
	// it's ours again, so there's no moment when a run of this directory
	// could take the host without seeing that we're coming back.
	b := l.bidAgain(info)
	b.warn = options.warnFunc
	b.ticket, err = l.joinToResume(a, cfg, b)
	if err != nil || b.ticket == nil {
		return false, err
	}
	defer b.ticket.leave(a)

	hadHeartbeat := l.heartbeatRunning()
	if err := l.release(a); err != nil {
		return false, err
	}
	got, err := a.waitForHost(cfg, b, options, resumeWaitLimit)
	if err != nil {
		return true, err
	}
	l.resumeWith(info, got)
	if hadHeartbeat {
		l.StartHeartbeat()
	}
	return true, nil
}

// joinToResume takes a place in line, for b, behind the runs that need the host
// or some of its slots from l. It returns nil when there are none, or when the
// ticket can't be written.
//
// A run that has lost the host has nothing to keep. It waits in line in any
// case, and a ticket that couldn't be written comes back without a place, as
// with JoinQueue.
func (l *Lock) joinToResume(a *asker, cfg config.LockConfig, b *bid) (*Ticket, error) {
	state, err := a.look(cfg, b)
	if err != nil {
		debugf("couldn't read the queue on %s, keeping the lock: %v", a.conn.Name, err)
		return nil, a.noAnswer
	}
	self, _, held := l.findIn(state, b.info)
	// With nobody to yield to, there's no wait to interrupt. A parallel
	// run can check between tasks even after the user stopped it.
	if held && state.demand(self) == DemandNone {
		return nil, nil
	}
	if err := a.ctx.Err(); err != nil {
		return nil, resumeInterruptedError(a.conn.Name, err)
	}

	var lastEpoch int64
	for i := range state.tickets {
		lastEpoch = max(lastEpoch, state.tickets[i].epoch)
	}
	ticket := a.joinQueue(cfg, b.queuedRun(true), lastEpoch)
	if ticket.name == "" && held {
		return nil, a.noAnswer
	}
	return ticket, nil
}

// infoForResume returns the info to take the lock back with: l's own, without
// its jobs, which are over by then. It's nil when l is already released.
func (l *Lock) infoForResume() *LockInfo {
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	if l.released {
		return nil
	}
	next := *l.Info
	next.Dir = runDir(l.conn)
	next.Jobs, next.JobPGID = nil, 0
	next.JobStarted = time.Time{}
	return &next
}

// resumeWith makes l the held lock again, with info and got as written to the
// host.
func (l *Lock) resumeWith(info *LockInfo, got *grant) {
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	l.Info = info
	l.released, l.lost = false, false
	l.placeMu.Lock()
	defer l.placeMu.Unlock()
	l.Dir, l.slots, l.capacity = got.dir, got.slots, got.capacity
}

// heartbeatRunning reports whether StartHeartbeat was called and not stopped.
func (l *Lock) heartbeatRunning() bool {
	l.heartbeatMu.Lock()
	defer l.heartbeatMu.Unlock()
	return l.heartbeatStop != nil
}

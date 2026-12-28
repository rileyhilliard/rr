package lock

// Gives a held lock to runs that are waiting for the host, and takes it back.

import (
	"context"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// resumeWaitLimit is how long a run that yielded waits to get the host back.
// It isn't lock.timeout: the runs it let in may be long, and a run shouldn't
// fail for having let them in. A var so tests can shorten it.
var resumeWaitLimit = time.Hour

// Yield releases the host to runs waiting from other directories, then takes
// it back once they've had their turn. Runs of l's own directory are held
// back meanwhile, so they don't change its files.
//
// l stays the same lock throughout: afterwards its heartbeat runs if it ran
// before, and callbacks holding l keep working. Its job (SetJobPGID) is
// cleared. yielded is false, and l was never let go, when nobody else could
// use the host or the ticket to come back couldn't be written.
//
// WithWaitFunc, WithWarnFunc and WithLogger work as in Acquire; WithContext
// replaces ctx. Don't call l's other methods while Yield runs; to stop it,
// cancel ctx.
//
// It returns an ErrInterrupted error when ctx is done first, and an ErrLock
// error when the host doesn't come back within an hour, a lock command fails,
// or l was already released. After an error l is released and Release does
// nothing, unless removing the lock is what failed: Release then tries again.
func (l *Lock) Yield(ctx context.Context, cfg config.LockConfig, opts ...AcquireOption) (yielded bool, err error) {
	if l == nil || !host.HasClient(l.conn) || l.Info == nil {
		return false, nil // no lock to give up, as when locking is off
	}
	info, held := l.infoForResume()
	if !held {
		return false, errors.New(errors.ErrLock,
			"Can't yield the lock on "+l.conn.Name+": this run already released it",
			"This is unexpected - please report this bug!")
	}
	options := &acquireOptions{logger: defaultLogger, ctx: ctx}
	for _, opt := range opts {
		opt(options)
	}

	// The ticket is written before the lock is released and removed after
	// it's ours again, so there's no moment when a run of this directory
	// could take the host without seeing that we're coming back.
	ticket := joinToResume(l.conn, cfg, info)
	if ticket == nil {
		return false, nil
	}
	defer ticket.Leave()

	hadHeartbeat := l.heartbeatRunning()
	if err := l.Release(); err != nil {
		return false, err
	}
	if err := waitForLock(l.conn, cfg, info, options, resumeWaitLimit, ticket); err != nil {
		return true, err
	}
	l.resumeWith(info)
	if hadHeartbeat {
		l.StartHeartbeat()
	}
	return true, nil
}

// joinToResume takes a place in line behind the runs that could use the host
// if this one, described by info, let go of it. It returns nil when there are
// none, or when the ticket can't be written.
func joinToResume(conn *host.Connection, cfg config.LockConfig, info *LockInfo) *Ticket {
	live, err := liveTickets(conn, cfg, nil)
	if err != nil {
		debugf("couldn't read the queue on %s, keeping the lock: %v", conn.Name, err)
		return nil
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
	if !someoneWaits {
		return nil
	}

	ticket := joinQueue(conn, cfg, newQueuedRun(info.Command, info.Dir, true), lastEpoch)
	if ticket.name == "" {
		return nil
	}
	return ticket
}

// infoForResume returns the info to take the lock back with: l's own, without
// the job, which is over by then. held is false when l is already released.
func (l *Lock) infoForResume() (info *LockInfo, held bool) {
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	if l.released {
		return nil, false
	}
	next := *l.Info
	next.Dir = runDir(l.conn)
	next.JobPGID = 0
	next.JobStarted = time.Time{}
	return &next, true
}

// resumeWith makes l the held lock again, with info as written to the host.
func (l *Lock) resumeWith(info *LockInfo) {
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	l.Info = info
	l.released = false
}

// heartbeatRunning reports whether StartHeartbeat was called and not stopped.
func (l *Lock) heartbeatRunning() bool {
	l.heartbeatMu.Lock()
	defer l.heartbeatMu.Unlock()
	return l.heartbeatStop != nil
}

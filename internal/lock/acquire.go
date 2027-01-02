package lock

// Acquire and TryAcquire: how a run asks for a host. What they do is in attempt.go.

import (
	"context"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// retryInterval is how long Acquire waits between attempts on a held lock.
var retryInterval = 2 * time.Second

// SetRetryIntervalForTesting sets how long Acquire waits between attempts
// and returns a func that restores the old value. It's for tests that wait
// on a lock and can't afford the default interval; don't call it otherwise,
// and don't call it while an Acquire is running.
func SetRetryIntervalForTesting(d time.Duration) func() {
	old := retryInterval
	retryInterval = d
	return func() { retryInterval = old }
}

// Acquire takes conn's host for a run of command, and waits for it when it can't
// have it yet: first in the queue (see Ticket), for up to cfg.Timeout.
//
// On a host with one slot, or with WithExclusive, the run gets the whole host.
// mkdir of <lock.dir>/rr.lock decides who does (see takeFreeLock). Otherwise it
// gets one of the host's slots, next to runs that work in other directories
// (see joinShared). Either way the lock is per host, not per project.
//
// Runs that are gone lose the host. One is stale when its info.json hasn't been
// touched for longer than cfg.Stale. The holder's heartbeat touches that file
// every 30s, so staleness is measured from the last heartbeat, not from when
// the lock was taken. The commands such a run left on the host are stopped
// first (see takeAbandoned).
//
// The command parameter is stored in the lock info for monitoring purposes.
//
// Options can be passed to configure behavior:
//   - WithWarnFunc(fn): Report a stolen stale or dead-holder lock
//   - WithWaitFunc(fn): Report the holders once, when the wait starts
//   - WithSlowFunc(fn): Report the first command the host is slow to answer
//   - WithContext(ctx): Stop waiting when ctx is done
//   - WithExclusive(on): Take the whole host
//   - WithReturn(): Wait longer than timeout, for a run that had the host before
//   - WithPatience(fn): Wait on after timeout while fn returns true
//
// It returns an ErrLock error when the time is up, an ErrLockFailed error when
// the host can't lock, or can't say which directory a sharing run works in, an
// ErrSSH error when a command can't run, and an ErrInterrupted error when ctx
// is done.
func Acquire(conn *host.Connection, cfg config.LockConfig, command string, opts ...AcquireOption) (*Lock, error) {
	options := newAcquireOptions(opts)
	a, b, err := prepare(conn, cfg, command, options)
	if err != nil {
		return nil, err
	}
	limit := cfg.Timeout
	if options.returns {
		limit = max(limit, resumeWaitLimit)
	}
	got, err := a.waitForHost(cfg, b, options, limit)
	if err != nil {
		return nil, err
	}
	return a.keep(newLock(conn, cfg, b, got))
}

// keep returns l, unless the run was stopped while the host answered. It then gives
// the host up again, and returns an ErrInterrupted error.
func (a *asker) keep(l *Lock) (*Lock, error) {
	cause := a.ctx.Err()
	if cause == nil {
		return l, nil
	}
	if err := l.Release(); err != nil {
		debugf("couldn't give %s up after the run was stopped: %v", a.conn.Name, err)
	}
	return nil, InterruptedError(a.conn.Name, cause)
}

// TryAcquire is Acquire without the wait. It's for balancing load over several
// hosts: if one can't be had, the caller tries the next.
//
// It returns a *HeldError, for which errors.Is(err, ErrLocked) holds, when the
// run can't have the host now. That goes for a free host that other runs are in
// line for too. A caller that keeps retrying joins that line with JoinQueue and
// WithTicket. The other errors are those of Acquire.
func TryAcquire(conn *host.Connection, cfg config.LockConfig, command string, opts ...AcquireOption) (*Lock, error) {
	options := newAcquireOptions(opts)
	a, b, err := prepare(conn, cfg, command, options)
	if err != nil {
		return nil, err
	}
	b.ticket = options.ticket
	got, wait, err := a.tryHost(cfg, b)
	if err != nil {
		return nil, err
	}
	if got == nil {
		return nil, &HeldError{Wait: wait}
	}
	return a.keep(newLock(conn, cfg, b, got))
}

// newAcquireOptions applies opts.
func newAcquireOptions(opts []AcquireOption) *acquireOptions {
	options := &acquireOptions{ctx: context.Background()}
	for _, opt := range opts {
		opt(options)
	}
	return options
}

// prepare describes the run that wants conn's host, and makes sure lock.dir is
// there.
func prepare(conn *host.Connection, cfg config.LockConfig, command string, options *acquireOptions) (*asker, *bid, error) {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return nil, nil, err
	}
	if err := options.ctx.Err(); err != nil {
		return nil, nil, InterruptedError(conn.Name, err)
	}
	debugf("locking %s (%s): dir=%s, timeout=%s, stale=%s", conn.Name, conn.Client.GetAddress(), LockDir(cfg), cfg.Timeout, cfg.Stale)

	info, err := NewLockInfo(command)
	if err != nil {
		return nil, nil, errors.WrapWithCode(err, errors.ErrLockFailed,
			"Couldn't create lock info",
			"Check your hostname and user environment variables.")
	}
	info.Dir = runDir(conn)

	a := &asker{conn: conn, ctx: options.ctx, slow: options.slowFunc}
	if on(cfg).Dir != "/tmp" {
		if err := a.createBaseDir(cfg); err != nil {
			return nil, nil, err
		}
	}
	return a, newBid(conn, info, options), nil
}

// createBaseDir makes lock.dir, which holds the lock directory, if it isn't
// there yet.
func (a *asker) createBaseDir(cfg config.LockConfig) error {
	answer, err := a.ask(on(cfg).MakeDir())
	if err != nil {
		return lockCommandError(err)
	}
	if answer.ExitCode != 0 {
		return lockFailedError(a.conn.Name, "create the lock directory", on(cfg).Dir, answer.ExitCode, answer.Stderr)
	}
	return nil
}

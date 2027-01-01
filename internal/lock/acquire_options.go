package lock

// What a caller can ask of Acquire and the others that get a run a host.

import "context"

// AcquireOption configures lock acquisition behavior.
type AcquireOption func(*acquireOptions)

type acquireOptions struct {
	warnFunc func(msg string)
	waitFunc func(Wait)
	ctx      context.Context
	ticket   *Ticket
	returns  bool
	whole    bool
	idleOnly bool
	patience func() bool
	slowFunc func()
}

// WithWarnFunc sets a callback for user-visible warnings: a stolen stale lock,
// and later that this run lost the lock or left a command running. It's the
// only way those warnings surface: the lock package doesn't print, so the
// caller decides how to show them (a phase event in structured mode, a warning
// line in pretty mode). It can be called from another goroutine, and must not
// use the lock.
func WithWarnFunc(fn func(msg string)) AcquireOption {
	return func(o *acquireOptions) {
		o.warnFunc = fn
	}
}

// WithWaitFunc sets a callback Acquire calls once, the first time it can't
// have the host and starts waiting, so the caller can say who it's waiting on
// and why.
func WithWaitFunc(fn func(Wait)) AcquireOption {
	return func(o *acquireOptions) {
		o.waitFunc = fn
	}
}

// WithPatience makes Acquire wait on, in its place in line, for as long as fn
// returns true once the timeout is over. It's for a run that has something else
// to do meanwhile.
func WithPatience(fn func() bool) AcquireOption {
	return func(o *acquireOptions) {
		o.patience = fn
	}
}

// WithContext makes Acquire and TryAcquire stop waiting for the host or
// the lock when ctx is done. They then return an
// ErrInterrupted error that wraps ctx.Err(), so errors.Is(err,
// context.Canceled) holds.
func WithContext(ctx context.Context) AcquireOption {
	return func(o *acquireOptions) {
		o.ctx = ctx
	}
}

// WithTicket makes TryAcquire take its turn from t's place in line. Acquire
// keeps its own ticket and ignores this option.
func WithTicket(t *Ticket) AcquireOption {
	return func(o *acquireOptions) {
		o.ticket = t
	}
}

// WithReturn is for a run that had the host before and let it go. Acquire then
// waits as long as Yield would to get it back, not lock.timeout: a run
// shouldn't fail for having let others in.
func WithReturn() AcquireOption {
	return func(o *acquireOptions) {
		o.returns = true
	}
}

// WithExclusive makes the run take the whole host, whatever slots the host's
// config gives it. on is the run's own setting, so callers can pass it as is.
func WithExclusive(on bool) AcquireOption {
	return func(o *acquireOptions) {
		o.whole = on
	}
}

// WithIdleOnly makes TryAcquire take the host only if nobody has it. A host
// that's shared counts as held then, even with a free slot.
func WithIdleOnly() AcquireOption {
	return func(o *acquireOptions) {
		o.idleOnly = true
	}
}

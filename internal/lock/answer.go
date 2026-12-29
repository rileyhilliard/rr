package lock

// How long the lock package waits for a host to answer a command.

import "time"

// answerLimit is how long a host gets to answer one lock command. They take
// milliseconds, or a few seconds on a busy machine with a slow login shell, so
// a host that needs longer is hung. A var so tests can shorten it.
var answerLimit = 20 * time.Second

// removalExtra is what removing a lock may take on top of that: the host can
// wait for another removal (removalWaitSeconds), and then stop what the lock's
// run left behind.
var removalExtra = 20 * time.Second

// slowAnswer is how long a command goes unanswered before WithSlowFunc's
// callback hears of it.
var slowAnswer = 5 * time.Second

// SetAnswerLimitForTesting sets how long a host gets to answer a lock command,
// with the slow notice at a quarter of it, and returns a func that restores
// the old values. Don't call it outside tests, or while a lock is in use.
func SetAnswerLimitForTesting(limit time.Duration) func() {
	oldLimit, oldExtra, oldSlow := answerLimit, removalExtra, slowAnswer
	answerLimit, removalExtra, slowAnswer = limit, 0, limit/4
	return func() { answerLimit, removalExtra, slowAnswer = oldLimit, oldExtra, oldSlow }
}

// WithSlowFunc sets a callback that Acquire and TryAcquire call when the host
// has left a command unanswered for a few seconds, so the caller can say which
// host the run is waiting on. It's called at most once, and not for a lock that
// is only held. It can be called from another goroutine.
func WithSlowFunc(fn func()) AcquireOption {
	return func(o *acquireOptions) {
		o.slowFunc = fn
	}
}

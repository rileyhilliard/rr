package lock

// How long the lock package waits for a host to answer a command.

import (
	"context"
	stderrors "errors"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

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

// asker runs the commands of one lock operation in order. Even a best-effort
// read, like looking for a place in line, can cost the run its connection.
// noAnswer lets the caller report that when there's no next command to do it.
type asker struct {
	conn     *host.Connection
	ctx      context.Context
	slow     func()
	noAnswer error
}

// background is for lock operations with no caller context.
func background(conn *host.Connection) *asker {
	return &asker{conn: conn, ctx: context.Background()}
}

func (a *asker) ask(cmd string) (host.Answer, error) {
	return a.askWithin(answerLimit, cmd)
}

func (a *asker) askWithin(limit time.Duration, cmd string) (host.Answer, error) {
	defer a.watchSlow()()
	answer, err := a.conn.Ask(a.ctx, limit, cmd)
	if stderrors.Is(err, sshutil.ErrNoAnswer) {
		a.noAnswer = err
	}
	return answer, err
}

// watchSlow starts the notice timer for one command. Its return value stops
// the timer or waits for the callback to finish before the caller goes on.
func (a *asker) watchSlow() func() {
	if a.slow == nil {
		return func() {}
	}
	done := make(chan struct{})
	timer := time.AfterFunc(slowAnswer, func() {
		defer close(done)
		a.slow()
	})
	return func() {
		if !timer.Stop() {
			<-done
			a.slow = nil
		}
	}
}

// acquireError gives an interrupted command the same message as an
// interrupted wait between attempts.
func (a *asker) acquireError(err error) error {
	if errors.IsCode(err, errors.ErrInterrupted) && a.ctx.Err() != nil {
		return InterruptedError(a.conn.Name, a.ctx.Err())
	}
	return err
}

// commandError keeps the host's name and advice when it didn't answer.
func commandError(cause error, message string) error {
	if stderrors.Is(cause, sshutil.ErrNoAnswer) {
		return cause
	}
	return errors.WrapWithCode(cause, errors.ErrSSH, message, "Check your SSH connection.")
}

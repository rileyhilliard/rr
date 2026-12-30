package host

// Bounds how long rr waits for a host that let it connect but may not answer.

import (
	"context"
	stderrors "errors"
	"fmt"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// AnswerLimit is how long a host gets to answer one of rr's own short commands.
// They take milliseconds, or a few seconds on a busy machine with a slow login
// shell, so a host that needs longer is hung.
const AnswerLimit = 20 * time.Second

// SlowAnswer is how long a host can keep rr waiting before rr says so.
const SlowAnswer = 5 * time.Second

// SlowMessage says that hostName hasn't answered for SlowAnswer.
func SlowMessage(hostName string) string {
	return fmt.Sprintf("'%s' hasn't answered for %s. rr gives up on it after %s.", hostName, SlowAnswer, AnswerLimit)
}

// stopGrace is how long a command that's under way gets to finish once the
// caller's context has ended. A host that works needs milliseconds, and cutting
// a lock command short would leave rr not knowing what it did. A var so tests
// can shorten it.
var stopGrace = 3 * time.Second

// SetStopGraceForTesting sets how long a command may go on once its caller's
// context has ended, and returns a func that restores the old value. Don't call
// it outside tests, or while a command is under way.
func SetStopGraceForTesting(d time.Duration) func() {
	old := stopGrace
	stopGrace = d
	return func() { stopGrace = old }
}

// Answer is what a command printed and how it exited.
type Answer struct {
	Stdout, Stderr []byte
	ExitCode       int
}

// Await runs ask and returns what it returns, but waits no longer than limit,
// or than stopGrace once ctx has ended. It then returns an error that wraps
// sshutil.ErrNoAnswer, and ctx's error too if that's why it stopped. ask goes
// on in the background, so it mustn't write to anything the caller reads.
func Await[T any](ctx context.Context, limit time.Duration, ask func() (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	answered := make(chan outcome, 1) // buffered, so a late answer doesn't keep the goroutine around
	go func() {
		value, err := ask()
		answered <- outcome{value, err}
	}()

	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case o := <-answered:
		return o.value, o.err
	case <-timer.C:
		var none T
		return none, sshutil.ErrNoAnswer
	case <-ctx.Done():
	}

	grace := time.NewTimer(min(stopGrace, limit))
	defer grace.Stop()
	select {
	case o := <-answered:
		return o.value, o.err
	case <-grace.C:
		var none T
		return none, stderrors.Join(ctx.Err(), sshutil.ErrNoAnswer)
	}
}

// Within is Await for a question to c's host that rr can't go on without. When
// the host doesn't answer, it closes the connection, and every later question
// on it fails at once with the same error. So a hung host costs one limit, not
// one for each command.
//
// The error is ErrSSH, or ErrInterrupted when ctx has ended. That's up to each
// caller's own ctx: a wait that was called off doesn't make the next caller's
// failure a stop. Both wrap sshutil.ErrNoAnswer. Don't use it beside a command of the user's on the same
// connection, which closing it would end.
func Within[T any](ctx context.Context, c *Connection, limit time.Duration, ask func() (T, error)) (T, error) {
	if err := c.givenUp(); err != nil {
		var none T
		return none, orStopped(ctx, c.Name, err)
	}
	value, err := Await(ctx, limit, ask)
	if !stderrors.Is(err, sshutil.ErrNoAnswer) {
		return value, err
	}
	// ask can say so itself, before limit or after ctx ended. Either way the
	// caller gets the one error that names the host.
	if ctx.Err() != nil {
		limit = min(stopGrace, limit)
	}
	return value, orStopped(ctx, c.Name, c.giveUp(noAnswerError(c.Name, limit)))
}

// Ask runs a short command on c's host, under Within's rules. A non-zero exit
// isn't an error.
func (c *Connection) Ask(ctx context.Context, limit time.Duration, cmd string) (Answer, error) {
	return Within(ctx, c, limit, func() (Answer, error) {
		stdout, stderr, exitCode, err := c.Client.Exec(cmd)
		return Answer{Stdout: stdout, Stderr: stderr, ExitCode: exitCode}, err
	})
}

// aliveCheckInterval is how often AskWhileAlive checks on a host, and
// silenceLimit how long a check may go unanswered. Vars so tests can shorten
// them.
var (
	aliveCheckInterval = 15 * time.Second
	silenceLimit       = 45 * time.Second
)

// SetAliveChecksForTesting sets how often AskWhileAlive checks on a host and how
// long a check may go unanswered, and returns a func that restores the old
// values. Don't call it outside tests, or while a command is under way.
func SetAliveChecksForTesting(interval, silence time.Duration) func() {
	oldInterval, oldSilence := aliveCheckInterval, silenceLimit
	aliveCheckInterval, silenceLimit = interval, silence
	return func() { aliveCheckInterval, silenceLimit = oldInterval, oldSilence }
}

// AskWhileAlive is Ask for a command that can rightly take long, such as
// deleting a big directory. It has no time limit. It gives up on the host, as
// Within does, once the SSH connection itself stops answering, which on a host
// that's only slow it doesn't.
func (c *Connection) AskWhileAlive(cmd string) (Answer, error) {
	if err := c.givenUp(); err != nil {
		return Answer{}, err
	}
	type outcome struct {
		answer Answer
		err    error
	}
	answered := make(chan outcome, 1) // buffered, so a late answer doesn't keep the goroutine around
	go func() {
		stdout, stderr, exitCode, err := c.Client.Exec(cmd)
		answered <- outcome{Answer{Stdout: stdout, Stderr: stderr, ExitCode: exitCode}, err}
	}()

	for {
		select {
		case o := <-answered:
			return o.answer, c.checked(o.err)
		case <-time.After(aliveCheckInterval):
		}

		alive := make(chan struct{})
		go func() {
			defer close(alive)
			// An error means the connection broke, which ends the command too.
			_, _, _ = c.Client.SendRequest("keepalive@openssh.com", true, nil)
		}()
		select {
		case o := <-answered:
			return o.answer, c.checked(o.err)
		case <-alive:
		case <-time.After(silenceLimit):
			return Answer{}, c.giveUp(noAnswerError(c.Name, silenceLimit))
		}
	}
}

// checked is a command's err. When the client itself says the host doesn't
// answer, because it couldn't open a session, that ends the connection too.
func (c *Connection) checked(err error) error {
	if !stderrors.Is(err, sshutil.ErrNoAnswer) {
		return err
	}
	return c.giveUp(noAnswerError(c.Name, AnswerLimit))
}

// givenUp returns why rr gave up on the connection, nil if it hasn't.
func (c *Connection) givenUp() error {
	c.noAnswerMu.Lock()
	defer c.noAnswerMu.Unlock()
	return c.noAnswer
}

// giveUp closes the connection because of err, and returns the first reason
// rr gave up on it.
func (c *Connection) giveUp(err error) error {
	c.noAnswerMu.Lock()
	defer c.noAnswerMu.Unlock()
	if c.noAnswer == nil {
		c.noAnswer = err
		_ = c.Close() // the connection is of no use, whatever closing it says
	}
	return c.noAnswer
}

// orStopped is noAnswer, or an ErrInterrupted error if the caller's ctx ended.
func orStopped(ctx context.Context, hostName string, noAnswer error) error {
	if ctx.Err() == nil {
		return noAnswer
	}
	return errors.WrapWithCode(stderrors.Join(ctx.Err(), sshutil.ErrNoAnswer), errors.ErrInterrupted,
		fmt.Sprintf("Stopped while waiting for '%s' to answer", hostName),
		"The host accepted the connection but no command came back. Run the command again when you want it to run.")
}

// noAnswerError says that hostName didn't answer within limit.
func noAnswerError(hostName string, limit time.Duration) error {
	return errors.WrapWithCode(sshutil.ErrNoAnswer, errors.ErrSSH,
		fmt.Sprintf("'%s' didn't answer within %s", hostName, limit),
		"It accepts SSH connections, but commands don't come back, so it may be hung or overloaded. Use another host until it recovers.")
}

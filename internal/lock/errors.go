package lock

// What goes wrong with a lock, in words for the person or agent that waits for it.

import (
	"context"
	stderrors "errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
)

// ErrLocked is what every HeldError from TryAcquire is, for errors.Is.
var ErrLocked = stderrors.New("lock is held by another process")

// HeldError is TryAcquire's answer when the run can't have the host now. Wait
// says why, and who has it. errors.Is(err, ErrLocked) holds for it.
type HeldError struct{ Wait Wait }

func (e *HeldError) Error() string {
	return fmt.Sprintf("%s (%s)", ErrLocked, e.Wait.Reason)
}

func (e *HeldError) Unwrap() error { return ErrLocked }

// timeoutError is the error for a run that waited for hostName for as long as
// it may. wait is what it still waited for at its last try.
func timeoutError(hostName string, waited time.Duration, wait Wait) error {
	return errors.New(errors.ErrLock,
		fmt.Sprintf("Lock timeout after %s: %s", waited, wait.stillTrue(hostName)), wait.advice(hostName))
}

// advice is what someone can do about a wait that took too long. 'rr unlock'
// without a slot ends every run on the host, so it's only for a host that one
// run has.
func (w Wait) advice(hostName string) string {
	switch w.Reason {
	case WaitFull:
		return fmt.Sprintf("Wait for one of them to finish. If one is stuck, 'rr ps' shows its slot and 'rr unlock %s --slot N' releases that one. Without --slot it releases all of them.", hostName)
	case WaitSameDir:
		return "Runs in the same directory take turns. Wait for the other one to finish, or give this run a directory of its own."
	case WaitSlotsValue:
		return fmt.Sprintf("Set the same slots for %s in ~/.rr/config.yaml on every machine that uses it. Until then, wait for the runs there to finish.", hostName)
	case WaitExclusive:
		return "Wait for them to finish. If this run can share the host, leave out --exclusive, or exclusive: true in its task."
	case WaitInLine:
		return "Wait for its turn. 'rr ps' lists the runs in line."
	case WaitLockBusy:
		if w.busy != nil {
			return "Try again. If it keeps happening, the host may be out of memory."
		}
		return w.mutex.advice(hostName)
	}
	if w.Slots > 1 {
		return "Wait for them to finish. 'rr ps' shows who has the host."
	}
	return fmt.Sprintf("Wait for it to finish or run 'rr unlock %s' if it's stuck.", hostName)
}

// InterruptedError is the error a lock wait returns when its context is done
// before it gets the lock: Acquire's, and the load-balanced wait across
// hosts. hostName names the host or hosts waited on. It isn't ErrLock: the
// lock wasn't the problem, and an agent that retries a held lock shouldn't
// retry a run the user stopped.
func InterruptedError(hostName string, cause error) error {
	return errors.WrapWithCode(stopReason{cause}, errors.ErrInterrupted,
		fmt.Sprintf("Stopped waiting for the lock on %s", hostName),
		"Nothing ran. Run the command again when you want it to run.")
}

// resumeInterruptedError is InterruptedError for a run that was already under
// way: it's waiting to go on, not to start.
func resumeInterruptedError(hostName string, cause error) error {
	return errors.WrapWithCode(stopReason{cause}, errors.ErrInterrupted,
		fmt.Sprintf("Stopped while waiting to get %s back", hostName),
		"Tasks that finished before this keep their results.")
}

// stopReason says in words why a lock wait's context ended, where the
// context error would print "context canceled". It unwraps to that error,
// so errors.Is still matches context.Canceled or DeadlineExceeded.
type stopReason struct{ cause error }

func (s stopReason) Error() string {
	if stderrors.Is(s.cause, context.DeadlineExceeded) {
		return "rr's time limit for the run ran out"
	}
	return "rr was stopped (Ctrl+C or SIGTERM)"
}

func (s stopReason) Unwrap() error { return s.cause }

// LostError is what's wrong with a run that lost its lock on hostName while it
// was using the host.
func LostError(hostName string) error {
	return errors.New(errors.ErrLock,
		fmt.Sprintf("Another run took over %s while this one was using it", hostName),
		"What ran there was stopped or shared the host, so don't trust its result. Run it again. This happens when the machine running rr sleeps or hangs for longer than lock.stale, or after 'rr unlock'.")
}

// notHolderError is for something this run can't do on hostName any more.
func notHolderError(hostName string) error {
	return errors.New(errors.ErrLock,
		fmt.Sprintf("This run doesn't hold the lock on %s any more", hostName),
		"Another run may be using the host. This happens when this machine sleeps for longer than lock.stale, or after 'rr unlock'. Run the command again.")
}

// unrecordedError is for a command that didn't start because the host couldn't
// write it down in lockDir (see sshutil.JobDir).
func unrecordedError(hostName, lockDir string) error {
	return errors.New(errors.ErrLockFailed,
		fmt.Sprintf("The command didn't start: %s can't write to %s", hostName, lockDir),
		"rr records each command there, so that no other run starts on top of it. Check that the disk has space and the directory is writable, or set lock.dir to another directory.")
}

// unknownDirError is for a host that didn't say which directory dir is there.
func unknownDirError(hostName, dir string) error {
	return errors.New(errors.ErrLockFailed,
		fmt.Sprintf("Couldn't tell which directory %q is on %s", dir, hostName),
		"rr needs to know, so that two runs don't share a directory. Check the host's dir, and that commands run in its login shell.")
}

// lockCommandError is the error for a lock command that never ran on the
// host. It says nothing about the lock, so it isn't a lock error.
func lockCommandError(cause error) error {
	return commandError(cause, "Lock command failed")
}

// lockFailedError is the error for a path the host can't create or write
// while taking the lock; action says which, as in "create the lock
// directory". The host's output goes in the message: it's the only reason
// there is.
func lockFailedError(hostName, action, path string, exitCode int, stderr []byte) error {
	reason := strings.TrimSpace(string(stderr))
	if reason == "" {
		reason = fmt.Sprintf("the command exited %d", exitCode)
	}
	return errors.New(errors.ErrLockFailed,
		fmt.Sprintf("Couldn't %s %s on %s: %s", action, path, hostName, reason),
		fmt.Sprintf("No other run holds this lock. Check that %s is writable and its disk has space, or set lock.dir to another directory.",
			filepath.Dir(path)))
}

package lock

// What keeps a command from changing a shared lock in time: another one that
// doesn't let go of the host's mutex, or that is removing something from the lock.

import (
	stderrors "errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// mutexHeldPrefix starts the line on stderr with which a command says who kept
// the mutex from it: the pid and then the guard's path.
const mutexHeldPrefix = "rr-mutex-held "

// mutexHeldError is why a command didn't get the host's mutex in time.
type mutexHeldError struct {
	pid   int    // the process on the host that has it, 0 when unknown
	guard string // the file that names that process (see withMutex), "" when unknown
}

func (e *mutexHeldError) Error() string {
	if !e.namesProcess() {
		return "another run has been changing the lock there for too long"
	}
	return e.who() + " there has been changing the lock for too long" + e.where()
}

func (e *mutexHeldError) namesProcess() bool { return e.pid > 0 && e.guard != "" }

// who is the process that has the mutex, for messages that say where it is.
func (e *mutexHeldError) who() string {
	if !e.namesProcess() {
		return "another process"
	}
	return fmt.Sprintf("process %d", e.pid)
}

// where adds the file that names the process, when both are known.
func (e *mutexHeldError) where() string {
	if !e.namesProcess() {
		return ""
	}
	return fmt.Sprintf(" (%s names it)", e.guard)
}

// advice is what someone can do about it. The process can be any, where the
// host can't tell that a guard is older than the process with its pid.
func (e *mutexHeldError) advice(hostName string) string {
	if !e.namesProcess() {
		return "Try again in a minute. If that doesn't help, look on the host for a stopped process whose pid is in one of the rr.mutex files in lock.dir."
	}
	return fmt.Sprintf("Look at process %d on %s. If it's a shell that rr started and it's stuck, stop it. If it has nothing to do with rr, delete %s. 'rr unlock' doesn't help here.",
		e.pid, hostName, e.guard)
}

// isMutexHeld reports whether err is about the mutex. Another command would wait for
// it just as long.
func isMutexHeld(err error) bool {
	_, held := stderrors.AsType[*mutexHeldError](err)
	return held
}

// exitKilled is what a shell adds to the number of the signal that ended a command.
const exitKilled = 128

// busyError is why a command couldn't change the lock for now: another one was
// removing something from it, whose guard expires, or the host killed the command.
// Trying again helps.
type busyError struct {
	reason string
	killed bool // the host killed the command, which may have done its work by then
}

func (e *busyError) Error() string { return e.reason }

// wasKilled reports whether the host killed the command that err is about.
func wasKilled(err error) bool {
	busy, ok := stderrors.AsType[*busyError](err)
	return ok && busy.killed
}

// blockedError is the structured error for a change that the host couldn't make
// this time. Its message says what that was, because some callers show only
// the message, and by is the same for those that have to tell.
type blockedError struct {
	report *errors.Error
	by     error // a *mutexHeldError or a *busyError
}

func (e *blockedError) Error() string   { return e.report.Error() }
func (e *blockedError) Unwrap() []error { return []error{e.report, e.by} }

// blocked is the error for action, which by was in the way of.
func blocked(hostName, action string, by error, advice string) error {
	what := fmt.Sprintf("Couldn't %s on %s: %s", action, hostName, by)
	return &blockedError{report: errors.New(errors.ErrLockFailed, what, advice), by: by}
}

// mutexHolder reads from a command's answer who kept the mutex from it. It's nil
// when the command says nothing about that.
func mutexHolder(answer host.Answer) *mutexHeldError {
	for line := range strings.Lines(string(answer.Stderr)) {
		said, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), mutexHeldPrefix)
		if !ok {
			continue
		}
		pid, guard, _ := strings.Cut(said, " ")
		number, err := strconv.Atoi(pid)
		if err != nil {
			debugf("the host named no process for %s: %q", guard, pid)
		}
		return &mutexHeldError{pid: number, guard: guard}
	}
	return nil
}

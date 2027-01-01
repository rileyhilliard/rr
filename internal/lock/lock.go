package lock

// The lock on a host: how a run takes it, keeps it, and gives it up.

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/logger"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// defaultLogger returns a logger for lock operations.
// Uses the environment-based logger with [lock] prefix.
var defaultLogger = logger.NewEnvLogger("[lock]")

// debugf logs debug output using the default logger.
// Used by helper functions that don't take a logger.
func debugf(format string, args ...interface{}) {
	defaultLogger.Debug(format, args...)
}

// Lock is a run's hold on a host: all of it, or some of its slots.
type Lock struct {
	// Dir is where the run's info.json and the record of its jobs are on the
	// host: the lock directory, or the run's own in it on a shared host. Only
	// Yield changes it.
	Dir  string
	Info *LockInfo // Info about the lock holder (us)
	conn *host.Connection
	cfg  config.LockConfig // as it was taken with
	warn func(msg string)

	exclusive bool // it was taken with WithExclusive, so Yield takes it back that way

	placeMu  sync.Mutex // guards Dir, slots and capacity; never held while the host is asked
	slots    []int      // the slots it has on a shared host, lowest first. They stay after Release
	capacity int        // how many slots the host has; 0 when this run has all of it

	heartbeatStop chan struct{}
	heartbeatBusy bool
	heartbeatMu   sync.Mutex

	infoMu   sync.Mutex // serializes Info updates, their writes, changes to the slots, and Release
	released bool       // set by Release, cleared when Yield takes the lock back; while set, calls leave the lock dir alone
	lost     bool       // the lock went to another run, or was removed, while we used it
}

// newLock is the lock of a run that just got what it bid for.
func newLock(conn *host.Connection, cfg config.LockConfig, b *bid, got *grant) *Lock {
	return &Lock{
		Dir: got.dir, Info: b.info, conn: conn, cfg: cfg, warn: b.warn,
		exclusive: b.exclusive, slots: got.slots, capacity: got.capacity,
	}
}

// Release gives up the host, or this run's slots on it, so that others can have
// it. Runs beside this one aren't affected.
//
// If the lock isn't this run's any more, it's left alone and Release returns
// nil: another run stole it as stale (this machine slept), or someone ran
// 'rr unlock'. Lost then says so. That goes for a lock dir without a readable
// info.json too. It may be another run that's between its mkdir and its claim,
// while this run never leaves its own that way. An unreadable file goes stale by
// itself.
//
// If a command that was canceled is still cleaning up on the host, the lock
// stays, marked as Stopping, until it's done or another run has waited for it
// long enough (see takeAbandoned).
//
// It returns an ErrSSH error when a command can't run on the host, and an
// ErrLockFailed error when the lock can't be removed. A later call then tries
// again.
func (l *Lock) Release() error {
	if l == nil || l.conn == nil || l.conn.Client == nil {
		return nil // Nothing to release
	}

	return l.release(background(l.conn))
}

// release also runs during Yield, with its context.
func (l *Lock) release(a *asker) error {
	l.StopHeartbeat()

	// Release runs once. A run releases early, when its command finishes,
	// and again when its workflow closes; by then another run may hold the
	// lock, and removing the dir again would delete that run's lock. A
	// removal that fails leaves the lock ours, so a later call retries it.
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	if l.released {
		return nil
	}
	current, held, err := l.stillOurs(a)
	if err != nil {
		return err
	}
	recorder, records := l.conn.Client.(sshutil.JobRecorder)
	leftRunning := false
	if held && records {
		if leftRunning, err = a.leftRunning(recorder); err != nil {
			return lockCommandError(err)
		}
	}
	switch {
	case !held:
	case leftRunning:
		l.Info.Stopping = true
		if err := l.writeInfo(a); errors.IsCode(err, errors.ErrLock) {
			held = false // it changed hands just now
			break
		} else if err != nil {
			return err
		}
		l.warnf("Warning: '%s' is still shutting down on %s. The next run there waits until it's done, for up to %s", ShortCommand(l.Info.Command), l.conn.Name, leftoverLimit)
	default:
		// It can still change hands before the removal gets there.
		if l.Shared() {
			held, err = a.leaveShared(l.cfg, l.Dir, current)
		} else {
			held, _, err = a.removeLockHeldBy(l.Dir, current, 0, ignoreJobs)
		}
		if err != nil {
			return err
		}
	}
	if !held {
		l.setLost(nil)
	}
	if records {
		recorder.RecordJobs(sshutil.JobDir{})
	}
	l.released = true
	return nil
}

// leftRunning asks whether a canceled command is still cleaning up.
func (a *asker) leftRunning(recorder sshutil.JobRecorder) (bool, error) {
	defer a.watchSlow()()
	return host.Within(a.ctx, a.conn, answerLimit, recorder.LeftRunning)
}

// Lost reports whether this run lost the lock while it was using the host:
// another run took it over because this one was silent for too long, or someone
// removed it. A command that ran then was stopped by the other run, or shared
// the host with it. Until the lock is released it asks the host, unless the
// connection is dead: that has no answer, and waiting for one takes minutes.
func (l *Lock) Lost() bool {
	if l == nil || l.conn == nil || l.conn.Client == nil {
		return false
	}
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	if l.lost || l.released {
		return l.lost
	}
	a := l.askAtWork()
	if a.conn.Alive() {
		if _, held, err := l.stillOurs(a); err == nil && !held {
			l.setLost(nil)
		}
	}
	return l.lost
}

// OrLost is err, what came of something this run did on the host. If the run lost
// the lock meanwhile it's LostError instead: that's what made it fail then. nil
// stays nil.
func (l *Lock) OrLost(err error) error {
	if err == nil || errors.IsCode(err, errors.ErrLock) || !l.Lost() {
		return err
	}
	return LostError(l.conn.Name)
}

// setLost notes that the lock isn't ours any more, and warns about it once.
// holder is who has it now, nil when that isn't known. The caller holds infoMu.
func (l *Lock) setLost(holder *LockInfo) {
	if l.lost {
		return
	}
	l.lost = true
	if holder != nil {
		l.warnf("Warning: this run lost the lock on %s to %s", l.conn.Name, holder.Describe())
		return
	}
	l.warnf("Warning: this run lost the lock on %s. Another run took it over, or someone removed it with rr unlock", l.conn.Name)
}

func (l *Lock) warnf(format string, args ...any) {
	debugf(format, args...)
	warnf(l.warn, format, args...)
}

// stillOurs reads the lock's info.json, returns it as it is on the host, and
// reports whether it names this run.
// What a run changes in its own info (Command, the job) doesn't matter to
// sameHolder. A missing or unparseable file is a no, and so is a run on a shared
// host that another one is taking over. The caller holds infoMu,
// so this run isn't halfway through writing the file itself. A file that names
// another run means the lock is lost.
//
// It returns an ErrSSH error when the command can't run, which says nothing
// about the lock.
func (l *Lock) stillOurs(a *asker) ([]byte, bool, error) {
	answer, err := a.ask(readHolderCommand(l.place()))
	if err != nil {
		return nil, false, commandError(err, fmt.Sprintf("Couldn't check who holds the lock on %s", l.conn.Name))
	}
	if answer.ExitCode != 0 {
		debugf("no lock info on %s: %s", l.conn.Name, strings.TrimSpace(string(answer.Stderr)))
		return nil, false, nil
	}
	current, err := ParseLockInfo(answer.Stdout)
	if err != nil {
		debugf("unreadable lock info on %s: %v", l.conn.Name, err)
		return nil, false, nil
	}
	if l.Info == nil || !sameHolder(l.Info, current) {
		l.setLost(current)
		return answer.Stdout, false, nil
	}
	return answer.Stdout, true, nil
}

// readHolderCommand prints the info.json in dir, a lock's Dir. It fails for a
// run on a shared host that's being taken over: that has lost the host, whatever
// the file says.
func readHolderCommand(dir string, shared bool) string {
	cmd := fmt.Sprintf("cat %q", filepath.Join(dir, "info.json"))
	if shared {
		cmd += fmt.Sprintf(" && [ ! -e %q ]", filepath.Join(dir, "retired"))
	}
	return cmd
}

// mtimeOf is shell that prints when file was last written, in Unix seconds, or
// 0 when it's missing or neither GNU nor BSD stat works. file goes in double
// quotes, so it can be a variable.
func mtimeOf(file string) string {
	return fmt.Sprintf(`stat -c %%Y "%[1]s" 2>/dev/null || stat -f %%m "%[1]s" 2>/dev/null || echo 0`, file)
}

// LockDir returns the lock directory path for a given config.
// This is useful for unlock commands and monitoring.
func LockDir(cfg config.LockConfig) string {
	baseDir := cfg.Dir
	if baseDir == "" {
		baseDir = "/tmp"
	}
	return filepath.Join(baseDir, "rr.lock")
}

// holderName describes the holder that an info file with this content names,
// or gives the content itself when it doesn't parse.
func holderName(content []byte) string {
	if len(content) == 0 {
		return "unknown"
	}
	info, err := ParseLockInfo(content)
	if err != nil {
		return strings.TrimSpace(string(content))
	}
	return info.String()
}

// sameHolder reports whether two lock info snapshots describe the same
// holder.
func sameHolder(a, b *LockInfo) bool {
	return a.PID == b.PID && a.Started.Equal(b.Started) &&
		a.MachineToken == b.MachineToken &&
		a.Hostname == b.Hostname && a.User == b.User
}

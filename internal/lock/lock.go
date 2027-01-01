package lock

import (
	"context"
	stderrors "errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/logger"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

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

// WithIdleOnly makes TryAcquire take the host only if nobody has it. It then
// returns ErrLocked for a host that's shared but has a free slot.
func WithIdleOnly() AcquireOption {
	return func(o *acquireOptions) {
		o.idleOnly = true
	}
}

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

// defaultLogger returns a logger for lock operations.
// Uses the environment-based logger with [lock] prefix.
var defaultLogger = logger.NewEnvLogger("[lock]")

// debugf logs debug output using the default logger.
// Used by helper functions that don't take a logger.
func debugf(format string, args ...interface{}) {
	defaultLogger.Debug(format, args...)
}

// Lock represents an acquired distributed lock on a remote host.
type Lock struct {
	Dir  string    // The lock directory path on the remote
	Info *LockInfo // Info about the lock holder (us)
	conn *host.Connection
	warn func(msg string)

	heartbeatStop chan struct{}
	heartbeatBusy bool
	heartbeatMu   sync.Mutex

	infoMu   sync.Mutex // serializes Info updates, their writes, and Release
	released bool       // set by Release, cleared when Yield takes the lock back; while set, calls leave the lock dir alone
	lost     bool       // the lock went to another run, or was removed, while we used it
}

// newLock is the lock that conn's host just gave this run as info.
func newLock(conn *host.Connection, lockDir string, info *LockInfo, options *acquireOptions) *Lock {
	return &Lock{Dir: lockDir, Info: info, conn: conn, warn: options.warnFunc}
}

// Acquire attempts to acquire a distributed lock on the remote host.
// It uses mkdir as an atomic primitive (mkdir fails if the directory exists).
// If the lock is held, it joins the queue for it (see Ticket) and retries until timeout.
// A lock is stale when its info.json hasn't been touched for longer than
// config.Stale. The holder's heartbeat touches that file every 30s, so
// staleness is measured from the last heartbeat, not from when the lock was
// taken. Stale locks are removed automatically, once the commands their run
// left on the host are stopped (see stealAbandonedLock).
//
// The lock is per-host, not per-project. Only one rr task can run on a host
// at a time, regardless of which project initiated it. This prevents resource
// contention since rr tasks typically consume significant CPU/memory.
//
// The command parameter is stored in the lock info for monitoring purposes.
//
// Options can be passed to configure behavior:
//   - WithWarnFunc(fn): Report a stolen stale or dead-holder lock
//   - WithWaitFunc(fn): Report the holder once, when the wait starts
//   - WithSlowFunc(fn): Report the first command the host is slow to answer
//   - WithContext(ctx): Stop waiting when ctx is done
//   - WithReturn(): Wait longer than timeout, for a run that had the host before
//   - WithPatience(fn): Wait on after timeout while fn returns true
func Acquire(conn *host.Connection, cfg config.LockConfig, command string, opts ...AcquireOption) (*Lock, error) {
	// Apply options
	options := &acquireOptions{
		ctx: context.Background(),
	}
	for _, opt := range opts {
		opt(options)
	}
	log := defaultLogger

	if err := host.ValidateConnectionForLock(conn); err != nil {
		return nil, err
	}

	if err := options.ctx.Err(); err != nil {
		return nil, InterruptedError(conn.Name, err)
	}
	a := &asker{conn: conn, ctx: options.ctx, slow: options.slowFunc}

	// Build lock directory path: <lock.dir>/rr.lock/ (default /tmp/rr-locks/rr.lock/)
	// Single lock per host - only one rr task can run at a time
	baseDir := cfg.Dir
	if baseDir == "" {
		baseDir = "/tmp"
	}
	lockDir := filepath.Join(baseDir, "rr.lock")

	log.Debug("attempting to acquire lock: dir=%s, timeout=%s, stale=%s", lockDir, cfg.Timeout, cfg.Stale)
	log.Debug("using connection: host=%s, address=%s", conn.Client.GetHost(), conn.Client.GetAddress())

	// Create our lock info
	info, err := NewLockInfo(command)
	if err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrLockFailed,
			"Couldn't create lock info",
			"Check your hostname and user environment variables.")
	}
	info.Dir = runDir(conn)

	// Ensure the parent directory exists (e.g., /tmp/rr-locks)
	// This is done once before the retry loop since parent creation is idempotent
	if baseDir != "/tmp" {
		if err := a.createBaseDir(baseDir, log); err != nil {
			return nil, err
		}
	}

	limit := cfg.Timeout
	if options.returns {
		limit = max(limit, resumeWaitLimit)
	}
	if err := a.waitForLock(cfg, info, options, limit, nil); err != nil {
		return nil, err
	}
	return newLock(conn, lockDir, info, options), nil
}

// waitForLock takes the host's lock for info, waiting its turn for up to limit.
// It's the wait behind both Acquire and Yield.
//
// ticket is the caller's place in line, which the caller gives up when this
// returns. With a nil ticket it joins the queue itself on the first attempt
// that fails, and leaves it before returning.
func (a *asker) waitForLock(cfg config.LockConfig, info *LockInfo, options *acquireOptions, limit time.Duration, ticket *Ticket) (err error) {
	conn := a.conn
	log := defaultLogger
	lockDir := LockDir(cfg)
	infoFile := filepath.Join(lockDir, "info.json")
	startTime := time.Now()
	iteration := 0
	waiting := false
	var waited time.Duration // how long options.patience drew the wait out, 0 for not
	var joined *Ticket       // ours to give up, unlike a ticket the caller passed
	defer func() {
		joined.leave(a)
		if err == nil {
			err = a.noAnswer
		}
	}()

	for {
		iteration++
		if err := a.ctx.Err(); err != nil {
			return InterruptedError(conn.Name, err)
		}
		// Check if we've exceeded the timeout
		elapsed := time.Since(startTime)
		if elapsed > limit && options.patience != nil && options.patience() {
			waited = elapsed.Truncate(time.Second)
		} else if elapsed > limit {
			// Try to read who holds the lock for a better error message
			holder := a.describeLockHolder(infoFile)
			if a.noAnswer != nil {
				return a.noAnswer
			}
			log.Debug("timeout after %d iterations, elapsed=%s, holder=%s", iteration, elapsed, holder)
			return errors.New(errors.ErrLock,
				fmt.Sprintf("Lock timeout after %s - another run is using %s", max(limit, waited), conn.Name),
				fmt.Sprintf("Lock holder: %s. Wait for it to finish or run 'rr unlock %s' if it's stuck.", holder, conn.Name))
		}

		if a.stealAbandonedLock(cfg, options) {
			continue
		}

		// Take the lock if it's free, unless another run is ahead in line.
		if !a.mustWait(cfg, ticket) {
			taken, err := a.takeFreeLock(cfg, info, ticket.resuming())
			if err != nil {
				return err
			}
			if taken {
				return nil
			}
		}

		// Lock is held by someone else, or another run is next in line. Wait
		// before retrying.
		log.Debug("lock on %s isn't ours to take yet, waiting %s before retry", conn.Name, retryInterval)
		if !waiting {
			waiting = true
			if ticket == nil {
				joined = a.joinQueue(cfg, newQueuedRun(info.Command, info.Dir, false), 0)
				ticket = joined
			}
			if options.waitFunc != nil {
				wait := Wait{Reason: WaitHeld, Slots: 1}
				if holder := a.awaitHolderInfo(infoFile); holder != nil {
					wait.Holders = []Holding{{Info: holder}}
				}
				options.waitFunc(wait)
			}
		}
		if a.noAnswer != nil {
			return a.noAnswer
		}
		timer := time.NewTimer(retryInterval)
		select {
		case <-a.ctx.Done():
			timer.Stop()
			return InterruptedError(conn.Name, a.ctx.Err())
		case <-timer.C:
		}
	}
}

// leftoverLimit is how long a command may go on after its run ended (stopped by
// Ctrl+C, or killed) while another run waits for the host. It's from the last
// sign of life of its run, and applies where lock.stale is longer or off: that's
// for runs that may still be there.
const leftoverLimit = 90 * time.Second

// stealAbandonedLock removes the lock when its holder is gone, and returns
// whether it did. It reports that to options.warnFunc.
//
//   - A holder that ended, a dead process on this machine or a run that was
//     stopped (LockInfo.Stopping), loses the lock as soon as none of its commands
//     runs on the host any more, and after leftoverLimit in any case.
//   - Any other holder loses it when its heartbeat stopped for longer than
//     cfg.Stale. It may only be asleep.
//
// In any case, whatever the holder still has running is stopped before the lock
// is removed (see removeLockHeldBy). If that isn't possible the lock stays.
func (a *asker) stealAbandonedLock(cfg config.LockConfig, options *acquireOptions) bool {
	conn := a.conn
	log := defaultLogger
	lockDir := LockDir(cfg)
	infoFile := filepath.Join(lockDir, "info.json")
	warn := func(format string, args ...any) {
		if options.warnFunc != nil {
			options.warnFunc(fmt.Sprintf(format, args...))
		}
	}

	// Whatever is decided below is about this holder. removeLockHeldBy leaves
	// the lock alone if someone else has it by then. A file that can't be read
	// has an age all the same, and a lock someone just took is never stale.
	holder, err := a.readRawLockInfo(infoFile)
	if err != nil && !errors.IsCode(err, errors.ErrLockFailed) {
		log.Debug("couldn't look at the lock's holder: %v", err)
		return false
	}

	stale := cfg.Stale
	info, parseErr := ParseLockInfo(holder)
	ended := parseErr == nil && info.Ended()
	if ended {
		log.Debug("the holder has ended (pid %d), attempting removal", info.PID)
		if removed, _, err := a.removeLockHeldBy(lockDir, holder, 0, checkJobs); removed {
			log.Debug("lock on %s taken from an ended run (holder: %s)", conn.Name, info.Describe())
			if !info.Stopping { // else it's a normal end, only later
				warn("Warning: removing lock on %s held by dead local process (%s)", conn.Name, info.Describe())
			}
			return true
		} else if err != nil {
			log.Debug("failed to remove the ended holder's lock: %v", err)
		}
		if stale <= 0 || stale > leftoverLimit {
			stale = leftoverLimit
		}
	}

	if !a.isLockStale(infoFile, stale) {
		return false
	}
	log.Debug("detected stale lock, attempting removal")
	removed, stopped, err := a.removeLockHeldBy(lockDir, holder, stale, stopJobs)
	if err != nil {
		log.Debug("failed to remove stale lock: %v", err)
	}
	if !removed {
		return false
	}
	log.Debug("stale lock on %s stolen (holder: %s, stopped its command: %t)", conn.Name, holderName(holder), stopped)
	switch {
	case stopped && ended:
		warn("Warning: stopped '%s' on %s, which ran on for over %s after its run ended (%s)", ShortCommand(info.Command), conn.Name, stale, info)
	case stopped:
		warn("Warning: stealing stale lock on %s and stopping its command, no sign of life for over %s (holder: %s)", conn.Name, stale, holderName(holder))
	case !ended || !info.Stopping:
		warn("Warning: stealing stale lock on %s (holder: %s)", conn.Name, holderName(holder))
	}
	return true
}

// holderInfoGrace is how long a waiter gives a new holder to write its info
// file. The holder writes it right after its mkdir, so a run that lost the
// race by a moment would otherwise report the holder as unknown.
const holderInfoGrace = 500 * time.Millisecond

// awaitHolderInfo reads the holder's info, polling for up to holderInfoGrace
// while the file isn't there yet. It returns nil when the holder still can't
// be read, or when ctx is done.
func (a *asker) awaitHolderInfo(infoFile string) *LockInfo {
	deadline := time.Now().Add(holderInfoGrace)
	for {
		if holder, err := a.readLockInfo(infoFile); err == nil {
			return holder
		}
		if a.noAnswer != nil || time.Now().After(deadline) {
			return nil
		}
		select {
		case <-a.ctx.Done():
			return nil
		case <-time.After(50 * time.Millisecond):
		}
	}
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

// TryAcquire attempts to acquire a lock without blocking.
// Unlike Acquire, it returns immediately if the lock is held by another process.
//
// Returns:
//   - (*Lock, nil) if the lock was successfully acquired
//   - (nil, ErrLocked) if the lock is held by another process
//   - (nil, other error) for SSH/permission issues
//
// The command parameter is stored in the lock info for monitoring purposes.
//
// This is useful for load-balancing across multiple hosts - if one host is locked,
// the caller can immediately try the next host instead of waiting.
//
// A free lock that other runs are queued for also returns ErrLocked. A caller
// that keeps retrying joins that queue with JoinQueue and WithTicket.
func TryAcquire(conn *host.Connection, cfg config.LockConfig, command string, opts ...AcquireOption) (*Lock, error) {
	// Apply options
	options := &acquireOptions{
		ctx: context.Background(),
	}
	for _, opt := range opts {
		opt(options)
	}
	log := defaultLogger

	if err := host.ValidateConnectionForLock(conn); err != nil {
		return nil, err
	}

	if err := options.ctx.Err(); err != nil {
		return nil, InterruptedError(conn.Name, err)
	}
	a := &asker{conn: conn, ctx: options.ctx, slow: options.slowFunc}

	// Build lock directory path: <lock.dir>/rr.lock/ (default /tmp/rr-locks/rr.lock/)
	// Single lock per host - only one rr task can run at a time
	baseDir := cfg.Dir
	if baseDir == "" {
		baseDir = "/tmp"
	}
	lockDir := filepath.Join(baseDir, "rr.lock")

	log.Debug("TryAcquire: attempting lock: dir=%s", lockDir)

	// Create our lock info
	info, err := NewLockInfo(command)
	if err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrLockFailed,
			"Couldn't create lock info",
			"Check your hostname and user environment variables.")
	}
	info.Dir = runDir(conn)

	// Ensure the parent directory exists (e.g., /tmp/rr-locks)
	if baseDir != "/tmp" {
		if err := a.createBaseDir(baseDir, log); err != nil {
			return nil, err
		}
	}

	a.stealAbandonedLock(cfg, options)
	if a.mustWait(cfg, options.ticket) {
		log.Debug("TryAcquire: another run is next in line")
		return nil, ErrLocked
	}

	taken, err := a.takeFreeLock(cfg, info, options.ticket.resuming())
	if err != nil {
		return nil, err
	}
	if !taken {
		log.Debug("TryAcquire: lock is held by another process")
		return nil, ErrLocked
	}
	return newLock(conn, lockDir, info, options), nil
}

// IsLocked checks if a lock is currently held without trying to acquire it.
// Returns true if the lock exists (and is not stale), false otherwise.
func IsLocked(conn *host.Connection, cfg config.LockConfig) bool {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return false
	}

	// Build lock directory path
	baseDir := cfg.Dir
	if baseDir == "" {
		baseDir = "/tmp"
	}
	lockDir := filepath.Join(baseDir, "rr.lock")
	infoFile := filepath.Join(lockDir, "info.json")

	// Check if lock directory exists
	testCmd := fmt.Sprintf("test -d %q", lockDir)
	a := background(conn)
	answer, err := a.ask(testCmd)
	if err != nil || answer.ExitCode != 0 {
		return false // Directory doesn't exist or error checking
	}

	// Check if it's stale
	if a.isLockStale(infoFile, cfg.Stale) {
		return false // Stale locks don't count
	}

	return true
}

// IsHeld is IsLocked, except that the lock of a run that has ended counts as
// free once none of its commands runs any more: Acquire would take it at once
// (see stealAbandonedLock), so it isn't holding anything up. It only reads.
func IsHeld(conn *host.Connection, cfg config.LockConfig) bool {
	if !IsLocked(conn, cfg) {
		return false
	}
	info := GetLockInfo(conn, cfg)
	if info == nil || !info.Ended() {
		return true
	}
	answer, err := background(conn).ask(sshutil.CheckJobs(fmt.Sprintf("%q", LockDir(cfg))))
	return err != nil || answer.ExitCode == sshutil.JobsRunning
}

// Find looks for a lock on conn's host, stale or not, and describes its holder.
// It's for 'rr unlock': a stale lock can be in the way too, when what its run
// left on the host can't be stopped. It returns an ErrSSH error when it can't
// look.
func Find(conn *host.Connection, cfg config.LockConfig) (holder string, found bool, err error) {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return "", false, err
	}
	lockDir := LockDir(cfg)
	a := background(conn)
	answer, err := a.ask(fmt.Sprintf("test -d %q", lockDir))
	if err != nil {
		return "", false, lockCommandError(err)
	}
	if answer.ExitCode != 0 {
		return "", false, nil
	}
	holder = a.describeLockHolder(filepath.Join(lockDir, "info.json"))
	if a.noAnswer != nil {
		return "", false, a.noAnswer
	}
	return holder, true, nil
}

// GetLockHolder returns information about the current lock holder, if any.
// Returns empty string if no lock is held.
func GetLockHolder(conn *host.Connection, cfg config.LockConfig) string {
	if !IsLocked(conn, cfg) {
		return ""
	}

	baseDir := cfg.Dir
	if baseDir == "" {
		baseDir = "/tmp"
	}
	lockDir := filepath.Join(baseDir, "rr.lock")
	infoFile := filepath.Join(lockDir, "info.json")

	return background(conn).readLockHolder(infoFile)
}

// GetLockInfo returns structured information about the current lock holder.
// Returns nil if no lock is held or the info file is unreadable.
func GetLockInfo(conn *host.Connection, cfg config.LockConfig) *LockInfo {
	if !IsLocked(conn, cfg) {
		return nil
	}

	baseDir := cfg.Dir
	if baseDir == "" {
		baseDir = "/tmp"
	}
	infoFile := filepath.Join(baseDir, "rr.lock", "info.json")

	info, err := background(conn).readLockInfo(infoFile)
	if err != nil {
		return nil
	}
	return info
}

// Slot returns the slot this run has on the host, from 0, and how many slots
// the host has meanwhile. A run that has the host to itself, or no lock, has
// slot 0 of 1.
func (l *Lock) Slot() (index, count int) { return 0, 1 }

// Shared reports whether other runs may use the host at the same time.
func (l *Lock) Shared() bool { return false }

// AddSlot takes another slot of a shared host for this run. ok is false when
// none is free, runs in line want them, or the host isn't shared. The slot is
// this run's until DropSlot or Release.
func (l *Lock) AddSlot(ctx context.Context) (slot int, ok bool, err error) { return 0, false, nil }

// DropSlot gives back one of several slots. The last one goes with Release.
func (l *Lock) DropSlot(ctx context.Context, slot int) error { return nil }

// Demand asks what the runs in line for the host need from this one.
func (l *Lock) Demand(ctx context.Context) (Demand, error) { return DemandNone, nil }

// GuardRemoval makes script, which moves the directory target out of the way,
// safe on a shared host. The result runs script only if no other run works in
// target, inside it or around it, and no run can begin to while script runs. If
// one does, or that can't be told in time, it exits with inUse. script and the
// result are for sh. target is an absolute path in shell syntax, quoted, so it
// can use script's parameters. It's script itself when the host isn't shared.
func (l *Lock) GuardRemoval(target, script string, inUse int) string { return script }

// Release removes the lock, allowing others to acquire it.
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
// long enough (see stealAbandonedLock).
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
		held, _, err = a.removeLockHeldBy(l.Dir, current, 0, ignoreJobs)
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
	if !l.lost && !l.released && l.conn.Alive() {
		if _, held, err := l.stillOurs(background(l.conn)); err == nil && !held {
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
	msg := fmt.Sprintf(format, args...)
	debugf("%s", msg)
	if l.warn != nil {
		l.warn(msg)
	}
}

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

// stillOurs reads the lock's info.json, returns it as it is on the host, and
// reports whether it names this run.
// What a run changes in its own info (Command, the job) doesn't matter to
// sameHolder. A missing or unparseable file is a no. The caller holds infoMu,
// so this run isn't halfway through writing the file itself. A file that names
// another run means the lock is lost.
//
// It returns an ErrSSH error when the command can't run, which says nothing
// about the lock.
func (l *Lock) stillOurs(a *asker) ([]byte, bool, error) {
	infoFile := filepath.Join(l.Dir, "info.json")
	answer, err := a.ask(fmt.Sprintf("cat %q", infoFile))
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

// mtimeOf is shell that prints when file was last written, in Unix seconds, or
// 0 when it's missing or neither GNU nor BSD stat works. file goes in double
// quotes, so it can be a variable.
func mtimeOf(file string) string {
	return fmt.Sprintf(`stat -c %%Y "%[1]s" 2>/dev/null || stat -f %%m "%[1]s" 2>/dev/null || echo 0`, file)
}

// UpdateCommand updates the command field in the lock info file.
// This is useful for parallel execution where multiple tasks run under one lock.
func (l *Lock) UpdateCommand(command string) error {
	if l == nil || l.conn == nil || l.conn.Client == nil || l.Info == nil {
		return nil
	}
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	if l.released {
		return nil // the dir may belong to another run now
	}

	// Update the in-memory info
	l.Info.Command = command
	return l.writeInfo(background(l.conn))
}

// SetJobPGID records the process group of a job running under this lock, and
// the current time as the job's start, so the lock stays held while that job
// runs even if this rr process is killed (see LockInfo.IsDeadLocalHolder).
// Jobs recorded earlier stay on record for as long as they run: the commands of
// a depends group run side by side.
// A local host calls it once the job has started. JobStarted must not be
// earlier than the job's real start: jobGroupAlive takes a leader that
// started more than jobStartTolerance after JobStarted for a reused pid.
// Recording it late only errs toward keeping the lock.
func (l *Lock) SetJobPGID(pgid int) error {
	if l == nil || l.conn == nil || l.conn.Client == nil || l.Info == nil {
		return nil
	}
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	if l.released {
		return nil // the dir may belong to another run now
	}

	job := LocalJob{PGID: pgid, Started: time.Now()}
	jobs := slices.DeleteFunc(slices.Clone(l.Info.Jobs), func(j LocalJob) bool { return !processGroupAlive(j.PGID) })
	jobs = append(jobs, job)
	l.Info.Jobs = jobs
	l.Info.JobPGID, l.Info.JobStarted = job.PGID, job.Started
	return l.writeInfo(background(l.conn))
}

// writeInfo rewrites the lock's info file from l.Info. The caller holds
// infoMu.
//
// It returns an ErrLock error, and writes nothing, when the lock isn't this
// run's any more: with our name on it, our release would remove another run's
// lock. When the host can't write the file (ErrLockFailed), the old one stays:
// without a readable file Release wouldn't know the lock as ours.
func (l *Lock) writeInfo(a *asker) error {
	current, held, err := l.stillOurs(a)
	if err != nil {
		return err
	}
	if !held {
		return notHolderError(l.conn.Name)
	}
	infoFile := filepath.Join(l.Dir, "info.json")
	infoJSON, err := l.Info.Marshal()
	if err != nil {
		return err
	}

	// The host can run this after rr gave up on it, when another run may have
	// the lock. So it looks once more for itself.
	writeCmd := fmt.Sprintf(`f=%q; [ "$(cat "$f")" = %s ] || exit %d; printf '%%s\n' %s > "$f.new" && mv -f "$f.new" "$f" || { rm -f "$f.new"; exit %d; }`,
		infoFile, util.ShellQuote(strings.TrimRight(string(current), "\n")), exitLockHeld, util.ShellQuote(string(infoJSON)), exitLockFailed)
	answer, err := a.ask(writeCmd)
	if err != nil {
		return lockCommandError(err)
	}
	if answer.ExitCode == exitLockHeld {
		return notHolderError(l.conn.Name)
	}
	if answer.ExitCode != 0 {
		debugf("couldn't update %s on %s: %s", infoFile, l.conn.Name, strings.TrimSpace(string(answer.Stderr)))
		return lockFailedError(l.conn.Name, "update the lock info file", infoFile, answer.ExitCode, answer.Stderr)
	}
	return nil
}

// ForceRelease forcibly removes a lock directory, regardless of who holds it.
// Use with caution - this should only be used for stuck or abandoned locks.
func ForceRelease(conn *host.Connection, lockDir string) error {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return err
	}

	return background(conn).forceRemove(lockDir)
}

// Holder returns information about who holds the lock (if readable).
func Holder(conn *host.Connection, lockDir string) string {
	if !host.HasClient(conn) {
		return "unknown (no connection)"
	}
	infoFile := filepath.Join(lockDir, "info.json")
	return background(conn).readLockHolder(infoFile)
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

// isLockStale checks if the lock's info file is older than the stale threshold.
//
// Stale detection prevents orphaned locks from permanently blocking the remote.
// If a process crashes or loses network before releasing, the lock would persist
// forever without this mechanism.
//
// Primary check: file mtime via stat. With heartbeat enabled, the holder
// touches info.json every 30s, so mtime reflects when the holder was last
// alive. The host works out both times, since this machine's clock can differ
// from its by more than the threshold. Falls back to the Started timestamp in
// info.json for backwards compatibility with locks created before heartbeat
// support.
//
// We err on the side of "not stale" when we can't read the file - better to
// wait for a lock that might be legitimate than to break into an active one.
//
// A holder on this machine whose recorded job is still running is
// never stale, whatever the mtime: its rr may be dead, but its job isn't.
func (a *asker) isLockStale(infoFile string, staleThreshold time.Duration) bool {
	if staleThreshold <= 0 {
		return false
	}

	// Try mtime-based check first (works with heartbeat)
	statCmd := fmt.Sprintf("f=%q; m=$(%s); echo \"$m $(date +%%s)\"", infoFile, mtimeOf("$f"))
	answer, err := a.ask(statCmd)
	debugf("isLockStale: stat cmd exitCode=%d, err=%v, stdout=%q", answer.ExitCode, err, string(answer.Stdout))

	if err == nil && answer.ExitCode == 0 {
		var mtime, now int64
		if _, scanErr := fmt.Sscan(string(answer.Stdout), &mtime, &now); scanErr == nil && mtime > 0 {
			age := time.Duration(now-mtime) * time.Second
			isStale := age > staleThreshold
			debugf("isLockStale: mtime-based age=%s, threshold=%s, isStale=%v", age, staleThreshold, isStale)
			return isStale && !a.holderHasLiveLocalJob(infoFile)
		}
	}

	// Fallback: parse info.json and check Started timestamp
	catCmd := fmt.Sprintf("cat %q", infoFile)
	answer, err = a.ask(catCmd)
	debugf("isLockStale: fallback cat cmd=%q, exitCode=%d, err=%v", catCmd, answer.ExitCode, err)
	if err != nil || answer.ExitCode != 0 {
		debugf("isLockStale: cannot read info file, assuming not stale")
		return false
	}

	info, err := ParseLockInfo(answer.Stdout)
	if err != nil {
		debugf("isLockStale: failed to parse lock info: %v", err)
		return false
	}

	isStale := info.Age() > staleThreshold && !info.HasLiveLocalJob()
	debugf("isLockStale: fallback age=%s, threshold=%s, isStale=%v", info.Age(), staleThreshold, isStale)
	return isStale
}

// holderHasLiveLocalJob reports whether the lock's holder recorded a job on
// this machine that is still running (see LockInfo.HasLiveLocalJob). It's
// only asked once a lock looks stale, so a fresh lock costs no extra read.
func (a *asker) holderHasLiveLocalJob(infoFile string) bool {
	info, err := a.readLockInfo(infoFile)
	if err != nil || !info.HasLiveLocalJob() {
		return false
	}
	debugf("isLockStale: a job of the holder is still running on this machine, not stale")
	return true
}

// createBaseDir makes lock.dir, which holds the lock directory, if it isn't
// there yet.
func (a *asker) createBaseDir(baseDir string, log logger.Logger) error {
	log.Debug("ensuring parent directory exists: %s", baseDir)
	answer, err := a.ask(fmt.Sprintf("mkdir -p %q", baseDir))
	if err != nil {
		return lockCommandError(err)
	}
	if answer.ExitCode != 0 {
		return lockFailedError(a.conn.Name, "create the lock directory", baseDir, answer.ExitCode, answer.Stderr)
	}
	return nil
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

// readRawLockInfo reads the lock info file as it is.
func (a *asker) readRawLockInfo(infoFile string) ([]byte, error) {
	answer, err := a.ask(fmt.Sprintf("cat %q 2>/dev/null", infoFile))
	if err != nil {
		return nil, err
	}
	if answer.ExitCode != 0 {
		return nil, errors.New(errors.ErrLockFailed, "lock info file not readable", "")
	}
	return answer.Stdout, nil
}

// readLockInfo reads and parses the lock info file.
func (a *asker) readLockInfo(infoFile string) (*LockInfo, error) {
	content, err := a.readRawLockInfo(infoFile)
	if err != nil {
		return nil, err
	}
	return ParseLockInfo(content)
}

// describeLockHolder returns a rich holder description (command, age,
// same-machine) when the info file parses, falling back to the basic
// user@host string otherwise.
func (a *asker) describeLockHolder(infoFile string) string {
	if info, err := a.readLockInfo(infoFile); err == nil {
		return info.Describe()
	}
	return a.readLockHolder(infoFile)
}

// readLockHolder reads the lock info file and returns a description of the holder.
func (a *asker) readLockHolder(infoFile string) string {
	content, err := a.readRawLockInfo(infoFile)
	if err != nil {
		return "unknown"
	}
	return holderName(content)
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

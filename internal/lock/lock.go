package lock

// The lock on a host: how a run takes it, keeps it, and gives it up.

import (
	"context"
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

// WithIdleOnly makes TryAcquire take the host only if nobody has it. A host
// that's shared counts as held then, even with a free slot.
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
	return newLock(conn, cfg, b, got), nil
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
	return newLock(conn, cfg, b, got), nil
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
	if baseDir := filepath.Dir(LockDir(cfg)); baseDir != "/tmp" {
		if err := a.createBaseDir(baseDir); err != nil {
			return nil, nil, err
		}
	}
	return a, newBid(conn, info, options), nil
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
func (a *asker) createBaseDir(baseDir string) error {
	answer, err := a.ask(fmt.Sprintf("mkdir -p %q", baseDir))
	if err != nil {
		return lockCommandError(err)
	}
	if answer.ExitCode != 0 {
		return lockFailedError(a.conn.Name, "create the lock directory", baseDir, answer.ExitCode, answer.Stderr)
	}
	return nil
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

package lock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"math"
	"path/filepath"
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
	waitFunc func(holder *LockInfo)
	ctx      context.Context
	ticket   *Ticket
	returns  bool
}

// WithWarnFunc sets a callback for user-visible warnings during lock acquisition
// (e.g. stale lock stolen). It's the only way those warnings surface: the lock
// package doesn't print, so the caller decides how to show them (a phase event
// in structured mode, a warning line in pretty mode).
func WithWarnFunc(fn func(msg string)) AcquireOption {
	return func(o *acquireOptions) {
		o.warnFunc = fn
	}
}

// WithWaitFunc sets a callback Acquire calls once, the first time it finds
// the lock held and starts waiting, so the caller can say who it's waiting
// on. holder is nil when the holder's info file can't be read.
func WithWaitFunc(fn func(holder *LockInfo)) AcquireOption {
	return func(o *acquireOptions) {
		o.waitFunc = fn
	}
}

// WithContext makes Acquire stop waiting when ctx is done, and TryAcquire stop
// retrying a lock directory it can't create. They then return an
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

	heartbeatStop chan struct{}
	heartbeatDone chan struct{}
	heartbeatMu   sync.Mutex

	infoMu   sync.Mutex // serializes Info updates, their writes, and Release
	released bool       // set by Release, cleared when Yield takes the lock back; while set, calls leave the lock dir alone
}

// Acquire attempts to acquire a distributed lock on the remote host.
// It uses mkdir as an atomic primitive (mkdir fails if the directory exists).
// If the lock is held, it joins the queue for it (see Ticket) and retries until timeout.
// A lock is stale when its info.json hasn't been touched for longer than
// config.Stale. The holder's heartbeat touches that file every 30s, so
// staleness is measured from the last heartbeat, not from when the lock was
// taken. Stale locks are removed automatically.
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
//   - WithContext(ctx): Stop waiting when ctx is done
//   - WithReturn(): Wait longer than timeout, for a run that had the host before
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
		if err := createBaseDir(conn, baseDir, log); err != nil {
			return nil, err
		}
	}

	limit := cfg.Timeout
	if options.returns {
		limit = max(limit, resumeWaitLimit)
	}
	if err := waitForLock(conn, cfg, info, options, limit, nil); err != nil {
		return nil, err
	}
	return &Lock{
		Dir:  lockDir,
		Info: info,
		conn: conn,
	}, nil
}

// waitForLock takes conn's lock for info, waiting its turn for up to limit.
// It's the wait behind both Acquire and Yield.
//
// ticket is the caller's place in line, which the caller gives up when this
// returns. With a nil ticket it joins the queue itself on the first attempt
// that fails, and leaves it before returning.
func waitForLock(conn *host.Connection, cfg config.LockConfig, info *LockInfo, options *acquireOptions, limit time.Duration, ticket *Ticket) error {
	log := defaultLogger
	lockDir := LockDir(cfg)
	infoFile := filepath.Join(lockDir, "info.json")
	startTime := time.Now()
	iteration := 0
	waiting := false
	var joined *Ticket // ours to give up, unlike a ticket the caller passed
	defer func() { joined.Leave() }()

	for {
		iteration++
		if err := options.ctx.Err(); err != nil {
			return InterruptedError(conn.Name, err)
		}
		// Check if we've exceeded the timeout
		elapsed := time.Since(startTime)
		if elapsed > limit {
			// Try to read who holds the lock for a better error message
			holder := describeLockHolder(conn.Client, infoFile)
			log.Debug("timeout after %d iterations, elapsed=%s, holder=%s", iteration, elapsed, holder)
			return errors.New(errors.ErrLock,
				fmt.Sprintf("Lock timeout after %s - another run is using %s", limit, conn.Name),
				fmt.Sprintf("Lock holder: %s. Wait for it to finish or run 'rr unlock %s' if it's stuck.", holder, conn.Name))
		}

		if stealAbandonedLock(conn, cfg, options) {
			continue
		}

		// Take the lock if it's free, unless another run is ahead in line.
		if !mustWait(conn, cfg, ticket) {
			taken, err := takeFreeLock(options.ctx, conn, cfg, info, ticket.resuming(), log)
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
				joined = JoinQueue(conn, cfg, info.Command)
				ticket = joined
			}
			if options.waitFunc != nil {
				options.waitFunc(awaitHolderInfo(options.ctx, conn, infoFile))
			}
		}
		timer := time.NewTimer(retryInterval)
		select {
		case <-options.ctx.Done():
			timer.Stop()
			return InterruptedError(conn.Name, options.ctx.Err())
		case <-timer.C:
		}
	}
}

// stealAbandonedLock removes the lock when its holder is gone: a dead
// process on this machine, or one that stopped its heartbeat for longer than
// cfg.Stale. It reports the steal to options.warnFunc, and returns whether
// the lock was removed.
func stealAbandonedLock(conn *host.Connection, cfg config.LockConfig, options *acquireOptions) bool {
	log := defaultLogger
	lockDir := LockDir(cfg)
	infoFile := filepath.Join(lockDir, "info.json")
	warn := func(msg string) {
		if options.warnFunc != nil {
			options.warnFunc(msg)
		}
	}

	// Whatever is decided below is about this holder. removeLockHeldBy leaves
	// the lock alone if someone else has it by then.
	holder, err := readRawLockInfo(conn.Client, infoFile)
	if err != nil {
		return false
	}

	// Fast path: lock held by a process on this machine that is no
	// longer running (killed rr run) - steal immediately instead of
	// waiting out the stale threshold.
	if info, parseErr := ParseLockInfo(holder); parseErr == nil && info.IsDeadLocalHolder() {
		log.Debug("detected dead local holder (pid %d), attempting removal", info.PID)
		if removed, err := removeLockHeldBy(conn, lockDir, holder, 0); removed {
			log.Debug("lock on %s stolen from dead local process (holder: %s)", conn.Name, info.Describe())
			warn(fmt.Sprintf("Warning: removing lock on %s held by dead local process (%s)", conn.Name, info.Describe()))
			return true
		} else if err != nil {
			log.Debug("failed to remove the dead holder's lock: %v", err)
		}
	}

	if !isLockStale(conn.Client, infoFile, cfg.Stale) {
		return false
	}
	log.Debug("detected stale lock, attempting removal")
	removed, err := removeLockHeldBy(conn, lockDir, holder, cfg.Stale)
	if err != nil {
		log.Debug("failed to remove stale lock: %v", err)
	}
	if !removed {
		return false
	}
	log.Debug("stale lock on %s stolen (holder: %s)", conn.Name, holderName(holder))
	warn(fmt.Sprintf("Warning: stealing stale lock on %s (holder: %s)", conn.Name, holderName(holder)))
	return true
}

// takeFreeLock takes the lock for info if nobody holds it, and reports
// whether this run now does. mkdir picks the holder: it fails if the
// directory exists. info.Started becomes the moment the lock was taken.
//
// resuming is set for a run taking the host back after a Yield. Any other
// run also gives the lock straight back when a run of its directory is
// waiting to resume (see resumeGuard).
func takeFreeLock(ctx context.Context, conn *host.Connection, cfg config.LockConfig, info *LockInfo, resuming bool, log logger.Logger) (bool, error) {
	lockDir := LockDir(cfg)
	infoFile := filepath.Join(lockDir, "info.json")

	gotDir, err := createLockDir(ctx, conn, lockDir, log)
	if err != nil || !gotDir {
		return false, err
	}

	info.Started = time.Now()
	infoJSON, err := info.Marshal()
	if err != nil {
		// Clean up the lock dir if we can't write info
		forceRemove(conn.Client, lockDir)
		return false, errors.WrapWithCode(err, errors.ErrLockFailed,
			"Couldn't serialize lock info",
			"This is unexpected - please report this bug!")
	}

	guard := ""
	if !resuming {
		guard = resumeGuard(cfg, lockDir, info.Dir)
	}
	claimed, claimErr := claimLock(conn, infoFile, infoJSON, guard)
	if claimErr != nil {
		if err := removeOwnLock(conn, lockDir, infoFile, infoJSON); err != nil {
			log.Debug("couldn't clean up %s after a failed claim: %v", lockDir, err)
		}
		return false, claimErr
	}
	if !claimed {
		// Another run's info file is already there: its mkdir won, and
		// ours wrongly reported success. Or a run of this directory is
		// resuming. Either way it's a wait like any other.
		log.Debug("mkdir succeeded but %s belongs to another run", lockDir)
		return false, nil
	}
	log.Debug("lock acquired successfully: %s", lockDir)
	return true, nil
}

// holderInfoGrace is how long a waiter gives a new holder to write its info
// file. The holder writes it right after its mkdir, so a run that lost the
// race by a moment would otherwise report the holder as unknown.
const holderInfoGrace = 500 * time.Millisecond

// awaitHolderInfo reads the holder's info, polling for up to holderInfoGrace
// while the file isn't there yet. It returns nil when the holder still can't
// be read, or when ctx is done.
func awaitHolderInfo(ctx context.Context, conn *host.Connection, infoFile string) *LockInfo {
	deadline := time.Now().Add(holderInfoGrace)
	for {
		if holder, err := readLockInfo(conn.Client, infoFile); err == nil {
			return holder
		}
		if time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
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
		if err := createBaseDir(conn, baseDir, log); err != nil {
			return nil, err
		}
	}

	stealAbandonedLock(conn, cfg, options)
	if mustWait(conn, cfg, options.ticket) {
		log.Debug("TryAcquire: another run is next in line")
		return nil, ErrLocked
	}

	taken, err := takeFreeLock(options.ctx, conn, cfg, info, options.ticket.resuming(), log)
	if err != nil {
		return nil, err
	}
	if !taken {
		log.Debug("TryAcquire: lock is held by another process")
		return nil, ErrLocked
	}
	return &Lock{
		Dir:  lockDir,
		Info: info,
		conn: conn,
	}, nil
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
	_, _, exitCode, err := conn.Client.Exec(testCmd)
	if err != nil || exitCode != 0 {
		return false // Directory doesn't exist or error checking
	}

	// Check if it's stale
	if isLockStale(conn.Client, infoFile, cfg.Stale) {
		return false // Stale locks don't count
	}

	return true
}

// IsHeld is IsLocked, except that a lock held by a process on this machine
// that is no longer running counts as free: Acquire would steal it at once
// (see stealAbandonedLock), so it isn't holding anything up. It only reads.
func IsHeld(conn *host.Connection, cfg config.LockConfig) bool {
	if !IsLocked(conn, cfg) {
		return false
	}
	info := GetLockInfo(conn, cfg)
	return info == nil || !info.IsDeadLocalHolder()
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

	return readLockHolder(conn.Client, infoFile)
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

	info, err := readLockInfo(conn.Client, infoFile)
	if err != nil {
		return nil
	}
	return info
}

// heartbeatInterval is how often a holder touches its info.json. A var so
// tests can shorten it.
var heartbeatInterval = 30 * time.Second

// SetHeartbeatIntervalForTesting sets how often a holder touches its
// info.json and returns a func that restores the old value. Don't call it
// outside tests, or while a heartbeat is starting.
func SetHeartbeatIntervalForTesting(d time.Duration) func() {
	old := heartbeatInterval
	heartbeatInterval = d
	return func() { heartbeatInterval = old }
}

// StartHeartbeat spawns a goroutine that touches the info.json file every 30
// seconds to prove the lock holder is still alive. Stale detection uses the
// file's mtime, so regular touches keep the lock from being stolen.
// Idempotent: no-op if already running.
func (l *Lock) StartHeartbeat() {
	if l == nil || l.conn == nil || l.conn.Client == nil {
		return
	}

	l.heartbeatMu.Lock()
	defer l.heartbeatMu.Unlock()

	if l.heartbeatStop != nil {
		return
	}

	l.heartbeatStop = make(chan struct{})
	l.heartbeatDone = make(chan struct{})
	stopCh := l.heartbeatStop
	doneCh := l.heartbeatDone
	interval := heartbeatInterval
	infoFile := filepath.Join(l.Dir, "info.json")

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		consecutiveFailures := 0
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				// -c: never create the file. It's only missing when the lock
				// isn't ours any more, and an empty one would keep the next
				// holder from claiming its new lock dir.
				touchCmd := fmt.Sprintf("touch -c %q", infoFile)
				_, _, _, err := l.conn.Client.Exec(touchCmd)
				if err != nil {
					consecutiveFailures++
					debugf("heartbeat touch failed (%d consecutive): %v", consecutiveFailures, err)
					if consecutiveFailures >= 3 {
						debugf("heartbeat stopping after %d consecutive failures", consecutiveFailures)
						return
					}
				} else {
					consecutiveFailures = 0
				}
			}
		}
	}()
}

// StopHeartbeat stops the heartbeat goroutine. Idempotent and safe for
// concurrent calls.
func (l *Lock) StopHeartbeat() {
	if l == nil {
		return
	}

	l.heartbeatMu.Lock()
	if l.heartbeatStop == nil {
		l.heartbeatMu.Unlock()
		return
	}
	stop := l.heartbeatStop
	done := l.heartbeatDone
	l.heartbeatStop = nil
	l.heartbeatMu.Unlock()

	close(stop)
	<-done
}

// Release removes the lock, allowing others to acquire it.
//
// If the lock isn't this run's any more, it's left alone and Release returns
// nil: another run stole it as stale (this machine slept), or someone ran
// 'rr unlock'. That goes for a lock dir without a readable info.json too. It
// may be another run that's between its mkdir and its claim, while this run
// never leaves its own that way. An unreadable file goes stale by itself.
//
// It returns an ErrSSH error when a command can't run on the host, and an
// ErrLockFailed error when the lock can't be removed. A later call then tries
// again.
func (l *Lock) Release() error {
	if l == nil || l.conn == nil || l.conn.Client == nil {
		return nil // Nothing to release
	}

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
	current, held, err := l.stillOurs()
	if err != nil {
		return err
	}
	if held {
		// It can still change hands before the removal gets there.
		held, err = removeLockHeldBy(l.conn, l.Dir, current, 0)
		if err != nil {
			return err
		}
	}
	if !held {
		debugf("the lock on %s isn't this run's any more, leaving it alone", l.conn.Name)
	}
	l.released = true
	return nil
}

// stillOurs reads the lock's info.json, returns it as it is on the host, and
// reports whether it names this run.
// What a run changes in its own info (Command, the job) doesn't matter to
// sameHolder. A missing or unparseable file is a no. The caller holds infoMu,
// so this run isn't halfway through writing the file itself.
//
// It returns an ErrSSH error when the command can't run, which says nothing
// about the lock.
func (l *Lock) stillOurs() ([]byte, bool, error) {
	infoFile := filepath.Join(l.Dir, "info.json")
	stdout, stderr, exitCode, err := l.conn.Client.Exec(fmt.Sprintf("cat %q", infoFile))
	if err != nil {
		return nil, false, errors.WrapWithCode(err, errors.ErrSSH,
			fmt.Sprintf("Couldn't check who holds the lock on %s", l.conn.Name),
			"Check your SSH connection.")
	}
	if exitCode != 0 {
		debugf("no lock info on %s: %s", l.conn.Name, strings.TrimSpace(string(stderr)))
		return nil, false, nil
	}
	current, err := ParseLockInfo(stdout)
	if err != nil {
		debugf("unreadable lock info on %s: %v", l.conn.Name, err)
		return nil, false, nil
	}
	return stdout, l.Info != nil && sameHolder(l.Info, current), nil
}

// A removal that's cut short on the host leaves its guard file behind. One
// takes well under a second, so a guard this old belongs to nobody.
const removalGuardTTL = time.Minute

// removeLockHeldBy removes the lock if holder, the content of its info.json,
// is still what the file says, and reports whether it did. With staleAfter
// set, the last heartbeat also has to be older than that. Otherwise the lock
// changed hands or its holder came back, and it's left alone.
//
// The check and the removal are one command on the host, but two of those can
// overlap, and the slower one could then delete a lock taken in between. So
// only the run that creates the guard file inside this lock dir may remove it.
// The rename takes the dir away in one step, guard and all, so nobody can
// create a guard in a dir that's half gone.
//
// It returns an ErrSSH error when the command can't run, and an ErrLockFailed
// error when the host can't remove the lock, which is then left as it was.
func removeLockHeldBy(conn *host.Connection, lockDir string, holder []byte, staleAfter time.Duration) (bool, error) {
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix) // never fails (see crypto/rand)
	cmd := fmt.Sprintf(`d=%[1]q; holder=%[2]s; f="$d/info.json"; guard="$d/removing"; gone="$d.removed-%[3]s"
[ -d "$d" ] || exit %[6]d
[ -w "$d" ] || { echo "$d is not writable" >&2; exit %[7]d; }
now=$(date +%%s)
since() { m=$(%[8]s); echo $((now - m)); }
if [ -e "$guard" ] && [ "$(since "$guard")" -gt %[5]d ]; then rm -f "$guard"; fi
tries=0
until ( set -C; true > "$guard" ) 2>/dev/null; do
  [ -d "$d" ] || exit %[6]d
  tries=$((tries + 1))
  if [ "$tries" -gt 3 ]; then
    [ -e "$guard" ] && exit %[6]d
    echo "cannot create $guard" >&2; exit %[7]d
  fi
  sleep 1
done
if [ ! -f "$f" ] || [ "$(cat "$f")" != "$holder" ] || [ "$(since "$f")" -le %[4]d ]; then rm -f "$guard"; exit %[6]d; fi
mv "$d" "$gone" || { rm -f "$guard"; exit %[7]d; }
rm -rf "$gone" || true`,
		lockDir, util.ShellQuote(strings.TrimRight(string(holder), "\n")), hex.EncodeToString(suffix),
		staleSeconds(staleAfter), int(removalGuardTTL.Seconds()), exitLockHeld, exitLockFailed, mtimeOf("$1"))
	_, stderr, exitCode, err := conn.Client.Exec(cmd)
	debugf("removing the lock at %s: exitCode=%d, stderr=%q, err=%v", lockDir, exitCode, string(stderr), err)
	if err != nil {
		return false, errors.WrapWithCode(err, errors.ErrSSH,
			fmt.Sprintf("Couldn't remove lock directory at %s", lockDir),
			"Check your SSH connection.")
	}
	switch exitCode {
	case 0:
		return true, nil
	case exitLockHeld:
		return false, nil
	}
	return false, errors.New(errors.ErrLockFailed,
		fmt.Sprintf("Couldn't remove lock directory at %s", lockDir),
		fmt.Sprintf("Remote error: %s", strings.TrimSpace(string(stderr))))
}

// staleSeconds is the age in seconds removeLockHeldBy needs a lock to be over.
// Without a threshold that's any age, even a negative one: a host clock that
// was set back must not keep a run from releasing its lock.
func staleSeconds(staleAfter time.Duration) int64 {
	if staleAfter <= 0 {
		return math.MinInt32
	}
	return int64(staleAfter.Seconds())
}

// mtimeOf is shell that prints when file was last written, in Unix seconds, or
// 0 when it's missing or neither GNU nor BSD stat works. file goes in double
// quotes, so it can be a variable.
func mtimeOf(file string) string {
	return fmt.Sprintf(`stat -c %%Y "%[1]s" 2>/dev/null || stat -f %%m "%[1]s" 2>/dev/null || echo 0`, file)
}

// removeOwnLock removes a lock dir this run just made but couldn't claim, so
// info.json may not say whose it is. A removal that fails can still have
// deleted info.json, and a lock that doesn't say whose it is never
// goes stale. So it puts infoJSON back, unless there's an info.json already.
func removeOwnLock(conn *host.Connection, lockDir, infoFile string, infoJSON []byte) error {
	removeErr := forceRemove(conn.Client, lockDir)
	if removeErr == nil {
		return nil
	}
	if _, err := claimLock(conn, infoFile, infoJSON, ""); err != nil {
		debugf("couldn't restore %s after a failed removal: %v", infoFile, err)
	}
	return removeErr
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
	return l.writeInfo()
}

// SetJobPGID records the process group of the job running under this lock,
// and the current time as the job's start, so the lock stays held while that
// job runs even if this rr process is killed (see LockInfo.IsDeadLocalHolder).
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

	l.Info.JobPGID = pgid
	l.Info.JobStarted = time.Now()
	return l.writeInfo()
}

// writeInfo rewrites the lock's info file from l.Info. The caller holds
// infoMu.
//
// It returns an ErrLock error, and writes nothing, when the lock isn't this
// run's any more: with our name on it, our release would remove another run's
// lock. When the host can't write the file (ErrLockFailed), the old one stays:
// without a readable file Release wouldn't know the lock as ours.
func (l *Lock) writeInfo() error {
	_, held, err := l.stillOurs()
	if err != nil {
		return err
	}
	if !held {
		return errors.New(errors.ErrLock,
			fmt.Sprintf("This run doesn't hold the lock on %s any more", l.conn.Name),
			"Another run may be using the host at the same time. This happens when this machine sleeps for longer than lock.stale.")
	}
	infoFile := filepath.Join(l.Dir, "info.json")
	infoJSON, err := l.Info.Marshal()
	if err != nil {
		return err
	}

	writeCmd := fmt.Sprintf(`f=%q; printf '%%s\n' %s > "$f.new" && mv -f "$f.new" "$f" || { rm -f "$f.new"; exit %d; }`,
		infoFile, util.ShellQuote(string(infoJSON)), exitLockFailed)
	_, stderr, exitCode, err := l.conn.Client.Exec(writeCmd)
	if err != nil {
		return lockCommandError(err)
	}
	if exitCode != 0 {
		debugf("couldn't update %s on %s: %s", infoFile, l.conn.Name, strings.TrimSpace(string(stderr)))
		return lockFailedError(l.conn.Name, "update the lock info file", infoFile, exitCode, stderr)
	}
	return nil
}

// ForceRelease forcibly removes a lock directory, regardless of who holds it.
// Use with caution - this should only be used for stuck or abandoned locks.
func ForceRelease(conn *host.Connection, lockDir string) error {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return err
	}

	return forceRemove(conn.Client, lockDir)
}

// Holder returns information about who holds the lock (if readable).
func Holder(conn *host.Connection, lockDir string) string {
	if !host.HasClient(conn) {
		return "unknown (no connection)"
	}
	infoFile := filepath.Join(lockDir, "info.json")
	return readLockHolder(conn.Client, infoFile)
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
// from its by more than the threshold. Falls back to the Started timestamp in info.json for backwards
// compatibility with locks created before heartbeat support.
//
// We err on the side of "not stale" when we can't read the file - better to
// wait for a lock that might be legitimate than to break into an active one.
//
// A holder on this machine whose recorded job (JobPGID) is still running is
// never stale, whatever the mtime: its rr may be dead, but its job isn't.
func isLockStale(client sshutil.SSHClient, infoFile string, staleThreshold time.Duration) bool {
	if staleThreshold <= 0 {
		return false
	}

	// Try mtime-based check first (works with heartbeat)
	statCmd := fmt.Sprintf("f=%q; m=$(%s); echo \"$m $(date +%%s)\"", infoFile, mtimeOf("$f"))
	stdout, _, exitCode, err := client.Exec(statCmd)
	debugf("isLockStale: stat cmd exitCode=%d, err=%v, stdout=%q", exitCode, err, string(stdout))

	if err == nil && exitCode == 0 {
		var mtime, now int64
		if _, scanErr := fmt.Sscan(string(stdout), &mtime, &now); scanErr == nil && mtime > 0 {
			age := time.Duration(now-mtime) * time.Second
			isStale := age > staleThreshold
			debugf("isLockStale: mtime-based age=%s, threshold=%s, isStale=%v", age, staleThreshold, isStale)
			return isStale && !holderHasLiveLocalJob(client, infoFile)
		}
	}

	// Fallback: parse info.json and check Started timestamp
	catCmd := fmt.Sprintf("cat %q", infoFile)
	stdout, _, exitCode, err = client.Exec(catCmd)
	debugf("isLockStale: fallback cat cmd=%q, exitCode=%d, err=%v", catCmd, exitCode, err)
	if err != nil || exitCode != 0 {
		debugf("isLockStale: cannot read info file, assuming not stale")
		return false
	}

	info, err := ParseLockInfo(stdout)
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
func holderHasLiveLocalJob(client sshutil.SSHClient, infoFile string) bool {
	info, err := readLockInfo(client, infoFile)
	if err != nil || !info.HasLiveLocalJob() {
		return false
	}
	debugf("isLockStale: holder's job group %d is still running on this machine, not stale", info.JobPGID)
	return true
}

// Exit codes of the commands that take a lock. Each command checks for
// itself why it failed, because the holder can release the lock before a
// second command gets to look.
const (
	exitLockHeld   = 73 // another run's lock directory or info file is there
	exitLockFailed = 74 // it isn't, so the host couldn't create or write it
)

// A failed mkdir that leaves no lock directory behind means either that the
// holder released the lock in between, which the next mkdir finds free, or
// that the host can't create the directory at all. mkdirAttempts misses in a
// row, mkdirRetryPause apart, are taken for the second.
const (
	mkdirAttempts   = 3
	mkdirRetryPause = 100 * time.Millisecond
)

// createBaseDir makes lock.dir, which holds the lock directory, if it isn't
// there yet.
func createBaseDir(conn *host.Connection, baseDir string, log logger.Logger) error {
	log.Debug("ensuring parent directory exists: %s", baseDir)
	_, stderr, exitCode, err := conn.Client.Exec(fmt.Sprintf("mkdir -p %q", baseDir))
	if err != nil {
		return lockCommandError(err)
	}
	if exitCode != 0 {
		return lockFailedError(conn.Name, "create the lock directory", baseDir, exitCode, stderr)
	}
	return nil
}

// createLockDir makes the lock directory and reports whether this run did.
// It returns false with no error when the directory already exists, meaning
// another run holds the lock, an ErrLockFailed error with the host's own
// message when the directory can't be created, and an ErrInterrupted error
// when ctx ends before it knows.
func createLockDir(ctx context.Context, conn *host.Connection, lockDir string, log logger.Logger) (bool, error) {
	cmd := fmt.Sprintf("mkdir %[1]q || { [ -d %[1]q ] && exit %[2]d; exit %[3]d; }", lockDir, exitLockHeld, exitLockFailed)
	for attempt := 1; ; attempt++ {
		_, stderr, exitCode, err := conn.Client.Exec(cmd)
		log.Debug("mkdir %s: attempt=%d, exitCode=%d, stderr=%q, err=%v", lockDir, attempt, exitCode, string(stderr), err)
		if err != nil {
			return false, lockCommandError(err)
		}
		switch exitCode {
		case 0:
			return true, nil
		case exitLockHeld:
			return false, nil
		}

		if err := ctx.Err(); err != nil {
			return false, InterruptedError(conn.Name, err)
		}
		if attempt == mkdirAttempts {
			return false, lockFailedError(conn.Name, "create the lock directory", lockDir, exitCode, stderr)
		}
		select {
		case <-ctx.Done():
			return false, InterruptedError(conn.Name, ctx.Err())
		case <-time.After(mkdirRetryPause):
		}
	}
}

// lockCommandError is the error for a lock command that never ran on the
// host. It says nothing about the lock, so it isn't a lock error.
func lockCommandError(cause error) error {
	return errors.WrapWithCode(cause, errors.ErrSSH,
		"Lock command failed",
		"Check your SSH connection.")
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

// claimLock writes the new holder's info file, but only if there isn't one
// yet, and reports whether this run now holds the lock. The lock dir's mkdir
// picks the holder on most systems, but some mkdir implementations (uutils
// coreutils, Ubuntu 26's default) can tell two racing runs they both created
// it. set -C makes the shell itself create the file exclusively (O_EXCL), so
// of any runs whose mkdir succeeded, only one creates info.json. It returns
// false with no error when another run's info file is already there.
//
// Creating the file and writing it are separate steps with their own exit
// codes, because on a full disk the first works and the second fails. The
// content isn't a heredoc: some shells keep those in a temp file, which fails
// on a full /tmp, and zsh exits 0 when writing one fails.
//
// guard is shell that runs once the claim succeeded, in the same round trip.
// If it gives the lock back it exits with gaveLockBack, and claimLock returns
// false (see resumeGuard). Empty for none.
//
// It returns an ErrLockFailed error when info.json can't be written, or when
// guard exits with cantGiveLockBack. The lock dir may then still be this
// run's, and the caller removes it.
func claimLock(conn *host.Connection, infoFile string, infoJSON []byte, guard string) (bool, error) {
	cmd := fmt.Sprintf(`f=%[1]q; set -C; true > "$f" || { [ -f "$f" ] && exit %[2]d; exit %[3]d; }; set +C; printf '%%s\n' %[4]s > "$f" || exit %[3]d`,
		infoFile, exitLockHeld, exitLockFailed, util.ShellQuote(string(infoJSON)))
	if guard != "" {
		cmd += "\n" + guard
	}
	_, stderr, exitCode, err := conn.Client.Exec(cmd)
	if err != nil {
		return false, lockCommandError(err)
	}
	switch exitCode {
	case 0:
		return true, nil
	case exitLockHeld, gaveLockBack:
		return false, nil
	case cantGiveLockBack:
		return false, lockFailedError(conn.Name, "give the lock back to the run it's reserved for in", filepath.Dir(infoFile), exitCode, stderr)
	}
	return false, lockFailedError(conn.Name, "write the lock info file", infoFile, exitCode, stderr)
}

// readRawLockInfo reads the lock info file as it is.
func readRawLockInfo(client sshutil.SSHClient, infoFile string) ([]byte, error) {
	stdout, _, exitCode, err := client.Exec(fmt.Sprintf("cat %q 2>/dev/null", infoFile))
	if err != nil {
		return nil, err
	}
	if exitCode != 0 {
		return nil, errors.New(errors.ErrLockFailed, "lock info file not readable", "")
	}
	return stdout, nil
}

// readLockInfo reads and parses the lock info file.
func readLockInfo(client sshutil.SSHClient, infoFile string) (*LockInfo, error) {
	content, err := readRawLockInfo(client, infoFile)
	if err != nil {
		return nil, err
	}
	return ParseLockInfo(content)
}

// describeLockHolder returns a rich holder description (command, age,
// same-machine) when the info file parses, falling back to the basic
// user@host string otherwise.
func describeLockHolder(client sshutil.SSHClient, infoFile string) string {
	if info, err := readLockInfo(client, infoFile); err == nil {
		return info.Describe()
	}
	return readLockHolder(client, infoFile)
}

// readLockHolder reads the lock info file and returns a description of the holder.
func readLockHolder(client sshutil.SSHClient, infoFile string) string {
	content, err := readRawLockInfo(client, infoFile)
	if err != nil {
		return "unknown"
	}
	return holderName(content)
}

// holderName describes the holder that an info file with this content names,
// or gives the content itself when it doesn't parse.
func holderName(content []byte) string {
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

// forceRemove removes a directory and all its contents.
func forceRemove(client sshutil.SSHClient, dir string) error {
	rmCmd := fmt.Sprintf("rm -rf %q", dir)
	debugf("forceRemove: executing %s", rmCmd)
	_, stderr, exitCode, err := client.Exec(rmCmd)
	debugf("forceRemove: exitCode=%d, stderr=%q, err=%v", exitCode, string(stderr), err)
	if err != nil {
		return errors.WrapWithCode(err, errors.ErrSSH,
			fmt.Sprintf("Couldn't remove lock directory at %s", dir),
			"Check your SSH connection.")
	}
	if exitCode != 0 {
		return errors.New(errors.ErrLockFailed,
			fmt.Sprintf("Couldn't remove lock directory at %s", dir),
			fmt.Sprintf("Remote error: %s", string(stderr)))
	}
	return nil
}

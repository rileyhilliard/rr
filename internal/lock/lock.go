package lock

import (
	"context"
	stderrors "errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/logger"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// AcquireOption configures lock acquisition behavior.
type AcquireOption func(*acquireOptions)

type acquireOptions struct {
	logger   logger.Logger
	warnFunc func(msg string)
	waitFunc func(holder *LockInfo)
	ctx      context.Context
	ticket   *Ticket
}

// WithLogger sets the logger for lock operations.
func WithLogger(l logger.Logger) AcquireOption {
	return func(o *acquireOptions) {
		o.logger = l
	}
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

// WithContext makes Acquire stop waiting when ctx is done. It then returns an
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
// Used by helper functions that don't have access to the per-call logger.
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
	released bool       // set by Release; later calls leave the lock dir alone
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
//   - WithLogger(l): Use a custom logger instead of the default
//   - WithWarnFunc(fn): Report a stolen stale or dead-holder lock
//   - WithWaitFunc(fn): Report the holder once, when the wait starts
//   - WithContext(ctx): Stop waiting when ctx is done
func Acquire(conn *host.Connection, cfg config.LockConfig, command string, opts ...AcquireOption) (*Lock, error) {
	// Apply options
	options := &acquireOptions{
		logger: defaultLogger,
		ctx:    context.Background(),
	}
	for _, opt := range opts {
		opt(options)
	}
	log := options.logger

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
	infoFile := filepath.Join(lockDir, "info.json")

	log.Debug("attempting to acquire lock: dir=%s, timeout=%s, stale=%s", lockDir, cfg.Timeout, cfg.Stale)
	log.Debug("using connection: host=%s, address=%s", conn.Client.GetHost(), conn.Client.GetAddress())

	// Create our lock info
	info, err := NewLockInfo(command)
	if err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrLockFailed,
			"Couldn't create lock info",
			"Check your hostname and user environment variables.")
	}

	// Ensure the parent directory exists (e.g., /tmp/rr-locks)
	// This is done once before the retry loop since parent creation is idempotent
	if baseDir != "/tmp" {
		mkdirParentCmd := fmt.Sprintf("mkdir -p %q", baseDir)
		log.Debug("ensuring parent directory exists: %s", mkdirParentCmd)
		_, stderr, exitCode, err := conn.Client.Exec(mkdirParentCmd)
		if err != nil {
			return nil, errors.WrapWithCode(err, errors.ErrLockFailed,
				"Couldn't create the lock directory",
				"Check your SSH connection.")
		}
		if exitCode != 0 {
			return nil, errors.New(errors.ErrLockFailed,
				fmt.Sprintf("Couldn't create lock directory at %s", baseDir),
				fmt.Sprintf("Remote error: %s", strings.TrimSpace(string(stderr))))
		}
	}

	startTime := time.Now()
	iteration := 0
	waiting := false
	var ticket *Ticket
	defer func() { ticket.Leave() }()

	for {
		iteration++
		if err := options.ctx.Err(); err != nil {
			return nil, InterruptedError(conn.Name, err)
		}
		// Check if we've exceeded the timeout
		elapsed := time.Since(startTime)
		if elapsed > cfg.Timeout {
			// Try to read who holds the lock for a better error message
			holder := describeLockHolder(conn.Client, infoFile)
			log.Debug("timeout after %d iterations, elapsed=%s, holder=%s", iteration, elapsed, holder)
			return nil, errors.New(errors.ErrLock,
				fmt.Sprintf("Lock timeout after %s - another run is using %s", cfg.Timeout, conn.Name),
				fmt.Sprintf("Lock holder: %s. Wait for it to finish or run 'rr unlock %s' if it's stuck.", holder, conn.Name))
		}

		// Fast path: lock held by a process on this machine that is no
		// longer running (killed rr run) - steal immediately instead of
		// waiting out the stale threshold.
		if holderInfo, infoErr := readLockInfo(conn.Client, infoFile); infoErr == nil && holderInfo.IsDeadLocalHolder() {
			log.Debug("detected dead local holder (pid %d), attempting removal", holderInfo.PID)
			if stealDeadHolderLock(conn.Client, lockDir, infoFile, holderInfo) {
				msg := fmt.Sprintf("Warning: removing lock on %s held by dead local process (%s)", conn.Name, holderInfo.Describe())
				log.Debug("lock on %s stolen from dead local process (holder: %s)", conn.Name, holderInfo.Describe())
				if options.warnFunc != nil {
					options.warnFunc(msg)
				}
				continue
			}
		}

		// Check for stale lock
		if isLockStale(conn.Client, infoFile, cfg.Stale) {
			log.Debug("detected stale lock, attempting removal")
			holder := readLockHolder(conn.Client, infoFile)
			// Remove stale lock
			if err := forceRemove(conn.Client, lockDir); err == nil {
				log.Debug("stale lock on %s stolen (holder: %s)", conn.Name, holder)
				msg := fmt.Sprintf("Warning: stealing stale lock on %s (holder: %s)", conn.Name, holder)
				if options.warnFunc != nil {
					options.warnFunc(msg)
				}
				// Stale lock removed, try again immediately
				continue
			}
			log.Debug("failed to remove stale lock: %v", err)
		}

		// Try to acquire lock using mkdir (atomic operation), unless another
		// run has been waiting longer. mkdir fails if the directory exists.
		gotDir := false
		if !mustWait(conn, cfg, ticket) {
			log.Debug("iteration %d: creating %s", iteration, lockDir)
			gotDir, err = createLockDir(conn, lockDir, log)
			if err != nil {
				return nil, err
			}
		}

		if gotDir {
			log.Debug("lock directory created successfully, writing info file")
			// Lock acquired, write our info
			infoJSON, err := info.Marshal()
			if err != nil {
				// Clean up the lock dir if we can't write info
				forceRemove(conn.Client, lockDir)
				return nil, errors.WrapWithCode(err, errors.ErrLockFailed,
					"Couldn't serialize lock info",
					"This is unexpected - please report this bug!")
			}

			claimed, claimErr := claimLock(conn.Client, infoFile, infoJSON)
			if claimErr != nil {
				// Clean up and report error
				forceRemove(conn.Client, lockDir)
				return nil, errors.New(errors.ErrLockFailed,
					"Couldn't write the lock info file",
					fmt.Sprintf("Check disk space and permissions in the lock dir on that host. Error: %v", claimErr))
			}
			if claimed {
				log.Debug("lock acquired successfully: %s", lockDir)
				return &Lock{
					Dir:  lockDir,
					Info: info,
					conn: conn,
				}, nil
			}
			// Another run's info file is already there: its mkdir won, and
			// ours wrongly reported success. Wait for it like any holder.
			log.Debug("mkdir succeeded but another run claimed %s first", lockDir)
		}

		// Lock is held by someone else, or another run is next in line. Wait
		// before retrying.
		log.Debug("lock on %s isn't ours to take yet, waiting %s before retry", conn.Name, retryInterval)
		if !waiting {
			waiting = true
			ticket = JoinQueue(conn, cfg)
			if options.waitFunc != nil {
				options.waitFunc(awaitHolderInfo(options.ctx, conn, infoFile))
			}
		}
		timer := time.NewTimer(retryInterval)
		select {
		case <-options.ctx.Done():
			timer.Stop()
			return nil, InterruptedError(conn.Name, options.ctx.Err())
		case <-timer.C:
		}
	}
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
		logger: defaultLogger,
	}
	for _, opt := range opts {
		opt(options)
	}
	log := options.logger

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
	infoFile := filepath.Join(lockDir, "info.json")

	log.Debug("TryAcquire: attempting lock: dir=%s", lockDir)

	// Create our lock info
	info, err := NewLockInfo(command)
	if err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrLockFailed,
			"Couldn't create lock info",
			"Check your hostname and user environment variables.")
	}

	// Ensure the parent directory exists (e.g., /tmp/rr-locks)
	if baseDir != "/tmp" {
		mkdirParentCmd := fmt.Sprintf("mkdir -p %q", baseDir)
		log.Debug("TryAcquire: ensuring parent directory exists: %s", mkdirParentCmd)
		_, stderr, exitCode, err := conn.Client.Exec(mkdirParentCmd)
		if err != nil {
			return nil, errors.WrapWithCode(err, errors.ErrLockFailed,
				"Couldn't create the lock directory",
				"Check your SSH connection.")
		}
		if exitCode != 0 {
			return nil, errors.New(errors.ErrLockFailed,
				fmt.Sprintf("Couldn't create lock directory at %s", baseDir),
				fmt.Sprintf("Remote error: %s", strings.TrimSpace(string(stderr))))
		}
	}

	// Fast path: lock held by a dead process on this machine - remove it
	// immediately instead of waiting out the stale threshold.
	if holderInfo, infoErr := readLockInfo(conn.Client, infoFile); infoErr == nil && holderInfo.IsDeadLocalHolder() {
		log.Debug("TryAcquire: detected dead local holder (pid %d), attempting removal", holderInfo.PID)
		if stealDeadHolderLock(conn.Client, lockDir, infoFile, holderInfo) {
			msg := fmt.Sprintf("Warning: removing lock on %s held by dead local process (%s)", conn.Name, holderInfo.Describe())
			log.Debug("lock on %s stolen from dead local process (holder: %s)", conn.Name, holderInfo.Describe())
			if options.warnFunc != nil {
				options.warnFunc(msg)
			}
		} else {
			log.Debug("TryAcquire: dead-holder lock not removed (holder changed or removal failed)")
		}
	}

	// Check for stale lock and remove it first
	if isLockStale(conn.Client, infoFile, cfg.Stale) {
		log.Debug("TryAcquire: detected stale lock, attempting removal")
		if err := forceRemove(conn.Client, lockDir); err != nil {
			log.Debug("TryAcquire: failed to remove stale lock: %v", err)
			// Continue anyway - maybe we can still acquire
		} else {
			log.Debug("TryAcquire: stale lock removed successfully")
		}
	}

	if mustWait(conn, cfg, options.ticket) {
		log.Debug("TryAcquire: another run is next in line")
		return nil, ErrLocked
	}

	// Try to acquire lock using mkdir (atomic operation)
	// mkdir will fail if the directory already exists
	gotDir, err := createLockDir(conn, lockDir, log)
	if err != nil {
		return nil, err
	}
	if !gotDir {
		log.Debug("TryAcquire: lock is held by another process (%s exists)", lockDir)
		return nil, ErrLocked
	}

	log.Debug("TryAcquire: lock directory created successfully, writing info file")

	// Lock acquired, write our info
	infoJSON, err := info.Marshal()
	if err != nil {
		// Clean up the lock dir if we can't write info
		forceRemove(conn.Client, lockDir)
		return nil, errors.WrapWithCode(err, errors.ErrLockFailed,
			"Couldn't serialize lock info",
			"This is unexpected - please report this bug!")
	}

	claimed, claimErr := claimLock(conn.Client, infoFile, infoJSON)
	if claimErr != nil {
		// Clean up and report error
		forceRemove(conn.Client, lockDir)
		return nil, errors.New(errors.ErrLockFailed,
			"Couldn't write the lock info file",
			fmt.Sprintf("Check disk space and permissions in the lock dir on that host. Error: %v", claimErr))
	}
	if !claimed {
		log.Debug("TryAcquire: mkdir succeeded but another run claimed %s first", lockDir)
		return nil, ErrLocked
	}

	log.Debug("TryAcquire: lock acquired successfully: %s", lockDir)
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
// (see stealDeadHolderLock), so it isn't holding anything up. It only reads.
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
	infoFile := filepath.Join(l.Dir, "info.json")

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		consecutiveFailures := 0
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				touchCmd := fmt.Sprintf("touch %q", infoFile)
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
	if err := forceRemove(l.conn.Client, l.Dir); err != nil {
		return err
	}
	l.released = true
	return nil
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
func (l *Lock) writeInfo() error {
	infoFile := filepath.Join(l.Dir, "info.json")
	infoJSON, err := l.Info.Marshal()
	if err != nil {
		return err
	}

	writeCmd := fmt.Sprintf("cat > %q << 'LOCKINFO'\n%s\nLOCKINFO", infoFile, string(infoJSON))
	_, _, exitCode, err := l.conn.Client.Exec(writeCmd)
	if err != nil || exitCode != 0 {
		return fmt.Errorf("failed to update lock info")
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
// alive. Falls back to the Started timestamp in info.json for backwards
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
	statCmd := fmt.Sprintf(
		`f=%q; if [ -f "$f" ]; then stat -c "%%Y" "$f" 2>/dev/null || stat -f "%%m" "$f" 2>/dev/null || echo 0; else echo 0; fi`,
		infoFile,
	)
	stdout, _, exitCode, err := client.Exec(statCmd)
	debugf("isLockStale: stat cmd exitCode=%d, err=%v, stdout=%q", exitCode, err, string(stdout))

	if err == nil && exitCode == 0 {
		mtimeStr := strings.TrimSpace(string(stdout))
		if mtime, parseErr := strconv.ParseInt(mtimeStr, 10, 64); parseErr == nil && mtime > 0 {
			age := time.Since(time.Unix(mtime, 0))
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

// A failed mkdir that leaves no lock directory behind means either that the
// holder released the lock in between, which the next mkdir finds free, or
// that the host can't create the directory at all. mkdirAttempts misses in a
// row, mkdirRetryPause apart, are taken for the second.
const (
	mkdirAttempts   = 3
	mkdirRetryPause = 100 * time.Millisecond
)

// createLockDir makes the lock directory and reports whether this run did.
// It returns false with no error when the directory already exists, meaning
// another run holds the lock, and an ErrLockFailed error with the
// host's own message when the directory can't be created.
func createLockDir(conn *host.Connection, lockDir string, log logger.Logger) (bool, error) {
	for attempt := 1; ; attempt++ {
		_, stderr, mkdirCode, err := conn.Client.Exec(fmt.Sprintf("mkdir %q", lockDir))
		log.Debug("mkdir %s: attempt=%d, exitCode=%d, stderr=%q, err=%v", lockDir, attempt, mkdirCode, string(stderr), err)
		if err != nil {
			return false, lockCommandError(err)
		}
		if mkdirCode == 0 {
			return true, nil
		}

		_, _, existsCode, err := conn.Client.Exec(fmt.Sprintf("test -d %q", lockDir))
		if err != nil {
			return false, lockCommandError(err)
		}
		if existsCode == 0 {
			return false, nil
		}
		if attempt == mkdirAttempts {
			return false, lockDirError(conn.Name, lockDir, mkdirCode, stderr)
		}
		time.Sleep(mkdirRetryPause)
	}
}

// lockCommandError is the error for a lock command that never ran on the host.
func lockCommandError(cause error) error {
	return errors.WrapWithCode(cause, errors.ErrLockFailed,
		"Lock command failed",
		"Check your SSH connection.")
}

// lockDirError is the error for a lock directory the host can't create. The
// host's output goes in the message because the JSON result has no cause.
func lockDirError(hostName, lockDir string, exitCode int, stderr []byte) error {
	reason := strings.TrimSpace(string(stderr))
	if reason == "" {
		reason = fmt.Sprintf("mkdir exited %d", exitCode)
	}
	return errors.New(errors.ErrLockFailed,
		fmt.Sprintf("Couldn't create the lock directory %s on %s: %s", lockDir, hostName, reason),
		fmt.Sprintf("No other run holds this lock. Check that %s is writable and its disk has space, or set lock.dir to another directory.",
			filepath.Dir(lockDir)))
}

// claimLock writes the new holder's info file, but only if there isn't one
// yet, and reports whether this run now holds the lock. The lock dir's mkdir
// picks the holder on most systems, but some mkdir implementations (uutils
// coreutils, Ubuntu 26's default) can tell two racing runs they both created
// it. set -C makes the shell itself create the file exclusively (O_EXCL), so
// of any runs whose mkdir succeeded, only one writes info.json. It returns
// false with no error when another run's info file is already there.
func claimLock(client sshutil.SSHClient, infoFile string, infoJSON []byte) (bool, error) {
	writeCmd := fmt.Sprintf("set -C; cat > %q << 'LOCKINFO'\n%s\nLOCKINFO", infoFile, string(infoJSON))
	_, stderr, exitCode, err := client.Exec(writeCmd)
	if err != nil {
		return false, err
	}
	if exitCode == 0 {
		return true, nil
	}
	if !catFailed(stderr) {
		if _, _, existsCode, err := client.Exec(fmt.Sprintf("test -f %q", infoFile)); err == nil && existsCode == 0 {
			return false, nil
		}
	}
	return false, fmt.Errorf("writing %s failed (exit %d): %s", infoFile, exitCode, strings.TrimSpace(string(stderr)))
}

// catFailed reports whether claimLock's cat itself failed, as on a full disk,
// going by the "cat:" its error starts with. The shell runs cat only after
// creating info.json, so the file is then this run's own and not another
// run's claim. The exit code can't tell the two apart: both are 1.
func catFailed(stderr []byte) bool {
	for _, line := range strings.Split(string(stderr), "\n") {
		if strings.HasPrefix(line, "cat:") {
			return true
		}
	}
	return false
}

// readLockInfo reads and parses the lock info file.
func readLockInfo(client sshutil.SSHClient, infoFile string) (*LockInfo, error) {
	stdout, _, exitCode, err := client.Exec(fmt.Sprintf("cat %q 2>/dev/null", infoFile))
	if err != nil {
		return nil, err
	}
	if exitCode != 0 {
		return nil, errors.New(errors.ErrLockFailed, "lock info file not readable", "")
	}
	return ParseLockInfo(stdout)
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
	stdout, _, exitCode, err := client.Exec(fmt.Sprintf("cat %q 2>/dev/null", infoFile))
	if err != nil || exitCode != 0 {
		return "unknown"
	}

	info, err := ParseLockInfo(stdout)
	if err != nil {
		// Fall back to raw content
		return strings.TrimSpace(string(stdout))
	}

	return info.String()
}

// stealDeadHolderLock removes a lock previously observed to be held by a
// dead local process, re-reading the info file immediately before removal
// and aborting if the holder changed in the meantime. This narrows the
// window where the dead holder's lock is released and re-acquired by a live
// process between the liveness check and the rm -rf, which would steal a
// live lock. Returns true when the lock was removed.
func stealDeadHolderLock(client sshutil.SSHClient, lockDir, infoFile string, prev *LockInfo) bool {
	current, err := readLockInfo(client, infoFile)
	if err != nil || !sameHolder(prev, current) || !current.IsDeadLocalHolder() {
		return false
	}
	return forceRemove(client, lockDir) == nil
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
		return errors.WrapWithCode(err, errors.ErrLockFailed,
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

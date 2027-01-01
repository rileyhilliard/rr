package lock

// Tells other code whether a host is held, and by whom. It only reads.

import (
	"fmt"
	"path/filepath"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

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

// Holder returns information about who holds the lock (if readable).
func Holder(conn *host.Connection, lockDir string) string {
	if !host.HasClient(conn) {
		return "unknown (no connection)"
	}
	infoFile := filepath.Join(lockDir, "info.json")
	return background(conn).readLockHolder(infoFile)
}

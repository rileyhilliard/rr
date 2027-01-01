package lock

// Short answers about who has a host. They all go by readHolders, so a shared
// host is held by the runs in it. Nothing here changes the host.

import (
	"strings"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

// IsLocked reports whether a run has the host, without trying to take it. A
// stale lock doesn't count, one of a run that has ended does (see IsHeld). It's
// false when the host can't be asked.
func IsLocked(conn *host.Connection, cfg config.LockConfig) bool {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return false
	}
	state, err := background(conn).readHostState(cfg, anyDir, nil, true)
	if err != nil {
		debugf("couldn't tell whether %s is locked: %v", conn.Name, err)
		return false
	}
	state.leaveOutStale(cfg.Stale)
	return state.kind != lockFree
}

// IsHeld is IsLocked, except that the lock of a run that has ended counts as
// free once none of its commands runs any more: Acquire would take it at once,
// so it isn't holding anything up. It only reads.
func IsHeld(conn *host.Connection, cfg config.LockConfig) bool {
	state := holdersNow(conn, cfg)
	return state != nil && state.kind != lockFree
}

// GetLockInfo returns what's known about the run that has had the host longest.
// It's nil when nobody has the host, or none of them can be read.
func GetLockInfo(conn *host.Connection, cfg config.LockConfig) *LockInfo {
	state := holdersNow(conn, cfg)
	if state == nil {
		return nil
	}
	return longest(state.holdings())
}

// GetLockHolder says who has had the host longest. It's empty when nobody has
// it, and "unknown" when the lock doesn't say.
func GetLockHolder(conn *host.Connection, cfg config.LockConfig) string {
	state := holdersNow(conn, cfg)
	if state == nil || state.kind == lockFree {
		return ""
	}
	return state.nameLongest((*LockInfo).String)
}

// holdersNow is readHolders for callers that take a host they can't ask for a
// free one: it returns nil then.
func holdersNow(conn *host.Connection, cfg config.LockConfig) *hostState {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return nil
	}
	state, err := background(conn).readHolders(cfg, anyDir)
	if err != nil {
		debugf("couldn't tell who has %s: %v", conn.Name, err)
		return nil
	}
	return state
}

// Find looks for a lock on conn's host, stale or not, and describes the run that
// has had it longest. It returns an ErrSSH error when it can't look, and an
// ErrLockFailed error when the lock can't be read.
func Find(conn *host.Connection, cfg config.LockConfig) (holder string, found bool, err error) {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return "", false, err
	}
	state, err := background(conn).readHostState(cfg, anyDir, nil, true)
	if err != nil || state.kind == lockFree {
		return "", false, err
	}
	return state.nameLongest((*LockInfo).Describe), true, nil
}

// nameLongest puts the run that has had the host longest into words. An
// info.json that isn't valid is given as it is.
func (s *hostState) nameLongest(name func(*LockInfo) string) string {
	if info := longest(s.holdings()); info != nil {
		return name(info)
	}
	if text := strings.TrimSpace(string(s.holder)); text != "" && !isGroupInfo(s.holder) {
		return text
	}
	return "unknown"
}

// Holder says whose the lock or the run in lockDir is, and "unknown" when that
// can't be read.
func Holder(conn *host.Connection, lockDir string) string {
	if !host.HasClient(conn) {
		return "unknown (no connection)"
	}
	return background(conn).readLockHolder(lockDir + "/info.json")
}

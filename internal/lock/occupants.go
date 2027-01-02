package lock

// The runs in a host's lock, and when one of them has been silent for too long.
// Who asks about a host and who takes it over both go by this.

import (
	"encoding/json"
	"path/filepath"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
)

// occupants returns every run in the lock. One that has the whole host comes
// without a key and slots.
func (s *hostState) occupants() []sharedRun {
	switch {
	case s.kind == lockShared:
		return s.runs
	case s.kind == lockFree, IsGroupInfo(s.holder):
		return nil
	}
	return []sharedRun{s.wholeRun()}
}

// wholeRun is the lock of a whole host as a run without a key and slots.
func (s *hostState) wholeRun() sharedRun {
	run := sharedRun{raw: s.holder, heartbeat: s.heartbeat}
	if info, err := ParseLockInfo(s.holder); err == nil {
		run.info = info
	}
	return run
}

// StillHas reports whether a run that's on record as having a host still has it,
// for who read the lock in another way than ReadUsage. info is nil when it
// couldn't be read, and silence is how long ago the run was last alive, negative
// when the host can't tell. idle says that no command of the run is left there,
// and staleAfter is lock.stale.
func StillHas(info *LockInfo, silence time.Duration, idle bool, staleAfter time.Duration) bool {
	run := sharedRun{info: info, heartbeat: silence}
	return !run.silentSince(staleAfter) && (!idle || !run.ended())
}

// ended reports whether the run is known to be over, apart from a command that it
// may have left on the host.
func (run sharedRun) ended() bool { return run.info != nil && run.info.Ended() }

// silentSince reports whether the run's last sign of life is longer ago than
// limit, if that's set. Where the host can't tell, the run's start counts. A run
// with a command that still runs on this machine is never silent.
func (run sharedRun) silentSince(limit time.Duration) bool {
	if limit <= 0 {
		return false
	}
	silence := run.heartbeat
	if silence < 0 {
		if run.info == nil {
			return false
		}
		silence = run.info.Age()
	}
	return silence > limit && (run.info == nil || !run.info.HasLiveLocalJob())
}

// occupantDir is where a run's files are: the lock directory itself for the run
// that has the whole host, which has no key.
func occupantDir(cfg config.LockConfig, key string) string {
	if key == "" {
		return LockDir(cfg)
	}
	return filepath.Join(LockDir(cfg), "runs", key)
}

// IsGroupInfo reports whether an info.json stands for all the runs that share a
// host (see groupInfo). It says so even where the rest of the shared lock is
// gone, as when an older rr is just deleting it.
func IsGroupInfo(raw []byte) bool {
	var group groupInfo
	return json.Unmarshal(raw, &group) == nil && group.Shared > 0
}

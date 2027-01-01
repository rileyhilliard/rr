package lock

// Takes, changes and gives up a share of a host. The commands here change the
// shared lock only while they hold the host's mutex (see mutex.go).

import (
	"time"

	"github.com/rileyhilliard/rr/internal/config"
)

// share is a run's place on a shared host.
type share struct {
	dir   string // its directory in rr.lock/runs/, where its info.json and jobs are
	slots []int  // the slots it has
}

// joinResult is how an attempt to join a shared host went.
type joinResult int

const (
	joined      joinResult = iota
	joinFull               // no slot is free
	joinSameDir            // a run in an overlapping directory has the host, or is coming back to it
	joinHeld               // one run has the whole host, or it's shared at another value
	joinBusy               // the mutex or the lock directory couldn't be had in time; worth another try
)

// joinShared gives info's run one slot of a host shared at slots, opening the
// host for sharing when it's free. dir is the run's directory as the host
// resolves it. keyCommand is shell that runs in the new run directory before
// anyone can see it ("" for none).
//
// The host checks again what the caller read before: the value, the free slot,
// overlapping directories, and, unless resuming is set, a ticket of a run of
// info.Dir that wants the host back.
//
// It returns an ErrSSH error when the command can't run and an ErrLockFailed
// error when the host can't write the lock.
func (a *asker) joinShared(cfg config.LockConfig, info *LockInfo, dir string, slots int, resuming bool, keyCommand string) (*share, joinResult, error) {
	panic("not implemented")
}

// leaveShared gives up the run in runDir with all its slots, if holder is still
// what its info.json says, and closes the host when it was the last one. Its
// jobs are left alone.
func (a *asker) leaveShared(cfg config.LockConfig, runDir string, holder []byte) (left bool, err error) {
	panic("not implemented")
}

// takeOverShared ends the run in runDir, which is stale or dead, in three steps:
// mark it retired, deal with its jobs outside the mutex, and remove it. With
// staleAfter set, its last heartbeat has to be older than that. jobs and the
// results are those of removeLockHeldBy.
//
// A run that another one began to take over is finished the same way.
func (a *asker) takeOverShared(cfg config.LockConfig, runDir string, holder []byte, staleAfter time.Duration, jobs jobsMode) (removed, stopped bool, err error) {
	panic("not implemented")
}

// addSlot gives the run in runDir another slot. ok is false when none is free or
// the run has lost the host.
func (a *asker) addSlot(cfg config.LockConfig, runDir string) (slot int, ok bool, err error) {
	panic("not implemented")
}

// dropSlot gives back one of the run's slots. The last one can't be given back
// this way: leaveShared does that.
func (a *asker) dropSlot(cfg config.LockConfig, runDir string, slot int) error {
	panic("not implemented")
}

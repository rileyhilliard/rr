package lock

// What a host says about its lock and its queue, read in one round trip.

import (
	"time"

	"github.com/rileyhilliard/rr/internal/config"
)

// lockKind is how a host is held.
type lockKind int

const (
	lockFree   lockKind = iota // there's no lock
	lockWhole                  // one run has the whole host, the only way an older rr takes it
	lockShared                 // runs share it (see sharedRun)
)

// hostState is a host's lock and queue at one moment.
type hostState struct {
	kind lockKind

	// For lockWhole.
	holder    []byte        // its info.json as it is; nil when unreadable
	heartbeat time.Duration // how long ago the holder was last alive; negative when unknown

	// For lockShared.
	capacity int         // how many slots there are
	runs     []sharedRun // in no particular order

	tickets []ticketState // the live ones, in line order
	dir     string        // the asking run's directory as the host resolves it
}

// sharedRun is a run that has slots on a shared host: a directory in
// rr.lock/runs/ with the files an exclusive rr.lock has, and the run's own.
type sharedRun struct {
	key       string        // its directory's name (see dirKey)
	raw       []byte        // its info.json as it is; nil when unreadable
	info      *LockInfo     // nil when unreadable
	heartbeat time.Duration // how long ago it was last alive; negative when unknown
	dir       string        // the directory it works in, as the host resolves it
	slots     []int         // lowest first
	retired   bool          // another run is taking it over, so it has lost the host for good
}

// ticketState is a waiting run: what its ticket's name says, and its content.
// The content of an older rr's ticket can be empty.
type ticketState struct {
	ticketPlace
	run QueuedRun
}

// readHostState reads conn's lock and queue, and resolves dir on the host. With
// own set it refreshes that ticket first, and writes its content if that's
// missing or not what own says now. Expired tickets and those of killed runs on
// this machine are left out, and removed unless readOnly is set.
//
// It returns an ErrSSH error when the command can't run, and an ErrLockFailed
// error when dir can't be resolved or the lock can't be read.
func (a *asker) readHostState(cfg config.LockConfig, dir string, own *Ticket, readOnly bool) (*hostState, error) {
	panic("not implemented")
}

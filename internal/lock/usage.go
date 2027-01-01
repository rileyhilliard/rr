package lock

// Who has a host, for the people and runs that wait for it.

import (
	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

// Holding is a run that has a host, or some of its slots.
type Holding struct {
	Info  *LockInfo // nil when its info file can't be read
	Slots []int     // the slots it has, lowest first; empty when it has the whole host
}

// Usage is who has a host and who waits for it.
type Usage struct {
	// Holders are the runs that have the host, the longest-running first. A run
	// that has ended counts while one of its commands still runs, and a stale
	// one doesn't, as in IsHeld.
	Holders []Holding
	// Held is whether anyone has the host. It can be true without Holders, when
	// the lock doesn't say whose it is.
	Held bool
	// Slots is how many slots the host has while these runs use it: 1 when one
	// run has the whole host, 0 when nobody has it.
	Slots int
	// Waiting are the runs in line, next first.
	Waiting []QueuedRun

	state hostState
}

// ReadUsage reads who has conn's host and who waits for it. It only reads.
//
// It returns an ErrSSH error when the command can't run on the host, and an
// ErrLockFailed error when the lock or the queue can't be read.
func ReadUsage(conn *host.Connection, cfg config.LockConfig) (*Usage, error) {
	panic("not implemented")
}

// FreeSlots is how many slots a new run that shares the host at slots, from
// conn's directory, could take right now. It's 0 when a run that needs an empty
// host is ahead in line, when the host is shared at another value, and when its
// directory is in use.
func (u *Usage) FreeSlots(conn *host.Connection) int {
	panic("not implemented")
}

// Longest returns the info of the run that has had the host longest, nil when
// nobody has it or none of their info files can be read.
func (u *Usage) Longest() *LockInfo {
	return longest(u.Holders)
}

func longest(holders []Holding) *LockInfo {
	for _, h := range holders {
		if h.Info != nil {
			return h.Info
		}
	}
	return nil
}

// WaitReason is why a run can't have a host yet.
type WaitReason string

const (
	WaitHeld       WaitReason = "held"        // one run has the whole host
	WaitFull       WaitReason = "full"        // every free slot is taken, or promised to a run ahead
	WaitSameDir    WaitReason = "same_dir"    // a run in the same directory, or one inside or around it, has or wants back the host
	WaitSlotsValue WaitReason = "slots_value" // the host is shared at another slots value
	WaitExclusive  WaitReason = "exclusive"   // this run needs the whole host, and others share it
	WaitInLine     WaitReason = "line"        // a run ahead in line goes first
)

// Wait is what a run that can't have a host yet waits for.
type Wait struct {
	Reason   WaitReason
	Holders  []Holding // who has the host, the longest-running first; empty when that can't be read
	Slots    int       // how many slots the host has now; 1 when one run has all of it
	Wants    int       // how many slots the waiting run shares a host at; 1 when it needs all of it
	Conflict *LockInfo // for WaitSameDir, the run that uses the directory; nil when it's only in line
}

// Describe says in one sentence, without a full stop, why a run can't have
// hostName yet and who has it.
func (w Wait) Describe(hostName string) string {
	panic("not implemented")
}

// Holder is the run that has had the host longest, nil when that isn't known.
func (w Wait) Holder() *LockInfo { return longest(w.Holders) }

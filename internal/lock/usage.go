package lock

// Who has a host, for the people and runs that wait for it.

import (
	"cmp"
	"slices"
	"strings"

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

// FreeSlots is how many slots a new run that shares the host at its config's
// slots, from conn's directory, could take right now. It's 0 when a run that
// needs an empty host is ahead in line, when the host is shared at another
// value, and when its directory is in use.
func (u *Usage) FreeSlots(conn *host.Connection) int {
	slots := conn.Host.SlotCount()
	newRun := request{slots: slots, dir: u.state.dir, dirHash: dirHash(runDir(conn))}
	if ok, _ := u.state.admit(newRun); !ok {
		return 0
	}
	free := slots
	if u.state.kind == lockShared {
		free = u.state.freeSlots()
	}
	return free - len(u.state.counted())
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

// holdings returns the runs that have the host, the longest-running first. It's
// empty when one run has all of it and its info file can't be read.
func (s *hostState) holdings() []Holding {
	if s.kind == lockWhole {
		info, err := ParseLockInfo(s.holder)
		if err != nil {
			debugf("couldn't read who has the host: %v", err)
			return nil
		}
		return []Holding{{Info: info}}
	}
	var holdings []Holding
	for _, run := range s.oldestFirst() {
		holdings = append(holdings, Holding{Info: run.info, Slots: run.slots})
	}
	return holdings
}

// oldestFirst returns the runs that share the host, the longest-running first
// and those whose info file can't be read last.
func (s *hostState) oldestFirst() []sharedRun {
	runs := slices.Clone(s.runs)
	slices.SortFunc(runs, func(a, b sharedRun) int {
		switch {
		case a.info != nil && b.info != nil:
			return cmp.Or(a.info.Started.Compare(b.info.Started), strings.Compare(a.key, b.key))
		case a.info != nil:
			return -1
		case b.info != nil:
			return 1
		}
		return strings.Compare(a.key, b.key)
	})
	return runs
}

// WaitReason is why a run can't have a host yet.
type WaitReason string

const (
	WaitHeld       WaitReason = "held"        // one run has the whole host
	WaitFull       WaitReason = "full"        // every slot is taken
	WaitSameDir    WaitReason = "same_dir"    // a run in the same directory, or one inside or around it, has or wants back the host
	WaitSlotsValue WaitReason = "slots_value" // the host is shared at another slots value
	WaitExclusive  WaitReason = "exclusive"   // this run needs the whole host, and others share it
	WaitInLine     WaitReason = "line"        // a run ahead in line goes first, or has a claim on the free slots
)

// Wait is what a run that can't have a host yet waits for.
type Wait struct {
	Reason   WaitReason
	Holders  []Holding // who has the host, the longest-running first; empty when that can't be read
	Slots    int       // how many slots the host has now; 1 when one run has all of it, 0 when nobody has it
	Wants    int       // how many slots the waiting run shares a host at; 1 when it needs all of it
	Conflict *LockInfo // for WaitSameDir, the run that uses the directory; nil when it's only in line, or can't be read
}

// Holder is the run that has had the host longest, nil when that isn't known.
func (w Wait) Holder() *LockInfo { return longest(w.Holders) }

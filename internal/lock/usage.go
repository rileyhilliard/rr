package lock

// Who has a host, for the people and runs that wait for it.

import (
	"cmp"
	"slices"
	"strings"
	"time"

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

// SlotNumbers returns the slots the run has. The run with the whole host has
// slot 0, which is what its commands see as RR_SLOT.
func (h Holding) SlotNumbers() []int {
	if len(h.Slots) == 0 {
		return []int{0}
	}
	return h.Slots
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

// NeedsEmptyHost reports whether run, one of Waiting, can only have the host when
// nobody else does: it wants all of it, or shares it at another slots value than
// the runs that are there.
func (u *Usage) NeedsEmptyHost(run *QueuedRun) bool {
	slots := run.Slots
	if u.state.kind == lockShared {
		slots = u.state.capacity
	}
	return ticketState{run: *run}.needsEmptyHost(slots)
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
// empty when one run has all of it and its info file can't be read, or only says
// that several shared it.
func (s *hostState) holdings() []Holding {
	if s.kind == lockWhole {
		if IsGroupInfo(s.holder) {
			return nil
		}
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

// oldestFirst returns the runs that share the host, the longest-running first.
// After them come those that don't say since when, and then those whose info
// file can't be read.
func (s *hostState) oldestFirst() []sharedRun {
	lateness := func(run sharedRun) (group int, started time.Time) {
		switch {
		case run.info == nil:
			return 2, time.Time{}
		case run.info.Started.IsZero():
			return 1, time.Time{}
		}
		return 0, run.info.Started
	}
	runs := slices.Clone(s.runs)
	slices.SortFunc(runs, func(a, b sharedRun) int {
		groupA, startedA := lateness(a)
		groupB, startedB := lateness(b)
		return cmp.Or(cmp.Compare(groupA, groupB), startedA.Compare(startedB), strings.Compare(a.key, b.key))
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
	WaitLockBusy   WaitReason = "lock_busy"   // the lock couldn't be changed for now, mostly because a process on the host doesn't let others do that
)

// Wait is what a run that can't have a host yet waits for.
type Wait struct {
	Reason   WaitReason
	Holders  []Holding // who has the host, the longest-running first; empty when that can't be read
	Slots    int       // how many slots the host has now; 1 when one run has all of it, 0 when nobody has it
	Wants    int       // how many slots the waiting run shares a host at; 1 when it needs all of it
	Conflict *LockInfo // for WaitSameDir, the run that uses the directory; nil when it's only in line, or can't be read

	// HostSlots is how many slots the waiting run's config gives the host. That's
	// how many there are while nobody has it.
	HostSlots int
	// Ahead are the runs in line that go before this one, next first. Only for
	// WaitInLine.
	Ahead []QueuedRun

	// For WaitLockBusy, one of these is why.
	mutex *mutexHeldError // who is in the way
	busy  *busyError      // what happened to the command instead
}

// NeedsEmptyHost reports whether the run can only have the host when nobody else
// does: it wants all of it, or shares it at another slots value than the runs
// that are there.
func (w Wait) NeedsEmptyHost() bool {
	slots := w.Slots
	if slots < 2 {
		slots = w.Wants // nobody shares it now, so the run may open it
	}
	return w.Reason == WaitSlotsValue || needsEmptyHost(w.Wants, slots)
}

// AsHeld is the wait on a host with one slot that's free, but not for this run
// yet. That counts as held: waiting there always meant that one run has the host,
// and nothing about it has to do with slots. ok is false for any other wait, which
// says what it is itself.
func (w Wait) AsHeld() (held Wait, ok bool) {
	if w.HostSlots != 1 || w.Slots > 0 || len(w.Holders) > 0 || w.mutex != nil {
		return w, false
	}
	return Wait{Reason: WaitHeld, Slots: 1, Wants: w.Wants, HostSlots: 1}, true
}

// Holder is the run that has had the host longest, nil when that isn't known.
func (w Wait) Holder() *LockInfo { return longest(w.Holders) }

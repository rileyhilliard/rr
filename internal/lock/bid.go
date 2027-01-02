package lock

// A run that wants a host: what it asks for, and what it waits for when it can't
// have it.

import (
	stderrors "errors"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// bid is a run that wants a host, and how it wants it.
type bid struct {
	conn      *host.Connection
	info      *LockInfo // the run. Started is set when it gets the host
	slots     int       // it shares a host that has this many; 0 when it needs all of it
	exclusive bool      // it needs all of it because it asked to, not because the host has one slot
	idleOnly  bool      // it wants the host only if nobody has it
	ticket    *Ticket   // its place in line; nil when it hasn't joined
	warn      func(msg string)

	dir string // what it claims of its directory, as the host resolved that last; "" when it couldn't
}

// newBid is a bid for conn's host by info's run.
func newBid(conn *host.Connection, info *LockInfo, options *acquireOptions) *bid {
	b := &bid{conn: conn, info: info, exclusive: options.whole, idleOnly: options.idleOnly, warn: options.warnFunc}
	if slots := conn.Host.SlotCount(); slots > 1 && !options.whole {
		b.slots = slots
	}
	return b
}

// shares reports whether the run is content with a share of the host.
func (b *bid) shares() bool { return b.slots > 1 }

func (b *bid) request() request {
	return request{
		slots: b.slots, dir: b.dir, dirHash: dirHash(b.info.Dir),
		resuming: b.ticket.resuming(),
		ticket:   b.ticket.place(), noPlace: b.ticket.refused(),
		idleOnly: b.idleOnly,
	}
}

// judge decides whether the run may take the host as state shows it, and if not,
// what it waits for.
func (b *bid) judge(state *hostState) (ok bool, wait Wait) {
	r := b.request()
	ok, why := state.admit(r)
	if ok {
		return true, Wait{}
	}
	if why == WaitExclusive && !b.exclusive {
		why = WaitSlotsValue // it only needs the whole host because its config says slots: 1
	}
	return false, b.waitFor(state, why)
}

// waitFor is what the run waits for when it was refused for why.
func (b *bid) waitFor(state *hostState, why WaitReason) Wait {
	wait := state.waitFor(b.request(), why)
	wait.HostSlots = b.conn.Host.SlotCount()
	return wait
}

// waitDespite is what the run waits for, where that was wait until the host failed
// to clear away a run that's gone. It returns failure when waiting doesn't help.
func (b *bid) waitDespite(failure error, state *hostState, wait Wait) (Wait, error) {
	if held, ok := stderrors.AsType[*mutexHeldError](failure); ok {
		return b.waitForMutex(state, held), nil
	}
	if _, isBusy := stderrors.AsType[*busyError](failure); isBusy || !errors.IsCode(failure, errors.ErrLockFailed) {
		return wait, nil // another command was at it, or the connection is the problem
	}
	return wait, failure
}

// waitForMutex is what the run waits for when held doesn't let it change the lock.
func (b *bid) waitForMutex(state *hostState, held *mutexHeldError) Wait {
	wait := b.waitFor(state, WaitLockBusy)
	wait.mutex = held
	return wait
}

// waitForBusy is what the run waits for when a command didn't get to change or read
// the lock because of busy.
func (b *bid) waitForBusy(busy *busyError) Wait {
	wait := b.waitFor(&hostState{}, WaitLockBusy)
	wait.busy = busy
	return wait
}

// queuedRun is what the run's ticket says.
func (b *bid) queuedRun(resuming bool) QueuedRun {
	run := newQueuedRun(b.info.Command, b.info.Dir, resuming)
	run.Slots, run.RealDir = b.slots, b.dir
	if run.RealDir == "" {
		run.RealDir = claimedDir(b.conn, b.info.Dir)
	}
	if run.RealDir == "" {
		run.RealDir = "~" // the login directory. Without any, the ticket would pass for an older rr's
	}
	return run
}

package lock

// A run's slots on a shared host: which it has, taking another or giving one
// back while it runs, and what the runs in line need from it.

import (
	"context"
	"fmt"
	"slices"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// Slot returns the lowest slot this run has on the host, from 0, and how many
// slots the host has meanwhile. A run that has the host to itself, or no lock,
// has slot 0 of 1. After Release it's what the run had last.
func (l *Lock) Slot() (index, count int) {
	if l == nil {
		return 0, 1
	}
	l.placeMu.Lock()
	defer l.placeMu.Unlock()
	if l.capacity == 0 || len(l.slots) == 0 {
		return 0, 1
	}
	return l.slots[0], l.capacity
}

// Shared reports whether other runs may use the host at the same time.
func (l *Lock) Shared() bool {
	if l == nil {
		return false
	}
	_, shared := l.place()
	return shared
}

// place is where the run's files are on the host, and whether that's on a shared
// one.
func (l *Lock) place() (dir string, shared bool) {
	l.placeMu.Lock()
	defer l.placeMu.Unlock()
	return l.Dir, l.capacity > 0
}

// AddSlot takes another slot of a shared host for this run. ok is false when
// none is free, runs in line want them, or the host isn't shared. The slot is
// this run's until DropSlot or Release.
//
// It can run beside the run's commands, and beside other calls. It returns an
// ErrLock error when the run has lost the host, an ErrSSH error when a command
// can't run there or the host killed it, and an ErrLockFailed error when the host
// can't change the lock. After an error the run doesn't have the slot, though
// after an ErrSSH error it can stay taken until Release.
func (l *Lock) AddSlot(ctx context.Context) (slot int, ok bool, err error) {
	if !l.Shared() || !host.HasClient(l.conn) {
		return 0, false, nil
	}
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	if l.released {
		return 0, false, nil
	}
	a := l.askBeside(ctx)
	state, err := a.readHostState(l.cfg, l.Info.Dir, nil, true)
	if err != nil {
		return 0, false, err
	}
	self, holder, held := l.findIn(state, l.Info)
	if !held {
		l.setLost(nil)
		return 0, false, notHolderError(l.conn.Name)
	}
	if state.freeSlots() == 0 || state.othersWait(self) {
		return 0, false, nil
	}
	slot, ok, err = a.addSlot(l.cfg, l.Dir, holder)
	if wasKilled(err) {
		err = unknownSlotError(l.conn.Name, err)
	}
	if ok {
		l.placeMu.Lock()
		defer l.placeMu.Unlock()
		l.slots = append(l.slots, slot)
		slices.Sort(l.slots)
	}
	return slot, ok, err
}

// DropSlot gives back one of several slots. The last one goes with Release. It
// does nothing when the host isn't shared, or for a slot the run doesn't have.
//
// It can run beside the run's commands, and beside other calls. It returns an
// ErrLock error when the run has lost the host, an ErrLockFailed error when the
// host can't give the slot back or it's the last one, and an ErrSSH error when a
// command can't run there or the host killed it. In that last case the run mustn't
// use the slot any more either: the host may have carried it out, or still do so.
func (l *Lock) DropSlot(ctx context.Context, slot int) error {
	if !l.Shared() || !host.HasClient(l.conn) {
		return nil
	}
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	if l.released {
		return nil
	}
	a := l.askBeside(ctx)
	holder, held, err := l.stillOurs(a)
	if err != nil {
		return err
	}
	if !held {
		l.setLost(nil)
		return notHolderError(l.conn.Name)
	}
	err = a.dropSlot(l.cfg, l.Dir, holder, slot)
	if wasKilled(err) { // the second time does no harm, and mostly tells
		err = a.dropSlot(l.cfg, l.Dir, holder, slot)
		if errors.IsCode(err, errors.ErrLockFailed) { // it says nothing about the first time
			err = unknownSlotError(l.conn.Name, err)
		}
	}
	if !errors.IsCode(err, errors.ErrLockFailed) {
		l.placeMu.Lock()
		defer l.placeMu.Unlock()
		l.slots = slices.DeleteFunc(l.slots, func(s int) bool { return s == slot })
	}
	return err
}

// unknownSlotError is for a slot that may be this run's or not, because of cause.
func unknownSlotError(hostName string, cause error) error {
	return errors.WrapWithCode(cause, errors.ErrSSH,
		fmt.Sprintf("Couldn't tell whether a slot on %s changed hands: the host killed the command", hostName),
		"The run goes on without that slot. If it keeps happening, the host may be out of memory.")
}

// Demand asks what the runs in line for the host need from this one. For a run
// that has the host to itself it's DemandHost when Yield would let others in. A
// run that has lost the host gets DemandHost too: Yield then waits for it.
//
// It can run beside the run's commands, and beside other calls. It returns an
// ErrSSH error when the command can't run on the host, and an ErrLockFailed
// error when the host can't read the lock.
func (l *Lock) Demand(ctx context.Context) (Demand, error) {
	if l == nil || !host.HasClient(l.conn) || l.Info == nil {
		return DemandNone, nil
	}
	l.infoMu.Lock()
	info, released := *l.Info, l.released
	l.infoMu.Unlock()
	if released {
		return DemandNone, nil
	}
	state, err := l.askBeside(ctx).look(l.cfg, l.bidAgain(&info))
	if err != nil {
		return DemandNone, err
	}
	self, _, held := l.findIn(state, &info)
	if !held {
		return DemandHost, nil
	}
	return state.demand(self), nil
}

// bidAgain is a bid for the host, as info's run, that wants it the way l has it.
func (l *Lock) bidAgain(info *LockInfo) *bid {
	return newBid(l.conn, info, &acquireOptions{whole: l.exclusive, warnFunc: l.warn})
}

// findIn looks for l's run, which is info's, among those that have the host in
// state. self is the run as the rules for the line see it, holder its info.json.
// held is false when it has lost the host.
func (l *Lock) findIn(state *hostState, info *LockInfo) (self request, holder []byte, held bool) {
	isOurs := func(other *LockInfo) bool { return other != nil && sameHolder(info, other) }
	dir, shared := l.place()
	if !shared {
		current, err := ParseLockInfo(state.holder)
		if state.kind != lockWhole || err != nil || !isOurs(current) {
			return request{}, nil, false
		}
		return request{dir: state.dir, dirHash: dirHash(info.Dir)}, state.holder, true
	}
	for i := range state.runs {
		run := &state.runs[i]
		if run.key == runKey(dir) && !run.retired && isOurs(run.info) {
			return request{slots: state.capacity, dir: run.dir, dirHash: dirHash(info.Dir)}, run.raw, true
		}
	}
	return request{}, nil, false
}

// othersWait reports whether a run in line counts, other than those of self's
// own directory. They have to wait for self in any case.
func (s *hostState) othersWait(self request) bool {
	own := self.asTicket()
	return slices.ContainsFunc(s.counted(), func(t ticketState) bool { return !t.sameDir(own) })
}

// askAtWork asks the host about this run's own record while the run uses the host.
// On a shared host several of its commands can be running on the connection, and
// one that's slow to answer this mustn't end them (see askBeside). Release still
// closes the connection then: no command is left by that time.
func (l *Lock) askAtWork() *asker {
	if l.Shared() {
		return l.askBeside(context.Background())
	}
	return background(l.conn)
}

// askBeside asks the host on a connection that may be running commands of the
// user's at the same time. A question that isn't answered in time is given up
// by itself. Elsewhere that closes the connection, which would end those
// commands.
func (l *Lock) askBeside(ctx context.Context) *asker {
	return &asker{ctx: ctx, conn: &host.Connection{
		Name: l.conn.Name, Alias: l.conn.Alias, Host: l.conn.Host, IsLocal: l.conn.IsLocal,
		Client: keptOpen{l.conn.Client},
	}}
}

// keptOpen is a client that stays open when it's closed.
type keptOpen struct{ sshutil.SSHClient }

func (keptOpen) Close() error { return nil }

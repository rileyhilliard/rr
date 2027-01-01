package parallel

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// This file is how a host with its lock held gets slots for more lanes, and gives
// them back when nothing runs in them or other runs wait for one.

// askTheLine finds out what runs in line need, and gives them what it can: a
// slot, or the whole host once the lanes have ended.
func (s *shift) askTheLine(ctx context.Context) {
	s.lineSeen, s.subtaskEnded = time.Now(), false
	demand, err := s.host.hostLock.Demand(ctx)
	if err != nil {
		s.trouble(ctx, "see which runs wait", err)
		return
	}
	switch {
	case demand == lock.DemandHost:
		s.letLanesEnd()
	case demand == lock.DemandSlot && len(s.free) > 0 && len(s.free)+len(s.lanes) > 1:
		s.dropSlot(ctx, s.free[len(s.free)-1])
	case demand == lock.DemandSlot && len(s.lanes) == 0:
		s.letLanesEnd() // the only slot goes with the lock
	}
}

// addSlot asks the host for another slot. It gets none while runs in line want
// it.
func (s *shift) addSlot(ctx context.Context) {
	slot, ok, err := s.host.hostLock.AddSlot(ctx)
	switch {
	case err != nil:
		s.fixedSlots = true
		s.trouble(ctx, "take another slot", err)
	case ok:
		s.addFree(slot)
	default:
		s.slotRefused = time.Now()
	}
}

func (s *shift) addFree(slot int) {
	s.free = append(s.free, slot)
	slices.Sort(s.free)
}

// dropIdleSlots gives back every slot without a lane. Lanes are at work, so the
// run keeps at least one.
func (s *shift) dropIdleSlots(ctx context.Context) {
	for len(s.free) > 0 && !s.fixedSlots {
		s.dropSlot(ctx, s.free[0])
	}
}

// dropSlot gives back a free slot. When the host refuses, the run keeps it. When
// it doesn't answer, the slot may be another run's already, so no lane uses it
// again.
func (s *shift) dropSlot(ctx context.Context, slot int) {
	err := s.host.hostLock.DropSlot(ctx, slot)
	if !errors.IsCode(err, errors.ErrLockFailed) {
		s.free = slices.DeleteFunc(s.free, func(f int) bool { return f == slot })
	}
	if err != nil {
		s.fixedSlots = true
		s.trouble(ctx, "give back a slot", err)
	}
}

// trouble deals with a failed request about the lock that no subtask depends on.
// A host that another run took over is given up once the lanes have ended. One
// that can't be reached leaves the run. Otherwise the run goes on with the slots
// it has, and says so once.
func (s *shift) trouble(ctx context.Context, action string, err error) {
	w := s.host
	switch {
	case ctx.Err() != nil: // the stop made it fail
	case errors.IsCode(err, errors.ErrLock):
		s.letLanesEnd()
	case stderrors.Is(err, sshutil.ErrNoAnswer):
		s.leave(ctx, err)
	default:
		if lost := w.checkConnection(); lost != nil {
			s.leave(ctx, lost)
			return
		}
		if s.warned {
			return
		}
		s.warned = true
		w.reportLockWarning(fmt.Sprintf("Warning: couldn't %s on %s: %s", action, w.hostName, errorMessage(err)))
	}
}

// leave takes the host out of the run while its lanes finish.
func (s *shift) leave(ctx context.Context, cause error) {
	s.putBackHeld()
	s.host.leaveUnavailable(ctx, LockFailed, cause)
	s.left = true
}

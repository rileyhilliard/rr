package parallel

import "time"

// This file decides what a host with its lock held does next. These are only
// rules: shift.go looks at the host and carries them out.

// maxLanes lanes need up to this many commands at the same moment, so what a host
// asks about its slots is spaced out. The intervals are vars so tests can shorten
// them.
var (
	// lineInterval is how often a host looks at the line of other runs while its
	// lanes are busy. A run that needs the host empty then gets in after the
	// current subtasks, and none starts in between.
	lineInterval = 5 * time.Second
	// slotRetryInterval is how long a host waits before it asks for another slot
	// again after it got none, or gives one back again after that failed.
	slotRetryInterval = 2 * time.Second
)

// idleSlotTime is how long a slot has to have nothing to run before the host
// gives it back. Something often turns up right after a subtask ended, and then
// the host would have to ask for a slot again.
const idleSlotTime = 50 * time.Millisecond

// move is what a host does next.
type move int

const (
	waitForChange move = iota // nothing to do until something changes
	leaveRun                  // the host is done with the run
	giveUpLock                // nothing to run with the lock held this way
	yieldHost                 // let waiting runs have the host, if there are any, and take it back
	askTheLine                // find out what waiting runs need
	takeSubtask               // start the next subtask in a free slot
	addSlot                   // ask the host for another slot
	dropIdleSlots             // give back the slots nothing runs in
)

// situation is all that matters for a host's next move.
type situation struct {
	outlook   outlook // mustWait also while the next subtask waits for the lanes to end
	lanes     int     // subtasks that run or are being pulled
	maxLanes  int
	freeSlots int // slots this run has and doesn't use

	stopped      bool // the run ended, or the host left it
	lockGone     bool // the lock was given up already
	makeWay      bool // another run needs the host empty, or has it already
	subtaskEnded bool // one ended since the host last looked at the line

	lineDue bool // it's time to look at the line again
	slotDue bool // another slot may be asked for
	idleDue bool // a slot has been free with nothing to run in it for long enough
}

// next decides the host's move. Setup, yielding and giving up the lock need all
// lanes to have ended, and nothing new starts while one of those is due.
func (s situation) next() move {
	if s.lanes == 0 {
		return s.nextWhenQuiet()
	}
	switch {
	case s.stopped, s.makeWay:
		return waitForChange
	case s.lineDue:
		return askTheLine
	case s.outlook != workNow && s.idleDue:
		return dropIdleSlots
	case s.outlook != workNow, s.lanes >= s.maxLanes:
		return waitForChange
	case s.freeSlots > 0 && s.subtaskEnded:
		return askTheLine
	case s.freeSlots > 0:
		return takeSubtask
	case s.slotDue:
		return addSlot
	}
	return waitForChange
}

// nextWhenQuiet is next for a host without a lane at work. It never waits: the
// host is either of use now or goes to other runs.
func (s situation) nextWhenQuiet() move {
	switch {
	case s.stopped:
		return leaveRun
	case s.lockGone:
		return giveUpLock
	case s.outlook != workNow:
		return giveUpLock
	case s.makeWay:
		return yieldHost
	case s.subtaskEnded && s.freeSlots == 1:
		return yieldHost // it asks the line itself, and there's no slot to spare
	case s.subtaskEnded:
		return askTheLine
	}
	return takeSubtask
}

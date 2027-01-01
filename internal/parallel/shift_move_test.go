package parallel

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// What a host with its lock held does next. Each row changes one thing about a
// host that could start another subtask right away.
func TestNextMove(t *testing.T) {
	busy := situation{outlook: workNow, lanes: 2, maxLanes: 4, freeSlots: 1}
	quiet := situation{outlook: workNow, maxLanes: 4, freeSlots: 1}
	tests := []struct {
		name   string
		start  situation
		change func(s *situation)
		want   move
	}{
		{"work and a free slot", busy, func(s *situation) {}, takeSubtask},
		{"every lane is in use", busy, func(s *situation) { s.maxLanes = 2 }, waitForChange},
		{"no slot, and one may be asked for", busy, func(s *situation) { s.freeSlots, s.slotDue = 0, true }, addSlot},
		{"no slot, and none to be had for now", busy, func(s *situation) { s.freeSlots = 0 }, waitForChange},
		{"a subtask ended", busy, func(s *situation) { s.subtaskEnded = true }, askTheLine},
		{"a subtask ended and its slot is gone", busy, func(s *situation) { s.freeSlots, s.subtaskEnded, s.slotDue = 0, true, true }, addSlot},
		{"it's time to look at the line", busy, func(s *situation) { s.freeSlots, s.lineDue = 0, true }, askTheLine},
		{"another run needs the host", busy, func(s *situation) { s.makeWay, s.lineDue = true, true }, waitForChange},
		{"the run ended", busy, func(s *situation) { s.stopped, s.lineDue = true, true }, waitForChange},
		{"a subtask waits for its setup", busy, func(s *situation) { s.holdsTask, s.subtaskEnded = true, true }, waitForChange},
		{"a slot is free for a moment", busy, func(s *situation) { s.outlook = mustWait }, waitForChange},
		{"a slot is free for longer", busy, func(s *situation) { s.outlook, s.idleDue = mustWait, true }, dropIdleSlots},

		{"quiet: work", quiet, func(s *situation) {}, takeSubtask},
		{"quiet: no work", quiet, func(s *situation) { s.outlook = mustWait }, giveUpLock},
		{"quiet: work for the lock held the other way", quiet, func(s *situation) { s.outlook = otherHold }, giveUpLock},
		{"quiet: the last subtask ended", quiet, func(s *situation) { s.outlook, s.subtaskEnded = nothingLeft, true }, giveUpLock},
		{"quiet: a subtask ended in the only slot", quiet, func(s *situation) { s.subtaskEnded = true }, yieldHost},
		{"quiet: a subtask ended and there are slots to spare", quiet, func(s *situation) { s.freeSlots, s.subtaskEnded = 2, true }, askTheLine},
		{"quiet: another run needs the host", quiet, func(s *situation) { s.freeSlots, s.makeWay = 3, true }, yieldHost},
		{"quiet: another run needs the host, and no work", quiet, func(s *situation) { s.makeWay, s.outlook = true, mustWait }, giveUpLock},
		{"quiet: the setup can run", quiet, func(s *situation) { s.holdsTask, s.outlook = true, mustWait }, startHeld},
		{"quiet: the line goes before the setup", quiet, func(s *situation) { s.holdsTask, s.subtaskEnded = true, true }, askTheLine},
		{"quiet: the run ended", quiet, func(s *situation) { s.stopped, s.holdsTask = true, true }, leaveRun},
		{"quiet: the lock is gone", quiet, func(s *situation) { s.lockGone = true }, giveUpLock},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			at := tt.start
			tt.change(&at)
			assert.Equal(t, tt.want, at.next())
		})
	}
}

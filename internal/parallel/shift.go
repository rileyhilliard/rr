package parallel

import (
	"context"
	stderrors "errors"
	"slices"
	"strings"
	"time"

	rrexec "github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/require"
)

// This file is what a host does while it has its lock: it hands subtasks to
// lanes, and sets up and lets other runs in between them. Which of these comes
// next is decided in shift_move.go, and how it gets and gives back slots is in
// shift_slots.go.

// shift is the time from when a host gets its lock until it gives it up. Only
// the host's own goroutine uses it. Lanes run in goroutines of their own and
// send one report each, so nothing here needs a lock.
type shift struct {
	host     *hostWorker
	lanes    []*lane // at work, in the order they started
	reports  chan laneReport
	free     []int // slots this run has and no lane uses, lowest first
	slots    int   // how many the host has while this run is there
	maxLanes int

	left         bool // the host left the run
	lockGone     bool // a wait to get the lock back ended without it
	makeWay      bool // see situation
	subtaskEnded bool
	fixedSlots   bool   // the host may count this run's slots differently, so no more are added or given back unasked
	warned       bool   // about trouble with the lock that the run goes on without
	named        string // the subtasks that the lock names

	lineSeen    time.Time // when the line was last looked at
	slotRefused time.Time // when the host last gave no other slot, zero for never
	dropRefused time.Time // when it last didn't take one back, zero for never
	idleSince   time.Time // since when a free slot has had nothing to run, zero when none has
}

// newShift is for a host that just got its lock.
func newShift(w *hostWorker) *shift {
	s := &shift{host: w, reports: make(chan laneReport, maxLanes), lineSeen: time.Now()}
	s.countSlots()
	return s
}

// countSlots starts over with the one slot that came with the lock.
func (s *shift) countSlots() {
	first, count := s.host.hostLock.Slot()
	s.free, s.slots, s.maxLanes = []int{first}, count, min(count, maxLanes)
}

// runTasks runs subtasks on the locked host until there's none it may take now
// with its lock held as it is, and lets other runs in between them. It returns
// false when the host is done with the run. No lane is left when it returns.
func (w *hostWorker) runTasks(ctx context.Context) bool {
	s := newShift(w)
	for {
		// Before looking, so that no change after it is missed.
		changed := w.orchestrator.schedule.changes()
		now, wakeAt := s.look(ctx, time.Now())
		switch now.next() {
		case waitForChange:
			s.wait(ctx, now, changed, wakeAt)
		case leaveRun:
			return false
		case giveUpLock:
			return true
		case yieldHost:
			s.yield(ctx)
		case askTheLine:
			s.askTheLine(ctx)
		case takeSubtask:
			s.takeNext(ctx)
		case addSlot:
			s.addSlot(ctx)
		case dropIdleSlots:
			s.dropIdleSlots(ctx)
		}
	}
}

// look takes stock for the next move. wakeAt is when something falls due without
// any change, zero for never.
func (s *shift) look(ctx context.Context, now time.Time) (at situation, wakeAt time.Time) {
	schedule, hostName := s.host.orchestrator.schedule, s.host.hostName
	at = situation{
		outlook:      s.lookAhead(),
		lanes:        len(s.lanes),
		maxLanes:     s.maxLanes,
		freeSlots:    len(s.free),
		stopped:      s.left || ctx.Err() != nil,
		lockGone:     s.lockGone,
		makeWay:      s.makeWay,
		subtaskEnded: s.subtaskEnded,
	}
	if at.outlook == workNow || len(s.free) == 0 {
		s.idleSince = time.Time{}
	} else if s.idleSince.IsZero() {
		s.idleSince = now
	}
	if at.stopped || at.makeWay || !s.host.hostLock.Shared() {
		return at, time.Time{} // it only waits for its lanes
	}

	isDue := func(t time.Time) bool {
		if !now.Before(t) {
			return true
		}
		if wakeAt.IsZero() || t.Before(wakeAt) {
			wakeAt = t
		}
		return false
	}
	if len(s.free) > 0 || schedule.hasPending(hostName, s.host.hold) {
		at.lineDue = isDue(s.lineSeen.Add(lineInterval))
	}
	if s.fixedSlots {
		return at, wakeAt
	}
	if at.outlook == workNow && len(s.free) == 0 && len(s.lanes) < s.maxLanes {
		at.slotDue = s.slotRefused.IsZero() || isDue(s.slotRefused.Add(slotRetryInterval))
	}
	if !s.idleSince.IsZero() {
		at.idleDue = isDue(s.idleSince.Add(idleSlotTime)) && isDue(s.dropRefused.Add(slotRetryInterval))
	}
	return at, wakeAt
}

// lookAhead is what the host can expect from the schedule. It's mustWait when the
// next subtask can't start beside the lanes at work. Nothing behind that one
// starts either, or it could wait for as long as there are others. It stays
// pending meanwhile: another host may take it, and this one then goes on with
// what comes after it.
func (s *shift) lookAhead() outlook {
	w := s.host
	expected := w.orchestrator.schedule.outlookFor(w.hostName, w.hold)
	if expected != workNow {
		return expected
	}
	if next, ok := w.orchestrator.schedule.nextUp(w.hostName, w.hold); ok && !s.canStart(next) {
		return mustWait
	}
	return workNow
}

// canStart reports whether a subtask can start now. One that needs a setup has to
// wait for the lanes to end: a setup changes the directory that they work in.
func (s *shift) canStart(task TaskInfo) bool {
	return len(s.lanes) == 0 || !s.host.setups.needed(s.host.orchestrator.config.Setup, task)
}

// wait blocks until a lane ends, the schedule or ctx changes, or wakeAt.
func (s *shift) wait(ctx context.Context, at situation, changed <-chan struct{}, wakeAt time.Time) {
	stop := ctx.Done()
	if at.stopped {
		stop = nil // it knows
	} else {
		s.nameRunning(ctx)
		s.host.orchestrator.warnKeptApart()
		if s.host.orchestrator.schedule.leavesTaskToUnusedHost(s.host.hostName) {
			s.host.orchestrator.startSpares(ctx)
		}
	}
	var wake <-chan time.Time
	if !wakeAt.IsZero() {
		wake = time.After(time.Until(wakeAt))
	}
	select {
	case report := <-s.reports:
		s.laneEnded(ctx, report)
	case <-stop:
	case <-changed:
	case <-wake:
	}
}

// laneEnded takes back the slot of a lane that's done.
func (s *shift) laneEnded(ctx context.Context, report laneReport) {
	s.lanes = slices.DeleteFunc(s.lanes, func(l *lane) bool { return l == report.lane })
	s.addFree(report.lane.slot.Index)
	s.subtaskEnded = true
	if report.refused != nil {
		reason, _ := lockRefusal(report.refused)
		s.host.leaveWithTask(ctx, report.lane.task, reason, report.refused)
		s.left = true
		return
	}
	if report.lockLost {
		s.letLanesEnd()
	}
}

// letLanesEnd keeps anything new from starting until the host has been given to
// other runs.
func (s *shift) letLanesEnd() {
	s.makeWay = true
}

// yield lets other runs have the host in between, if any wait for it. No lane is
// at work.
func (s *shift) yield(ctx context.Context) {
	yielded, err := s.host.letOthersIn(ctx)
	s.makeWay, s.subtaskEnded, s.lineSeen = false, false, time.Now()
	switch {
	case stderrors.Is(err, errNothingLeft):
		s.lockGone = true
	case err != nil:
		s.host.leaveUnlocked(ctx, err)
		s.left = true
	case yielded:
		s.countSlots()
		s.fixedSlots, s.slotRefused, s.dropRefused, s.named = false, time.Time{}, time.Time{}, ""
	}
}

// takeNext takes the host's next subtask and starts it.
func (s *shift) takeNext(ctx context.Context) {
	w := s.host
	task := w.orchestrator.schedule.take(w.hostName, w.hold, s.canStart)
	if task == nil {
		return // another host was faster
	}
	s.start(ctx, task)
}

// start gets the host ready for a subtask and gives it a lane.
func (s *shift) start(ctx context.Context, task *scheduledTask) {
	w := s.host
	slot := rrexec.Slot{Index: s.free[0], Count: s.slots}
	s.named = strings.Join(laneNames(s.lanes, task.Name), ", ")
	readyCtx := ctx
	if len(s.lanes) > 0 { // they leave few sessions on the connection for checking tools
		readyCtx = require.OneAtATime(ctx)
	}
	ready, canGoOn := w.getReady(readyCtx, task, s.named, slot)
	if !canGoOn {
		s.left = true
		return
	}
	if !ready {
		s.subtaskEnded = true
		return
	}
	s.free = s.free[1:]
	l := &lane{host: w, task: task, slot: slot}
	s.lanes = append(s.lanes, l)
	w.orchestrator.schedule.started(task)
	go func() { s.reports <- l.run(ctx) }()
}

// nameRunning has the lock name the subtasks that run, after one of them ended
// and no other took its place.
func (s *shift) nameRunning(ctx context.Context) {
	names := strings.Join(laneNames(s.lanes), ", ")
	if names == s.named {
		return
	}
	s.named = names
	if err := s.host.claimHost(names); err != nil {
		s.trouble(ctx, "name the running subtasks", err)
	}
}

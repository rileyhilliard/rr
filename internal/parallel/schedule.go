package parallel

import (
	"slices"
	"sync"
)

// This file decides which task each host runs next. It does no I/O and starts
// no goroutines: workers call in, and wait on changes() when there's nothing
// for them yet.

// schedule owns every task's state for one parallel run: which are pending,
// which are running, and which hosts can't run them and why. A task is always
// in one place, so it can't be lost or run twice at once. It's safe for
// concurrent use.
type schedule struct {
	mu          sync.Mutex
	hosts       []string
	maxRunning  int              // tasks that may run at once, 0 for no limit
	pending     []*scheduledTask // in the order hosts take them, within each group
	running     map[*scheduledTask]struct{}
	down        map[string]hostFault
	faultsSoFar int
	changed     chan struct{}
}

// scheduledTask is a task a worker has in hand. The worker gives it back with
// exactly one of finish, putBack or exclude.
type scheduledTask struct {
	TaskInfo
	excluded map[string]hostFault // hosts that refused this task
}

// hostFault is why a host can't run something. order counts up over the run,
// so the latest of several faults can be told.
type hostFault struct {
	cause error
	order int
}

// strandedTask is a task no host in the run can run any more. cause is the
// latest fault among the hosts it allows, nil when the run has none of them.
type strandedTask struct {
	TaskInfo
	cause error
}

// newSchedule plans tasks over hosts, with at most maxRunning tasks running at
// once across all of them (0 for no limit).
func newSchedule(tasks []TaskInfo, hosts []string, maxRunning int) *schedule {
	pending := make([]*scheduledTask, len(tasks))
	for i := range tasks {
		pending[i] = &scheduledTask{TaskInfo: tasks[i], excluded: make(map[string]hostFault)}
	}
	slices.SortStableFunc(pending, compareStartOrder)
	return &schedule{
		hosts:      hosts,
		maxRunning: maxRunning,
		pending:    pending,
		running:    make(map[*scheduledTask]struct{}),
		down:       make(map[string]hostFault),
		changed:    make(chan struct{}),
	}
}

// compareStartOrder puts tasks with no estimate first, since any of them could
// be the longest, then the longest estimate first.
func compareStartOrder(a, b *scheduledTask) int {
	aUnknown, bUnknown := a.Estimate <= 0, b.Estimate <= 0
	switch {
	case aUnknown && bUnknown:
		return 0
	case aUnknown:
		return -1
	case bUnknown:
		return 1
	case a.Estimate > b.Estimate:
		return -1
	case a.Estimate < b.Estimate:
		return 1
	default:
		return 0
	}
}

// take hands host its next task: one pinned to hosts before one that can run
// anywhere, since other hosts can help with the latter. It returns nil when
// there's nothing the host may start now, which can change (see changes).
func (s *schedule) take(host string) *scheduledTask {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.nextFor(host)
	if next < 0 {
		return nil
	}
	task := s.pending[next]
	s.pending = slices.Delete(s.pending, next, next+1)
	s.running[task] = struct{}{}
	s.announceChange()
	return task
}

// nextFor returns the index in pending of the task host should start now, or
// -1 for none. The caller holds mu.
func (s *schedule) nextFor(host string) int {
	if s.maxRunning > 0 && len(s.running) >= s.maxRunning {
		return -1
	}
	firstUnpinned := -1
	for i, task := range s.pending {
		if !s.canRun(task, host) {
			continue
		}
		if len(task.AllowedHosts) > 0 {
			return i
		}
		if firstUnpinned < 0 {
			firstUnpinned = i
		}
	}
	return firstUnpinned
}

// canRun reports whether host is up, allowed for task and hasn't refused it.
// The caller holds mu.
func (s *schedule) canRun(task *scheduledTask, host string) bool {
	_, isDown := s.down[host]
	_, isExcluded := task.excluded[host]
	return !isDown && !isExcluded && task.AllowsHost(host)
}

// finish records that a taken task has its result and won't run again.
func (s *schedule) finish(task *scheduledTask) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.running, task)
	s.announceChange()
}

// putBack returns a taken task that didn't run to the front of its group. It
// does nothing for a task that isn't running, so one can't be queued twice.
func (s *schedule) putBack(task *scheduledTask) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.requeue(task)
	s.announceChange()
}

// exclude keeps a taken task off host for the rest of the run and puts it
// back for the others. The host still gets other tasks.
func (s *schedule) exclude(task *scheduledTask, host string, cause error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	task.excluded[host] = s.newFault(cause)
	s.requeue(task)
	s.announceChange()
}

// requeue moves a running task to the front of pending, which take reads as
// the front of its group. The caller holds mu.
func (s *schedule) requeue(task *scheduledTask) {
	if _, isRunning := s.running[task]; !isRunning {
		return
	}
	delete(s.running, task)
	s.pending = slices.Insert(s.pending, 0, task)
}

// markDown takes host out of the run because of cause. A task the host has in
// hand stays running until its worker puts it back.
func (s *schedule) markDown(host string, cause error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.down[host] = s.newFault(cause)
	s.announceChange()
}

// newFault numbers a fault after all earlier ones. The caller holds mu.
func (s *schedule) newFault(cause error) hostFault {
	s.faultsSoFar++
	return hostFault{cause: cause, order: s.faultsSoFar}
}

// takeStranded removes and returns the pending tasks no host can run any more,
// so each is reported by exactly one caller. A running task is never among
// them: it's stranded only if it comes back.
func (s *schedule) takeStranded() []strandedTask {
	s.mu.Lock()
	defer s.mu.Unlock()

	var stranded []strandedTask
	s.pending = slices.DeleteFunc(s.pending, func(task *scheduledTask) bool {
		for _, host := range s.hosts {
			if s.canRun(task, host) {
				return false
			}
		}
		stranded = append(stranded, strandedTask{TaskInfo: task.TaskInfo, cause: s.latestCause(task)})
		return true
	})
	if len(stranded) > 0 {
		s.announceChange()
	}
	return stranded
}

// latestCause returns why the last of the hosts task allows became unusable
// for it. The caller holds mu.
func (s *schedule) latestCause(task *scheduledTask) error {
	var latest hostFault
	for _, host := range s.hosts {
		if !task.AllowsHost(host) {
			continue
		}
		for _, fault := range []hostFault{s.down[host], task.excluded[host]} {
			if fault.order > latest.order {
				latest = fault
			}
		}
	}
	return latest.cause
}

// changes returns a channel that's closed on the next change to the schedule.
// Get it before checking for work: a change between the check and the wait
// then still wakes the caller.
func (s *schedule) changes() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

// announceChange wakes everyone waiting on changes. The caller holds mu.
func (s *schedule) announceChange() {
	close(s.changed)
	s.changed = make(chan struct{})
}

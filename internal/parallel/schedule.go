package parallel

import (
	"slices"
	"sync"
	"time"
)

// This file decides which task each host runs next. It does no I/O and starts
// no goroutines: workers call in, and wait on changes() when there's nothing
// for them yet.

// schedule owns every task's state for one parallel run: which are pending,
// which are running, and which hosts can't run them and why. A task is always
// in one place, so it can't be lost or run twice at once. It also decides
// which hosts get a worker. It's safe for concurrent use.
type schedule struct {
	mu          sync.Mutex
	hosts       []string
	maxRunning  int              // tasks that may run at once, 0 for no limit
	pending     []*scheduledTask // in the order hosts take them, within each group
	running     map[*scheduledTask]runningOn
	down        map[string]hostFault
	heldUp      map[string]bool // hosts other runs have for now
	working     map[string]bool // hosts that got a worker, even if it's gone
	faultsSoFar int
	changed     chan struct{}
}

// scheduledTask is a task a worker has in hand. The worker gives it back with
// exactly one of finish, putBack or exclude.
type scheduledTask struct {
	TaskInfo
	excluded map[string]hostFault // hosts that refused this task
}

// runningOn is where a task runs, and since when. since is zero while the host
// still gets ready for it, with a sync or a setup.
type runningOn struct {
	host  string
	since time.Time
}

// hostFault is why a host can't run something. order counts up over the run,
// so the latest of several faults can be told.
type hostFault struct {
	host  string
	cause error
	order int
}

// strandedTask is a task that won't run any more. cause is the latest fault
// among the hosts it allows and host is where it happened. Both are empty when
// no such host had one.
type strandedTask struct {
	TaskInfo
	host  string
	cause error
}

// outlook is what a host can expect from the schedule.
type outlook int

const (
	nothingLeft outlook = iota // no unfinished task may run on the host
	mustWait                   // nothing now, but a task may still come
	workNow                    // take has a task for the host
)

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
		running:    make(map[*scheduledTask]runningOn),
		down:       make(map[string]hostFault),
		heldUp:     make(map[string]bool),
		working:    make(map[string]bool),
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
// anywhere, since other hosts can help with the latter, and of those one it
// should run rather than another host (see planned). It returns nil when
// there's nothing the host may start now, which can change (see changes).
func (s *schedule) take(host string) *scheduledTask {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.nextFor(host)
	if next < 0 || s.atLimit() {
		return nil
	}
	task := s.pending[next]
	s.pending = slices.Delete(s.pending, next, next+1)
	s.running[task] = runningOn{host: host}
	s.announceChange()
	return task
}

// started notes that a taken task's command starts now. What came before isn't
// part of the time a task is expected to take.
func (s *schedule) started(task *scheduledTask) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on, isRunning := s.running[task]; isRunning {
		on.since = time.Now()
		s.running[task] = on
	}
}

// atLimit reports whether as many tasks run as may run at once. The caller
// holds mu.
func (s *schedule) atLimit() bool {
	return s.maxRunning > 0 && len(s.running) >= s.maxRunning
}

// nextFor returns the index in pending of the task host should start next, or
// -1 for none. The caller holds mu.
func (s *schedule) nextFor(host string) int {
	var pinned, unpinned []int
	hostHasPinned := false
	for i, task := range s.pending {
		if len(task.AllowedHosts) > 0 {
			pinned = append(pinned, i)
			hostHasPinned = hostHasPinned || s.canRun(task, host)
		} else {
			unpinned = append(unpinned, i)
		}
	}
	if hostHasPinned {
		return s.planned(host, pinned)
	}
	return s.planned(host, append(pinned, unpinned...))
}

// planned goes through the pending tasks at order, gives each to the host that
// would be done with it first, and returns the first one that falls to host.
// When all of them fall to others, host helps with the one that would be done
// last: it never idles while it can run something, since a faster host can
// still get held up or drop out. It returns -1 when host can run none of them.
// The caller holds mu.
func (s *schedule) planned(host string, order []int) int {
	busyFor := s.busyFor()
	lastDone, lastDoneAt := -1, time.Duration(-1)
	for _, i := range order {
		task := s.pending[i]
		best, doneAt := "", time.Duration(0)
		if s.canRun(task, host) {
			// First, so that host wins a tie.
			best, doneAt = host, task.EstimateOn(host).Duration
		}
		for _, other := range s.hosts {
			if other == host || !s.working[other] || s.heldUp[other] || !s.canRun(task, other) {
				continue
			}
			if at := busyFor[other] + task.EstimateOn(other).Duration; best == "" || at < doneAt {
				best, doneAt = other, at
			}
		}
		if best == "" {
			continue
		}
		if best == host {
			return i
		}
		busyFor[best] = doneAt
		if s.canRun(task, host) && doneAt > lastDoneAt {
			lastDone, lastDoneAt = i, doneAt
		}
	}
	return lastDone
}

// busyFor is how much longer each host's running task should take. The caller
// holds mu.
func (s *schedule) busyFor() map[string]time.Duration {
	left := make(map[string]time.Duration)
	for task, on := range s.running {
		estimate := task.EstimateOn(on.host).Duration
		if !on.since.IsZero() {
			estimate -= time.Since(on.since)
		}
		left[on.host] = max(0, estimate)
	}
	return left
}

// setHeldUp notes whether host waits for other runs to finish with it. No task
// is left to it meanwhile.
func (s *schedule) setHeldUp(host string, heldUp bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heldUp[host] = heldUp
}

// canRun reports whether host is up, allowed for task and hasn't refused it.
// The caller holds mu.
func (s *schedule) canRun(task *scheduledTask, host string) bool {
	_, isDown := s.down[host]
	_, isExcluded := task.excluded[host]
	return !isDown && !isExcluded && task.AllowsHost(host)
}

// nextPending returns the task host would run next if nothing kept it from
// starting one, without taking it. ok is false when no pending task may run
// there.
func (s *schedule) nextPending(host string) (task TaskInfo, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.nextFor(host)
	if next < 0 {
		return TaskInfo{}, false
	}
	return s.pending[next].TaskInfo, true
}

// outlookFor tells host's worker whether to take a task, wait or stop. Once
// it's nothingLeft it stays that way, since hosts only ever lose tasks.
func (s *schedule) outlookFor(host string) outlook {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.nextFor(host) >= 0 {
		if s.atLimit() {
			return mustWait
		}
		return workNow
	}
	for task := range s.running {
		if s.canRun(task, host) {
			return mustWait
		}
	}
	return nothingLeft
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

	task.excluded[host] = s.newFault(host, cause)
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

	s.down[host] = s.newFault(host, cause)
	s.announceChange()
}

// newFault numbers a fault after all earlier ones. The caller holds mu.
func (s *schedule) newFault(host string, cause error) hostFault {
	s.faultsSoFar++
	return hostFault{host: host, cause: cause, order: s.faultsSoFar}
}

// takeStranded removes and returns the pending tasks no host can run any more,
// so each is reported by exactly one caller. A running task is never among
// them: it's stranded only if it comes back.
func (s *schedule) takeStranded() []strandedTask {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.removePending(func(task *scheduledTask) bool {
		return !slices.ContainsFunc(s.hosts, func(host string) bool { return s.canRun(task, host) })
	})
}

// takeUnstarted removes and returns every pending task, for a run that ends
// before they could start.
func (s *schedule) takeUnstarted() []strandedTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removePending(func(*scheduledTask) bool { return true })
}

// removePending removes and returns the pending tasks that match. The caller
// holds mu.
func (s *schedule) removePending(matches func(*scheduledTask) bool) []strandedTask {
	var removed []strandedTask
	s.pending = slices.DeleteFunc(s.pending, func(task *scheduledTask) bool {
		if !matches(task) {
			return false
		}
		fault := s.latestFault(task)
		removed = append(removed, strandedTask{TaskInfo: task.TaskInfo, host: fault.host, cause: fault.cause})
		return true
	})
	if len(removed) > 0 {
		s.announceChange()
	}
	return removed
}

// latestFault returns the fault of the last of the hosts task allows to become
// unusable for it. The caller holds mu.
func (s *schedule) latestFault(task *scheduledTask) hostFault {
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
	return latest
}

// firstWorkers picks the hosts the run starts on: as many as can have a task
// at once, in order, and any others that pinned tasks need. A host no task may
// run on is left alone, since even connecting to it would be for nothing.
func (s *schedule) firstWorkers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	count := min(len(s.hosts), len(s.pending))
	if s.maxRunning > 0 {
		count = min(count, s.maxRunning)
	}
	var first []string
	for _, host := range s.hosts {
		if len(first) < count && s.nextFor(host) >= 0 {
			s.working[host] = true
			first = append(first, host)
		}
	}
	return append(first, s.coverPending()...)
}

// spareWorkers picks the hosts that step in when one with a worker is held up
// or drops something: those a pending task can't do without, or else the next
// unused host that may run a pending task.
func (s *schedule) spareWorkers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if needed := s.coverPending(); len(needed) > 0 {
		return needed
	}
	for _, host := range s.hosts {
		if !s.working[host] && s.nextFor(host) >= 0 {
			s.working[host] = true
			return []string{host}
		}
	}
	return nil
}

// coverPending picks a host for each pending task that no host with a worker
// can run. The caller holds mu.
func (s *schedule) coverPending() []string {
	var picked []string
	for _, task := range s.pending {
		able := slices.DeleteFunc(slices.Clone(s.hosts), func(host string) bool { return !s.canRun(task, host) })
		if len(able) == 0 || slices.ContainsFunc(able, func(host string) bool { return s.working[host] }) {
			continue
		}
		s.working[able[0]] = true
		picked = append(picked, able[0])
	}
	return picked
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

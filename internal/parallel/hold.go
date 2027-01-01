package parallel

import "slices"

// How a host's lock has to be held for the subtasks that run there. A host with
// one slot is always held whole. One with more is held whole for exclusive
// subtasks only, and shared for the others.

// hold is how a host's lock is held, which decides what may run there.
type hold int

const (
	holdWhole  hold = iota // one subtask at a time
	holdShared             // several, up to the host's slots
)

// maxLanes is how many subtasks one host runs at once, however many slots it
// has. They share one SSH connection, and sshd allows 10 sessions on it by
// default. rr needs up to 5 of those itself.
const maxLanes = 5

// holdNeeded is how host's lock has to be held while task runs there.
func (s *schedule) holdNeeded(task *scheduledTask, host string) hold {
	if s.slots[host] > 1 && !task.Exclusive {
		return holdShared
	}
	return holdWhole
}

// lanesOn is how many subtasks host can run at once.
func (s *schedule) lanesOn(host string) int {
	return min(max(1, s.slots[host]), maxLanes)
}

// holdFor tells how to lock host for the task it would run next. ok is false
// when no pending task may run there. By the time the host is locked, other
// hosts may have taken all tasks of that kind: outlookFor then says otherHold.
func (s *schedule) holdFor(host string) (h hold, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.nextFor(host)
	if next < 0 {
		return holdWhole, false
	}
	return s.holdNeeded(s.pending[next], host), true
}

// hasPending reports whether a pending task may run on host while its lock is
// held as h, now or later.
func (s *schedule) hasPending(host string, h hold) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingFor(host, h)
}

// pendingFor is hasPending for a caller that holds mu.
func (s *schedule) pendingFor(host string, h hold) bool {
	return slices.ContainsFunc(s.pending, func(task *scheduledTask) bool {
		return s.canRun(task, host) && s.holdNeeded(task, host) == h
	})
}

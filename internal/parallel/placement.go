package parallel

import (
	"slices"
	"time"
)

// Which of the tasks a host may start it should start, given how long each
// takes on every host. Callers hold the schedule's mu.

// nextFor returns the index in pending of the task host should run next,
// whether or not it could start one now, or -1 for none.
func (s *schedule) nextFor(host string) int {
	return s.nextAmong(host, func(task *scheduledTask) bool { return s.canRun(task, host) })
}

// nextAmong is nextFor among the tasks that fit host. fits is false for each
// task host can't run.
func (s *schedule) nextAmong(host string, fits func(*scheduledTask) bool) int {
	var pinned, unpinned []int
	hostHasPinned := false
	for i, task := range s.pending {
		if len(task.AllowedHosts) > 0 {
			pinned = append(pinned, i)
			hostHasPinned = hostHasPinned || fits(task)
		} else {
			unpinned = append(unpinned, i)
		}
	}
	if hostHasPinned {
		return s.planned(host, fits, pinned)
	}
	return s.planned(host, fits, append(pinned, unpinned...))
}

// planned goes through the pending tasks at order, gives each to the host that
// would be done with it first, and returns the first one that falls to host.
// When all of them fall to others, host helps with the one that would be done
// last: it never idles while something fits it, since a faster host can still
// get held up or drop out. It returns -1 when none fits.
func (s *schedule) planned(host string, fits func(*scheduledTask) bool, order []int) int {
	lanes := s.busyLanes()
	lastDone, lastDoneAt := -1, time.Duration(-1)
	for _, i := range order {
		task := s.pending[i]
		fitsHost := fits(task)
		best, doneAt := "", time.Duration(0)
		if fitsHost {
			// First, so that host wins a tie.
			best, doneAt = host, task.EstimateOn(host).Duration
		}
		for _, other := range s.hosts {
			if other == host || !s.working[other] || s.heldUp[other] || !s.canRun(task, other) {
				continue
			}
			freeAt := lanes[other].freeAt(s.holdNeeded(task, other))
			if at := freeAt + task.EstimateOn(other).Duration; best == "" || at < doneAt {
				best, doneAt = other, at
			}
		}
		if best == "" {
			continue
		}
		if best == host {
			return i
		}
		lanes[best].fill(s.holdNeeded(task, best), doneAt)
		if fitsHost && doneAt > lastDoneAt {
			lastDone, lastDoneAt = i, doneAt
		}
	}
	return lastDone
}

// laneTimes is how much longer each of a host's lanes is busy. Each lane runs
// one subtask at a time.
type laneTimes []time.Duration

// freeAt is when the host can start a task that needs it held as h: once its
// first lane is free, or all of them for the whole host.
func (l laneTimes) freeAt(h hold) time.Duration {
	if h == holdWhole {
		return slices.Max(l)
	}
	return slices.Min(l)
}

// fill gives the host a task that needs it held as h and ends at until.
func (l laneTimes) fill(h hold, until time.Duration) {
	if h == holdWhole {
		for i := range l {
			l[i] = until
		}
		return
	}
	l[slices.Index(l, slices.Min(l))] = until
}

// busyLanes is how much longer each host's running tasks should take.
func (s *schedule) busyLanes() map[string]laneTimes {
	lanes := make(map[string]laneTimes, len(s.hosts))
	for _, host := range s.hosts {
		lanes[host] = make(laneTimes, s.lanesOn(host))
	}
	for task, on := range s.running {
		left := task.EstimateOn(on.host).Duration
		if !on.since.IsZero() {
			left -= time.Since(on.since)
		}
		lanes[on.host].fill(s.holdNeeded(task, on.host), max(0, left))
	}
	return lanes
}

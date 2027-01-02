package parallel

import "slices"

// Whether a host may start a task now, above all one beside those it already
// runs: that takes a free lane, no other host that needs the task more, and
// pull paths that don't get in each other's way. Callers hold the schedule's mu,
// except where a function takes it itself.

// nextToStart returns the index in pending of the task host may start now while
// its lock is held as h, or -1 for none. It notes when only pull paths are in
// the way (see keptApart).
func (s *schedule) nextToStart(host string, h hold) int {
	if s.atLimit() || !s.hasFreeLane(host, h) {
		return -1
	}
	leftToOthers := s.leftToIdleHosts(host)
	fits := func(task *scheduledTask) bool {
		return s.canRun(task, host) && s.holdNeeded(task, host) == h && !leftToOthers(task)
	}
	next := s.nextAmong(host, func(task *scheduledTask) bool { return fits(task) && !s.pullsCollide(task, host) })
	if next < 0 && h == holdShared && s.pullsInTheWay == "" {
		if kept := slices.IndexFunc(s.pending, fits); kept >= 0 {
			s.pullsInTheWay = s.pending[kept].Name
		}
	}
	return next
}

// nextUp returns the task that take would hand host for a lock that's held as h,
// without taking it. ok is false when there's none now.
func (s *schedule) nextUp(host string, h hold) (task TaskInfo, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.nextToStart(host, h)
	if next < 0 {
		return TaskInfo{}, false
	}
	return s.pending[next].TaskInfo, true
}

// leavesTaskToUnusedHost reports whether host has a lane free and leaves a task
// to a host that has no worker. Nobody would start it there.
func (s *schedule) leavesTaskToUnusedHost(host string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.atLimit() || !s.hasFreeLane(host, holdShared) {
		return false
	}
	leftToOthers := s.leftToIdleHosts(host)
	return slices.ContainsFunc(s.pending, func(task *scheduledTask) bool {
		return s.canRun(task, host) && leftToOthers(task) && slices.ContainsFunc(s.hosts, func(other string) bool {
			return !s.working[other] && s.canRun(task, other)
		})
	})
}

// atLimit reports whether as many tasks run as may run at once, over all hosts.
func (s *schedule) atLimit() bool {
	return s.maxRunning > 0 && len(s.running) >= s.maxRunning
}

// hasFreeLane reports whether host may run one more task with its lock held as
// h. A task that needs the whole host runs beside no other.
func (s *schedule) hasFreeLane(host string, h hold) bool {
	busy := 0
	for task, on := range s.running {
		if on.host != host {
			continue
		}
		if h == holdWhole || s.holdNeeded(task, host) == holdWhole {
			return false
		}
		busy++
	}
	return busy < s.lanesOn(host)
}

// runsNothing reports whether host has no running task.
func (s *schedule) runsNothing(host string) bool {
	for _, on := range s.running {
		if on.host == host {
			return false
		}
	}
	return true
}

// pullsInEveryLane reports whether each lane of a host without a running task
// still pulls files. Such a host can't start anything until one of them is done,
// which can take minutes.
func (s *schedule) pullsInEveryLane(host string) bool {
	pulls := 0
	for task, on := range s.pulling {
		if on != host {
			continue
		}
		if s.holdNeeded(task, host) == holdWhole {
			return true
		}
		pulls++
	}
	return pulls >= s.lanesOn(host)
}

// leftToIdleHosts tells which pending tasks host has to leave alone so that
// tasks spread over hosts before they double up. A host with nothing to do
// takes its first task before host gets another one beside those it runs. That
// goes for every host that's up, isn't held up and can start the task now, also
// one without a worker yet.
func (s *schedule) leftToIdleHosts(host string) func(*scheduledTask) bool {
	none := func(*scheduledTask) bool { return false }
	if s.runsNothing(host) {
		return none
	}
	idle := slices.DeleteFunc(slices.Clone(s.hosts), func(other string) bool {
		couldStart := func(task *scheduledTask) bool { return s.couldStart(task, other) }
		return s.heldUp[other] || !s.runsNothing(other) || s.pullsInEveryLane(other) || !slices.ContainsFunc(s.pending, couldStart)
	})
	idleCanRun := func(task *scheduledTask) bool {
		return slices.ContainsFunc(idle, func(other string) bool { return s.couldStart(task, other) })
	}
	forIdle := 0
	for _, task := range s.pending {
		if idleCanRun(task) {
			forIdle++
		}
	}
	firstTasks := min(forIdle, len(idle))
	if s.maxRunning > 0 && s.maxRunning-len(s.running) <= firstTasks {
		return func(*scheduledTask) bool { return true }
	}
	if forIdle > len(idle) {
		return none
	}
	return idleCanRun
}

// couldStart reports whether task may run on host and no pull there is in its way.
func (s *schedule) couldStart(task *scheduledTask, host string) bool {
	return s.canRun(task, host) && !s.pullsCollide(task, host)
}

// mayRunPending reports whether any pending task may run on host.
func (s *schedule) mayRunPending(host string) bool {
	return slices.ContainsFunc(s.pending, func(task *scheduledTask) bool { return s.canRun(task, host) })
}

// pullsCollide reports whether task would write files that another task's pull
// on host fetches, or the other way around. The other task runs there, or ended
// and isn't pulled yet.
func (s *schedule) pullsCollide(task *scheduledTask, host string) bool {
	for other, on := range s.running {
		if on.host == host && pullsOverlap(task.pulls, other.pulls) {
			return true
		}
	}
	for other, pullsFrom := range s.pulling {
		if pullsFrom == host && pullsOverlap(task.pulls, other.pulls) {
			return true
		}
	}
	return false
}

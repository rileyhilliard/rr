package parallel

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
)

// What the schedule does with hosts that have more than one slot.

// mustTakeShared takes the next task of a host whose lock is shared and fails
// the test when there's none.
func mustTakeShared(t *testing.T, s *schedule, host string) *scheduledTask {
	t.Helper()
	task := s.take(host, holdShared, anyTask)
	require.NotNil(t, task, "%s has something to run", host)
	return task
}

// takeAll has each host in turn take all it can, locked as holdFor says, and
// finishes none of it. It returns the tasks each host got.
func takeAll(s *schedule, hosts ...string) map[string][]string {
	got := make(map[string][]string)
	for _, host := range hosts {
		h, _ := s.holdFor(host)
		for task := s.take(host, h, anyTask); task != nil; task = s.take(host, h, anyTask) {
			got[host] = append(got[host], task.Name)
		}
	}
	return got
}

func numberedTasks(count int) []TaskInfo {
	tasks := make([]TaskInfo, count)
	for i := range tasks {
		tasks[i] = TaskInfo{Name: fmt.Sprint(i + 1), Index: i}
	}
	return tasks
}

func exclusiveTask(name string) TaskInfo { return TaskInfo{Name: name, Exclusive: true} }

func pulling(name, src string) TaskInfo {
	return TaskInfo{Name: name, Pull: []config.PullItem{{Src: src}}}
}

func TestScheduleSlots_HowManyTasksAHostGets(t *testing.T) {
	tests := []struct {
		name       string
		slots      map[string]int
		hosts      []string
		tasks      []TaskInfo
		maxRunning int
		want       map[string][]string
	}{
		{"one per slot", map[string]int{"a": 2}, []string{"a"}, numberedTasks(3), 0, map[string][]string{"a": {"1", "2"}}},
		{"one at a time with 1 slot", map[string]int{"a": 1}, []string{"a"}, numberedTasks(3), 0, map[string][]string{"a": {"1"}}},
		{"five with more slots than that", map[string]int{"a": 9}, []string{"a"}, numberedTasks(7), 0, map[string][]string{"a": {"1", "2", "3", "4", "5"}}},

		{"2 tasks go to 2 of 3 hosts", map[string]int{"a": 4, "b": 4, "c": 4}, []string{"a", "b", "c"}, numberedTasks(2), 0,
			map[string][]string{"a": {"1"}, "b": {"2"}}},
		{"3 tasks go to 3 hosts", map[string]int{"a": 4, "b": 4, "c": 4}, []string{"a", "b", "c"}, numberedTasks(3), 0,
			map[string][]string{"a": {"1"}, "b": {"2"}, "c": {"3"}}},
		{"the 4th task doubles up", map[string]int{"a": 4, "b": 4, "c": 4}, []string{"a", "b", "c"}, numberedTasks(4), 0,
			map[string][]string{"a": {"1", "2"}, "b": {"3"}, "c": {"4"}}},
		{"7 tasks leave no host without one", map[string]int{"a": 4, "b": 4, "c": 4}, []string{"a", "b", "c"}, numberedTasks(7), 0,
			map[string][]string{"a": {"1", "2", "3", "4"}, "b": {"5", "6"}, "c": {"7"}}},
		{"a host with 1 slot gets its first task before others double up", map[string]int{"a": 4}, []string{"a", "b"}, numberedTasks(2), 0,
			map[string][]string{"a": {"1"}, "b": {"2"}}},
		{"a task the idle host can't run doubles up", map[string]int{"a": 4, "b": 4}, []string{"a", "b"},
			[]TaskInfo{{Name: "a1", AllowedHosts: []string{"a"}}, {Name: "a2", AllowedHosts: []string{"a"}}, {Name: "any"}}, 0,
			map[string][]string{"a": {"a1", "a2"}, "b": {"any"}}},

		{"max_parallel 2 on a 4-slot host", map[string]int{"a": 4}, []string{"a"}, numberedTasks(4), 2, map[string][]string{"a": {"1", "2"}}},
		{"max_parallel counts over all hosts", map[string]int{"a": 4, "b": 4}, []string{"a", "b"}, numberedTasks(6), 3,
			map[string][]string{"a": {"1", "2"}, "b": {"3"}}},
		{"max_parallel spreads too", map[string]int{"a": 4, "b": 4}, []string{"a", "b"}, numberedTasks(6), 2,
			map[string][]string{"a": {"1"}, "b": {"2"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSchedule(tt.tasks, tt.hosts, tt.maxRunning, tt.slots, "")
			assert.Equal(t, tt.want, takeAll(s, tt.hosts...))
		})
	}
}

// Nothing is left to a host that couldn't start it soon.
func TestScheduleSlots_DoublesUpWhenTheOtherHostIsOutOfReach(t *testing.T) {
	slots := map[string]int{"a": 2, "b": 2}
	lose := map[string]func(s *schedule){
		"held up": func(s *schedule) { s.setHeldUp("b", true) },
		"down":    func(s *schedule) { s.markDown("b", errUnreachable) },
	}
	for name, loseB := range lose {
		t.Run(name, func(t *testing.T) {
			s := newSchedule(numberedTasks(2), []string{"a", "b"}, 0, slots, "")
			mustTakeShared(t, s, "a")
			require.Equal(t, mustWait, s.outlookFor("a", holdShared), "the other task is left to b")

			waiting := s.changes()
			loseB(s)
			assert.True(t, isClosed(waiting), "the lane that waits on a looks again")
			assert.Equal(t, workNow, s.outlookFor("a", holdShared))
			assert.Equal(t, "2", mustTakeShared(t, s, "a").Name)
		})
	}
}

// A host that still pulls can only start a task if it has a lane beside the pulls.
func TestScheduleSlots_LeavesNothingToAHostThatPullsInEveryLane(t *testing.T) {
	tests := []struct {
		name      string
		slots     int // b's
		pulls     int // tasks that ended on b and are pulled
		exclusive bool
		want      outlook
	}{
		{"in its only lane", 1, 1, false, workNow},
		{"in both of two lanes", 2, 2, false, workNow},
		{"with the whole host", 2, 1, true, workNow},
		{"in one of two lanes", 2, 1, false, mustWait},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tasks := numberedTasks(2)
			for i := range tt.pulls {
				report := pulling(fmt.Sprintf("report-%d", i), fmt.Sprintf("report-%d.xml", i))
				report.AllowedHosts, report.Exclusive = []string{"b"}, tt.exclusive
				tasks = append(tasks, report)
			}
			s := newSchedule(tasks, []string{"a", "b"}, 0, map[string]int{"a": 2, "b": tt.slots}, "")
			h, _ := s.holdFor("b")
			var onB []*scheduledTask
			for range tt.pulls {
				task := s.take("b", h, anyTask)
				require.NotNil(t, task)
				require.Contains(t, task.Name, "report")
				onB = append(onB, task)
			}
			mustTakeShared(t, s, "a")

			for _, task := range onB {
				s.finish(task)
			}
			assert.Equal(t, tt.want, s.outlookFor("a", holdShared))
			s.pulled(onB[0])
			assert.Equal(t, mustWait, s.outlookFor("a", holdShared), "b can take the other task now")
		})
	}
}

// A lane is free again once its task ends, whatever the others are doing.
func TestScheduleSlots_FinishedTaskFreesItsLane(t *testing.T) {
	s := newSchedule(numberedTasks(3), []string{"a"}, 0, map[string]int{"a": 2}, "")
	mustTakeShared(t, s, "a")
	second := mustTakeShared(t, s, "a")
	require.Nil(t, s.take("a", holdShared, anyTask))
	require.Equal(t, mustWait, s.outlookFor("a", holdShared))

	s.finish(second)
	assert.Equal(t, "3", mustTakeShared(t, s, "a").Name)
}

func TestScheduleSlots_PutBackWhileAnotherTaskRunsThere(t *testing.T) {
	s := newSchedule(numberedTasks(3), []string{"a"}, 0, map[string]int{"a": 2}, "")
	first := mustTakeShared(t, s, "a")
	second := mustTakeShared(t, s, "a")

	s.putBack(first)
	assert.Equal(t, "1", mustTakeShared(t, s, "a").Name, "it's first in line again")
	assert.Nil(t, s.take("a", holdShared, anyTask), "the second still has its lane")
	s.finish(second)
	assert.Equal(t, "3", mustTakeShared(t, s, "a").Name)
}

// Which hold runs what.

func TestScheduleSlots_ExclusiveTasksRunAlone(t *testing.T) {
	tasks := []TaskInfo{exclusiveTask("bench"), {Name: "lint"}, {Name: "test"}}
	s := newSchedule(tasks, []string{"a"}, 0, map[string]int{"a": 4}, "")
	h, ok := s.holdFor("a")
	require.True(t, ok)
	require.Equal(t, holdWhole, h, "bench is first")

	bench := mustTake(t, s, "a")
	require.Equal(t, "bench", bench.Name)
	assert.Nil(t, s.take("a", holdShared, anyTask), "nothing runs beside it")
	assert.Equal(t, mustWait, s.outlookFor("a", holdShared))
	assert.Nil(t, s.take("a", holdWhole, anyTask), "the rest doesn't need the whole host")
	assert.Equal(t, otherHold, s.outlookFor("a", holdWhole))
	s.finish(bench)

	h, _ = s.holdFor("a")
	assert.Equal(t, holdShared, h)
	assert.Equal(t, map[string][]string{"a": {"lint", "test"}}, takeAll(s, "a"))
}

func TestScheduleSlots_SharedHostGetsNoExclusiveTask(t *testing.T) {
	s := newSchedule([]TaskInfo{{Name: "lint"}, exclusiveTask("bench")}, []string{"a"}, 0, map[string]int{"a": 4}, "")
	lint := mustTakeShared(t, s, "a")
	assert.Nil(t, s.take("a", holdShared, anyTask))
	assert.Equal(t, otherHold, s.outlookFor("a", holdShared))
	assert.Nil(t, s.take("a", holdWhole, anyTask), "lint still runs")

	s.finish(lint)
	assert.Equal(t, "bench", mustTake(t, s, "a").Name)
}

// Each switch costs a place in the host's line and a sync.
func TestScheduleSlots_HostGoesOnWithItsKind(t *testing.T) {
	tasks := []TaskInfo{exclusiveTask("bench-1"), {Name: "lint"}, exclusiveTask("bench-2"), {Name: "test"}}
	for h, want := range map[hold][]string{
		holdWhole:  {"bench-1", "bench-2"},
		holdShared: {"lint", "test"},
	} {
		s := newSchedule(tasks, []string{"a"}, 0, map[string]int{"a": 4}, "")
		for _, name := range want {
			require.Equal(t, workNow, s.outlookFor("a", h))
			task := s.take("a", h, anyTask)
			require.NotNil(t, task)
			assert.Equal(t, name, task.Name)
			s.finish(task)
		}
		assert.Equal(t, otherHold, s.outlookFor("a", h))
	}
}

// With 1 slot there's nothing to share, so exclusive changes nothing.
func TestScheduleSlots_OneSlotHostRunsEverythingInOrder(t *testing.T) {
	tasks := []TaskInfo{{Name: "lint"}, exclusiveTask("bench"), {Name: "test"}}
	s := newSchedule(tasks, []string{"a"}, 0, map[string]int{"a": 1}, "")
	h, ok := s.holdFor("a")
	assert.True(t, ok)
	assert.Equal(t, holdWhole, h)
	assert.Equal(t, otherHold, s.outlookFor("a", holdShared))
	assert.Equal(t, []string{"lint", "bench", "test"}, runAll(s, "a"))

	_, ok = s.holdFor("a")
	assert.False(t, ok, "nothing is left")
	assert.Equal(t, nothingLeft, s.outlookFor("a", holdWhole))
	assert.Equal(t, nothingLeft, s.outlookFor("a", holdShared))
}

func TestScheduleSlots_MixedTasksOnTwoHosts(t *testing.T) {
	tasks := []TaskInfo{exclusiveTask("bench"), {Name: "lint"}, {Name: "test"}, {Name: "docs"}}
	s := newSchedule(tasks, []string{"a", "b"}, 0, map[string]int{"a": 4, "b": 4}, "")
	got := takeAll(s, "a", "b")
	assert.Equal(t, map[string][]string{"a": {"bench"}, "b": {"lint", "test", "docs"}}, got)
	assert.Equal(t, mustWait, s.outlookFor("a", holdWhole), "a task can still come back")
}

// A task that's left to an idle host needs a worker there.
func TestScheduleSlots_LeavesTaskToUnusedHost(t *testing.T) {
	s := newSchedule(numberedTasks(2), []string{"a", "b"}, 0, map[string]int{"a": 4, "b": 4}, "")
	s.working["a"] = true
	mustTakeShared(t, s, "a")
	require.Equal(t, mustWait, s.outlookFor("a", holdShared))
	assert.True(t, s.leavesTaskToUnusedHost("a"))

	s.working["b"] = true
	assert.False(t, s.leavesTaskToUnusedHost("a"), "b's worker will take it")

	limited := newSchedule(numberedTasks(2), []string{"a", "b"}, 1, map[string]int{"a": 4, "b": 4}, "")
	mustTakeShared(t, limited, "a")
	assert.False(t, limited.leavesTaskToUnusedHost("a"), "nobody may start it yet")
}

// Pulls of the same files.

// A host with nothing to do isn't the better one for a task that it can't start
// before a pull there is done.
func TestScheduleSlots_LeavesNothingToAHostThatPullsTheSameFiles(t *testing.T) {
	first, other, second := pulling("shard-1", "report.xml"), TaskInfo{Name: "lint"}, pulling("shard-2", "report.xml")
	s := newSchedule([]TaskInfo{first, other, second}, []string{"a", "b"}, 0, map[string]int{"a": 4, "b": 4}, "")
	ended := mustTakeShared(t, s, "a")
	require.Equal(t, "shard-1", ended.Name)
	require.Equal(t, "lint", mustTakeShared(t, s, "b").Name)

	s.finish(ended)
	assert.Nil(t, s.take("a", holdShared, anyTask), "its own report is still there")
	assert.Equal(t, "shard-2", mustTakeShared(t, s, "b").Name)
}

func TestScheduleSlots_TasksThatPullTheSameFilesStayApart(t *testing.T) {
	tasks := []TaskInfo{pulling("shard-1", "report.xml"), pulling("shard-2", "./report.xml"), pulling("e2e", "e2e.xml"), {Name: "lint"}}
	s := newSchedule(tasks, []string{"a", "b"}, 0, map[string]int{"a": 4}, "")
	s.markDown("b", errUnreachable)
	first := mustTakeShared(t, s, "a")
	require.Equal(t, "shard-1", first.Name)
	assert.Equal(t, "e2e", mustTakeShared(t, s, "a").Name, "it goes before the one that has to wait")
	assert.Equal(t, "lint", mustTakeShared(t, s, "a").Name)
	assert.Empty(t, s.keptApart(), "every free lane had something to run so far")

	assert.Nil(t, s.take("a", holdShared, anyTask))
	assert.Equal(t, mustWait, s.outlookFor("a", holdShared))
	assert.Equal(t, "shard-2", s.keptApart())

	s.finish(first)
	assert.Nil(t, s.take("a", holdShared, anyTask), "its report is still on the host")
	assert.Equal(t, mustWait, s.outlookFor("a", holdShared))

	waiting := s.changes()
	s.pulled(first)
	assert.True(t, isClosed(waiting), "the lane that waits looks again")
	assert.Equal(t, "shard-2", mustTakeShared(t, s, "a").Name)
}

// Each host has its own files.
func TestScheduleSlots_SamePullOnAnotherHostIsFine(t *testing.T) {
	tasks := []TaskInfo{pulling("shard-1", "report.xml"), pulling("shard-2", "report.xml")}
	s := newSchedule(tasks, []string{"a", "b"}, 0, map[string]int{"a": 4, "b": 4}, "")
	assert.Equal(t, map[string][]string{"a": {"shard-1"}, "b": {"shard-2"}}, takeAll(s, "a", "b"))
	assert.Empty(t, s.keptApart())
}

// A task that didn't run has nothing to pull.
func TestScheduleSlots_PutBackFreesItsPullPaths(t *testing.T) {
	tasks := []TaskInfo{pulling("shard-1", "report.xml"), pulling("shard-2", "report.xml")}
	s := newSchedule(tasks, []string{"a", "b"}, 0, map[string]int{"a": 4}, "")
	s.exclude(mustTakeShared(t, s, "a"), "a", errNoTool)
	assert.Equal(t, "shard-2", mustTakeShared(t, s, "a").Name)
}

// The warning is about lanes that stay empty. With 1 slot there are none.
func TestScheduleSlots_OneSlotHostIsNeverKeptApart(t *testing.T) {
	tasks := []TaskInfo{pulling("shard-1", "report.xml"), pulling("shard-2", "report.xml")}
	s := newSchedule(tasks, []string{"a"}, 0, nil, "")
	first := mustTake(t, s, "a")
	assert.Nil(t, s.take("a", holdWhole, anyTask))
	s.finish(first)
	assert.Nil(t, s.take("a", holdWhole, anyTask), "its report is still on the host")
	s.pulled(first)
	assert.Equal(t, "shard-2", mustTake(t, s, "a").Name)
	assert.Empty(t, s.keptApart())
}

// How busy a host with lanes looks to the others.

// a runs a task for 100s, and with lanes another one for 10s beside it. b leaves
// browser to a only if a's first lane is free soon enough.
func TestScheduleSlots_HostIsFreeWhenItsFirstLaneIs(t *testing.T) {
	onA := func(name string, seconds int) TaskInfo {
		task := onHosts(name, map[string]int{"a": seconds})
		task.AllowedHosts = []string{"a"}
		return task
	}
	tests := []struct {
		name      string
		slots     int
		exclusive bool
		want      string
	}{
		{"first lane free at 10s, done with browser at 30s", 2, false, "lint"},
		{"all lanes free at 100s, done with browser at 120s", 2, true, "browser"},
		{"only lane free at 100s, done with browser at 120s", 1, false, "browser"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			browser := onHosts("browser", map[string]int{"a": 20, "b": 60})
			browser.Exclusive = tt.exclusive
			s := newSchedule([]TaskInfo{onA("e2e", 100), onA("unit", 10), browser, onHosts("lint", map[string]int{"a": 50, "b": 55})},
				[]string{"a", "b"}, 0, map[string]int{"a": tt.slots}, "")
			require.Equal(t, []string{"a", "b"}, s.firstWorkers())
			h, _ := s.holdFor("a")
			require.Equal(t, "e2e", s.take("a", h, anyTask).Name)
			if tt.slots > 1 {
				require.Equal(t, "unit", mustTakeShared(t, s, "a").Name)
			}
			assert.Equal(t, tt.want, mustTake(t, s, "b").Name)
		})
	}
}

// Several goroutines per host take and give back tasks at the same time, as
// lanes do. Each waits for changes when it gets nothing, so a change that
// doesn't wake them leaves the test stuck.
func TestScheduleSlots_ConcurrentLanesSettleEachTaskOnce(t *testing.T) {
	const taskCount, slots = 120, 3
	tasks := numberedTasks(taskCount)
	for i := range tasks {
		tasks[i].Pull = []config.PullItem{{Src: fmt.Sprintf("report-%d.xml", i%4)}}
	}
	hosts := []string{"a", "b"}
	s := newSchedule(tasks, hosts, 5, map[string]int{"a": slots, "b": slots}, "")
	seen := &outcomes{perTask: make(map[string]int), running: make(map[string]bool)}

	lane := func(host string) {
		for {
			changed := s.changes()
			task := s.take(host, holdShared, anyTask)
			switch {
			case task != nil:
				seen.started(task.Name)
				time.Sleep(50 * time.Microsecond) // long enough for the lanes' tasks to overlap
				seen.stopped(task.Name)
				s.finish(task)
				seen.settled(task.Name)
				s.pulled(task)
			case s.outlookFor(host, holdShared) == nothingLeft:
				return
			default:
				<-changed
			}
		}
	}
	var lanes sync.WaitGroup
	for _, host := range hosts {
		for range slots + 2 { // more than may run
			lanes.Go(func() { lane(host) })
		}
	}
	allDone := make(chan struct{})
	go func() { lanes.Wait(); close(allDone) }()
	select {
	case <-allDone:
	case <-time.After(20 * time.Second):
		t.Fatalf("lanes are stuck with %d of %d tasks settled", seen.countSettled(), taskCount)
	}

	assert.Len(t, seen.perTask, taskCount)
	for name, times := range seen.perTask {
		assert.Equal(t, 1, times, "%s settled once", name)
	}
	assert.Empty(t, seen.doubled, "no task runs twice at once")
	assert.LessOrEqual(t, seen.mostRunning, 5)
}

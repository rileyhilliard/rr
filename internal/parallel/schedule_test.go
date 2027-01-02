package parallel

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errBusy        = errors.New("lock held")
	errUnreachable = errors.New("no route to host")
	errNoTool      = errors.New("missing tool")
)

// namedTasks returns one unpinned task with no estimate per name.
func namedTasks(names ...string) []TaskInfo {
	tasks := make([]TaskInfo, len(names))
	for i, name := range names {
		tasks[i] = TaskInfo{Name: name, Index: i}
	}
	return tasks
}

// anyTask is what a host tells take when it could start any task.
func anyTask(TaskInfo) bool { return true }

// mustTake takes host's next task and fails the test when there's none.
func mustTake(t *testing.T, s *schedule, host string) *scheduledTask {
	t.Helper()
	task := s.take(host, holdWhole, anyTask)
	require.NotNil(t, task, "%s has something to run", host)
	return task
}

// runAll takes and finishes everything host may run and returns the names in
// the order it got them.
func runAll(s *schedule, host string) []string {
	var names []string
	for task := s.take(host, holdWhole, anyTask); task != nil; task = s.take(host, holdWhole, anyTask) {
		names = append(names, task.Name)
		s.finish(task)
	}
	return names
}

// strandedCauses maps each stranded task's name to its cause.
func strandedCauses(s *schedule) map[string]error {
	causes := make(map[string]error)
	stranded := s.takeStranded()
	for i := range stranded {
		causes[stranded[i].Name] = stranded[i].cause
	}
	return causes
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestSchedule_StartOrder(t *testing.T) {
	onA := []string{"a"}
	tests := []struct {
		name  string
		tasks []TaskInfo
		want  []string
	}{
		{
			name:  "no estimates keeps config order",
			tasks: namedTasks("one", "two", "three"),
			want:  []string{"one", "two", "three"},
		},
		{
			name: "longest estimate first",
			tasks: []TaskInfo{
				{Name: "short", Estimate: time.Second},
				{Name: "long", Estimate: time.Minute},
				{Name: "medium", Estimate: 10 * time.Second},
			},
			want: []string{"long", "medium", "short"},
		},
		{
			name: "unknown estimates before known ones, in config order",
			tasks: []TaskInfo{
				{Name: "long", Estimate: time.Hour},
				{Name: "new-1"},
				{Name: "new-2"},
			},
			want: []string{"new-1", "new-2", "long"},
		},
		{
			name: "equal estimates keep config order",
			tasks: []TaskInfo{
				{Name: "first", Estimate: time.Minute},
				{Name: "second", Estimate: time.Minute},
			},
			want: []string{"first", "second"},
		},
		{
			name: "a short pinned task before long and unknown unpinned ones",
			tasks: []TaskInfo{
				{Name: "long", Estimate: time.Hour},
				{Name: "new"},
				{Name: "pinned-short", Estimate: time.Second, AllowedHosts: onA},
				{Name: "pinned-long", Estimate: time.Minute, AllowedHosts: onA},
				{Name: "pinned-new", AllowedHosts: onA},
			},
			want: []string{"pinned-new", "pinned-long", "pinned-short", "new", "long"},
		},
		{
			name: "tasks pinned elsewhere are left for their host",
			tasks: []TaskInfo{
				{Name: "for-b", AllowedHosts: []string{"b"}},
				{Name: "anywhere"},
			},
			want: []string{"anywhere"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSchedule(tt.tasks, []string{"a", "b"}, 0, nil, "")
			assert.Equal(t, tt.want, runAll(s, "a"))
		})
	}
}

func TestSchedule_MaxRunningCountsTasksOnAllHosts(t *testing.T) {
	s := newSchedule(namedTasks("one", "two", "three"), []string{"a", "b", "c"}, 2, nil, "")
	one := mustTake(t, s, "a")
	mustTake(t, s, "b")
	assert.Nil(t, s.take("c", holdWhole, anyTask), "two tasks already run")

	s.finish(one)
	assert.Equal(t, "three", mustTake(t, s, "c").Name, "a finished task frees its slot for any host")
}

func TestSchedule_PutBackGoesToTheFrontOfItsGroup(t *testing.T) {
	tasks := append(namedTasks("one", "two", "three"),
		TaskInfo{Name: "pinned-1", AllowedHosts: []string{"a", "b"}},
		TaskInfo{Name: "pinned-2", AllowedHosts: []string{"a", "b"}})
	s := newSchedule(tasks, []string{"a", "b"}, 0, map[string]int{"a": 4}, "")
	mustTakeShared(t, s, "a")          // pinned-1
	mustTakeShared(t, s, "a")          // pinned-2
	mustTakeShared(t, s, "a")          // one
	taken := mustTakeShared(t, s, "a") // two
	require.Equal(t, "two", taken.Name)

	s.putBack(taken)
	assert.Equal(t, []string{"two", "three"}, runAll(s, "b"))
}

func TestSchedule_PutBackUnpinnedStaysBehindPinned(t *testing.T) {
	tasks := []TaskInfo{{Name: "anywhere"}, {Name: "for-b", AllowedHosts: []string{"b"}}}
	s := newSchedule(tasks, []string{"a", "b"}, 0, nil, "")
	s.putBack(mustTake(t, s, "a"))
	assert.Equal(t, []string{"for-b", "anywhere"}, runAll(s, "b"))
}

func TestSchedule_PutBackTwiceQueuesOnce(t *testing.T) {
	s := newSchedule(namedTasks("one"), []string{"a"}, 0, nil, "")
	task := mustTake(t, s, "a")
	s.putBack(task)
	s.putBack(task)
	assert.Equal(t, []string{"one"}, runAll(s, "a"))

	s.putBack(task)
	assert.Nil(t, s.take("a", holdWhole, anyTask), "a finished task can't come back")
}

func TestSchedule_ExcludeKeepsOnlyThatTaskOffThatHost(t *testing.T) {
	s := newSchedule(namedTasks("needs-tool", "plain"), []string{"a", "b"}, 1, nil, "")
	s.exclude(mustTake(t, s, "a"), "a", errNoTool)

	assert.Empty(t, strandedCauses(s), "b can still run it")
	assert.Equal(t, []string{"plain"}, runAll(s, "a"))
	assert.Equal(t, []string{"needs-tool"}, runAll(s, "b"))
}

func TestSchedule_DownHostGetsNothing(t *testing.T) {
	s := newSchedule(namedTasks("one", "two"), []string{"a", "b"}, 0, nil, "")
	inHand := mustTake(t, s, "a")
	s.markDown("a", errUnreachable)
	s.putBack(inHand)

	assert.Nil(t, s.take("a", holdWhole, anyTask))
	assert.Empty(t, strandedCauses(s))
	assert.Equal(t, []string{"one", "two"}, runAll(s, "b"))
}

func TestSchedule_StrandedTasksCarryTheLatestCauseAmongTheirHosts(t *testing.T) {
	forA := TaskInfo{Name: "for-a", AllowedHosts: []string{"a"}}
	forB := TaskInfo{Name: "for-b", AllowedHosts: []string{"b"}}
	anywhere := TaskInfo{Name: "anywhere"}
	tests := []struct {
		name  string
		tasks []TaskInfo
		fail  func(t *testing.T, s *schedule)
		want  map[string]error
	}{
		{
			name:  "both hosts down",
			tasks: []TaskInfo{forA, forB, anywhere},
			fail: func(_ *testing.T, s *schedule) {
				s.markDown("a", errUnreachable)
				s.markDown("b", errBusy)
			},
			want: map[string]error{"for-a": errUnreachable, "for-b": errBusy, "anywhere": errBusy},
		},
		{
			name:  "one host down strands only what's pinned to it",
			tasks: []TaskInfo{forA, forB, anywhere},
			fail:  func(_ *testing.T, s *schedule) { s.markDown("a", errUnreachable) },
			want:  map[string]error{"for-a": errUnreachable},
		},
		{
			name:  "refused by the last host left",
			tasks: []TaskInfo{anywhere},
			fail: func(t *testing.T, s *schedule) {
				s.markDown("a", errUnreachable)
				s.exclude(mustTake(t, s, "b"), "b", errNoTool)
			},
			want: map[string]error{"anywhere": errNoTool},
		},
		{
			name:  "the host that refused it goes down later",
			tasks: []TaskInfo{forA},
			fail: func(t *testing.T, s *schedule) {
				s.exclude(mustTake(t, s, "a"), "a", errNoTool)
				s.markDown("a", errUnreachable)
			},
			want: map[string]error{"for-a": errUnreachable},
		},
		{
			name:  "pinned to a host that isn't in the run",
			tasks: []TaskInfo{{Name: "elsewhere", AllowedHosts: []string{"z"}}, anywhere},
			fail:  func(*testing.T, *schedule) {},
			want:  map[string]error{"elsewhere": nil},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSchedule(tt.tasks, []string{"a", "b"}, 0, nil, "")
			tt.fail(t, s)
			assert.Equal(t, tt.want, strandedCauses(s))
			assert.Empty(t, strandedCauses(s), "each is reported once")
		})
	}
}

func TestSchedule_RunningTaskIsStrandedOnlyOnceItComesBack(t *testing.T) {
	s := newSchedule(namedTasks("one"), []string{"a"}, 0, nil, "")
	task := mustTake(t, s, "a")
	s.markDown("a", errUnreachable)
	assert.Empty(t, strandedCauses(s), "it may still finish")

	s.putBack(task)
	assert.Equal(t, map[string]error{"one": errUnreachable}, strandedCauses(s))
}

func TestSchedule_ChangesWakesWaiters(t *testing.T) {
	newPair := func() *schedule { return newSchedule(namedTasks("one", "two"), []string{"a", "b"}, 0, nil, "") }
	changes := map[string]func(s *schedule, inHand *scheduledTask){
		"take":     func(s *schedule, _ *scheduledTask) { s.take("b", holdWhole, anyTask) },
		"finish":   func(s *schedule, inHand *scheduledTask) { s.finish(inHand) },
		"putBack":  func(s *schedule, inHand *scheduledTask) { s.putBack(inHand) },
		"exclude":  func(s *schedule, inHand *scheduledTask) { s.exclude(inHand, "a", errNoTool) },
		"markDown": func(s *schedule, _ *scheduledTask) { s.markDown("a", errBusy) },
		"heldUp":   func(s *schedule, _ *scheduledTask) { s.setHeldUp("b", true) },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			s := newPair()
			inHand := mustTake(t, s, "a")
			before := s.changes()
			require.False(t, isClosed(before))
			change(s, inHand)
			assert.True(t, isClosed(before), "the change wakes a waiter")
			assert.False(t, isClosed(s.changes()), "the next waiter waits for the next change")
		})
	}

	t.Run("takeStranded", func(t *testing.T) {
		s := newPair()
		s.markDown("a", errBusy)
		s.markDown("b", errBusy)
		before := s.changes()
		require.Len(t, s.takeStranded(), 2)
		assert.True(t, isClosed(before))

		before = s.changes()
		assert.Empty(t, s.takeStranded())
		assert.False(t, isClosed(before), "nothing changed")
	})

	t.Run("take with nothing to give", func(t *testing.T) {
		s := newSchedule(nil, []string{"a"}, 0, nil, "")
		before := s.changes()
		assert.Nil(t, s.take("a", holdWhole, anyTask))
		assert.False(t, isClosed(before), "workers that find nothing don't wake each other")
	})
}

// outcomes counts how each task ended and how many ran at once, as concurrent
// workers report them.
type outcomes struct {
	mu          sync.Mutex
	perTask     map[string]int
	running     map[string]bool
	mostRunning int
	doubled     []string
}

func (o *outcomes) started(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.running[name] {
		o.doubled = append(o.doubled, name)
	}
	o.running[name] = true
	o.mostRunning = max(o.mostRunning, len(o.running))
}

func (o *outcomes) stopped(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.running, name)
}

func (o *outcomes) settled(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.perTask[name]++
}

func (o *outcomes) countSettled() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.perTask)
}

// Hosts working through one schedule at the same time, one refusing some tasks
// and two dropping out with a task in hand, settle every task exactly once.
func TestSchedule_ConcurrentHostsSettleEachTaskOnce(t *testing.T) {
	const taskCount, maxRunning = 200, 3
	hosts := []string{"steady", "picky", "drops-early", "drops-late"}
	dropsAfter := map[string]int{"drops-early": 1, "drops-late": 10}

	tasks := make([]TaskInfo, taskCount)
	for i := range tasks {
		tasks[i] = TaskInfo{Name: fmt.Sprintf("task-%d", i), Index: i}
		switch i % 10 {
		case 0:
			tasks[i].AllowedHosts = []string{"drops-early"} // stranded, unless it runs first
		case 1:
			tasks[i].AllowedHosts = []string{"picky", "drops-late"}
		}
	}
	s := newSchedule(tasks, hosts, maxRunning, nil, "")
	seen := &outcomes{perTask: make(map[string]int), running: make(map[string]bool)}

	settleStranded := func() {
		stranded := s.takeStranded()
		for i := range stranded {
			seen.settled(stranded[i].Name)
		}
	}
	work := func(host string) {
		for ran := 0; ; {
			changed := s.changes()
			if seen.countSettled() == taskCount {
				return
			}
			task := s.take(host, holdWhole, anyTask)
			if task == nil {
				<-changed
				continue
			}
			seen.started(task.Name)
			time.Sleep(50 * time.Microsecond) // long enough for the hosts' tasks to overlap
			seen.stopped(task.Name)
			limit, drops := dropsAfter[host]
			switch {
			case drops && ran == limit:
				s.markDown(host, errUnreachable)
				s.putBack(task)
				settleStranded()
				return
			case host == "picky" && task.Index%3 == 0:
				s.exclude(task, host, errNoTool)
				settleStranded()
			default:
				seen.settled(task.Name)
				s.finish(task)
				ran++
			}
		}
	}

	var workers sync.WaitGroup
	for _, host := range hosts {
		workers.Go(func() { work(host) })
	}
	allDone := make(chan struct{})
	go func() { workers.Wait(); close(allDone) }()
	select {
	case <-allDone:
	case <-time.After(20 * time.Second):
		t.Fatalf("workers are stuck with %d of %d tasks settled", seen.countSettled(), taskCount)
	}

	assert.Len(t, seen.perTask, taskCount)
	for name, times := range seen.perTask {
		assert.Equal(t, 1, times, "%s settled once", name)
	}
	assert.Empty(t, seen.doubled, "no task runs twice at once")
	assert.LessOrEqual(t, seen.mostRunning, maxRunning)
}

func TestSchedule_FirstWorkers(t *testing.T) {
	pinnedTo := func(hosts ...string) TaskInfo { return TaskInfo{Name: "pinned", AllowedHosts: hosts} }
	tests := []struct {
		name       string
		tasks      []TaskInfo
		maxRunning int
		want       []string
	}{
		{"no limit uses every host", namedTasks("1", "2", "3", "4"), 0, []string{"a", "b", "c"}},
		{"no more than there are tasks", namedTasks("1", "2"), 0, []string{"a", "b"}},
		{"no more than max_parallel", namedTasks("1", "2", "3", "4"), 2, []string{"a", "b"}},
		{"max_parallel above the host count", namedTasks("1", "2", "3", "4"), 9, []string{"a", "b", "c"}},
		{"a pinned task adds its host", []TaskInfo{{Name: "any"}, pinnedTo("c")}, 1, []string{"a", "c"}},
		{"a host no task may run on is skipped", []TaskInfo{pinnedTo("b"), pinnedTo("b", "c")}, 1, []string{"b"}},
		{"a pin that's covered adds nothing", []TaskInfo{pinnedTo("c", "a")}, 1, []string{"a"}},
		{"a pin on no host of the run adds nothing", []TaskInfo{pinnedTo("z")}, 1, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, newSchedule(tt.tasks, []string{"a", "b", "c"}, tt.maxRunning, nil, "").firstWorkers())
		})
	}
}

func TestSchedule_SpareWorkers(t *testing.T) {
	t.Run("one unused host at a time", func(t *testing.T) {
		s := newSchedule(namedTasks("1", "2"), []string{"a", "b", "c"}, 1, nil, "")
		require.Equal(t, []string{"a"}, s.firstWorkers())
		assert.Equal(t, []string{"b"}, s.spareWorkers())
		assert.Equal(t, []string{"c"}, s.spareWorkers())
		assert.Empty(t, s.spareWorkers())
	})
	t.Run("none when nothing is pending for it", func(t *testing.T) {
		s := newSchedule([]TaskInfo{{Name: "pinned", AllowedHosts: []string{"a"}}}, []string{"a", "b"}, 1, nil, "")
		s.firstWorkers()
		assert.Empty(t, s.spareWorkers())
	})
	t.Run("a task that lost its last worker comes first", func(t *testing.T) {
		s := newSchedule([]TaskInfo{{Name: "any"}, {Name: "pinned", AllowedHosts: []string{"a", "c"}}}, []string{"a", "b", "c"}, 1, nil, "")
		s.firstWorkers()
		s.markDown("a", errUnreachable)
		assert.Equal(t, []string{"b", "c"}, s.spareWorkers())
	})
}

func TestSchedule_OutlookFor(t *testing.T) {
	s := newSchedule(namedTasks("one", "two"), []string{"a", "b"}, 1, nil, "")
	assert.Equal(t, workNow, s.outlookFor("a", holdWhole))

	one := mustTake(t, s, "a")
	assert.Equal(t, mustWait, s.outlookFor("b", holdWhole), "max_parallel is used up")
	next, ok := s.nextPending("b")
	assert.True(t, ok, "it's still pending for b")
	assert.Equal(t, "two", next.Name)
	s.finish(one)

	two := mustTake(t, s, "a")
	assert.Equal(t, mustWait, s.outlookFor("b", holdWhole), "a running task can come back")
	_, ok = s.nextPending("b")
	assert.False(t, ok)
	s.finish(two)
	assert.Equal(t, nothingLeft, s.outlookFor("b", holdWhole))
}

func TestSchedule_TakeUnstartedLeavesRunningTasks(t *testing.T) {
	s := newSchedule(namedTasks("one", "two"), []string{"a"}, 0, nil, "")
	mustTake(t, s, "a")
	s.markDown("a", errBusy)
	unstarted := s.takeUnstarted()
	require.Len(t, unstarted, 1)
	assert.Equal(t, "two", unstarted[0].Name)
	assert.Equal(t, "a", unstarted[0].host)
	assert.Equal(t, errBusy, unstarted[0].cause)
	assert.Empty(t, s.takeUnstarted())
}

// onHosts gives a task the same estimates that runs taking those seconds on
// each host would.
func onHosts(name string, seconds map[string]int) TaskInfo {
	task := TaskInfo{Name: name, HostEstimates: make(map[string]HostEstimate)}
	for host, s := range seconds {
		took := time.Duration(s) * time.Second
		task.HostEstimates[host] = HostEstimate{Duration: took, Samples: 1}
		task.Estimate = max(task.Estimate, took)
	}
	return task
}

// Issue #364: a is much faster at browser, and about the same at lint.
func browserAndLint() []TaskInfo {
	return []TaskInfo{
		onHosts("lint", map[string]int{"a": 10, "b": 12}),
		onHosts("browser", map[string]int{"a": 40, "b": 120}),
	}
}

// startedSchedule is a schedule whose hosts all have a worker.
func startedSchedule(t *testing.T, tasks []TaskInfo, hosts ...string) *schedule {
	t.Helper()
	s := newSchedule(tasks, hosts, 0, nil, "")
	require.Equal(t, hosts, s.firstWorkers())
	return s
}

func TestSchedule_TaskGoesToTheHostThatIsQuickestAtIt(t *testing.T) {
	for _, order := range [][]string{{"a", "b"}, {"b", "a"}} {
		t.Run(order[0]+" asks first", func(t *testing.T) {
			s := startedSchedule(t, browserAndLint(), "b", "a")
			got := make(map[string]string)
			for _, host := range order {
				got[host] = mustTake(t, s, host).Name
			}
			assert.Equal(t, map[string]string{"a": "browser", "b": "lint"}, got)
		})
	}
}

// b leaves browser to a at first, but doesn't idle once nothing else is left.
func TestSchedule_SlowHostStillRunsWhatIsLeft(t *testing.T) {
	s := startedSchedule(t, browserAndLint(), "b", "a")
	assert.Equal(t, []string{"lint", "browser"}, runAll(s, "b"))
}

// With the fast host gone or waiting for its lock, nothing is left to it and
// the longest task goes first again.
func TestSchedule_HostOutOfReachGetsNothingLeftToIt(t *testing.T) {
	tests := map[string]func(s *schedule){
		"unreachable":    func(s *schedule) { s.markDown("a", errUnreachable) },
		"locked":         func(s *schedule) { s.setHeldUp("a", true) },
		"without worker": func(s *schedule) { delete(s.working, "a") },
	}
	for name, lose := range tests {
		t.Run(name, func(t *testing.T) {
			s := startedSchedule(t, browserAndLint(), "b", "a")
			lose(s)
			assert.Equal(t, []string{"browser", "lint"}, runAll(s, "b"))
		})
	}

	t.Run("lock is free again", func(t *testing.T) {
		s := startedSchedule(t, browserAndLint(), "b", "a")
		s.setHeldUp("a", true)
		s.setHeldUp("a", false)
		assert.Equal(t, "lint", mustTake(t, s, "b").Name)
	})
}

func TestSchedule_HostEstimatesKeepToAllowedHosts(t *testing.T) {
	tasks := browserAndLint()
	tasks[1].AllowedHosts = []string{"b"}
	s := startedSchedule(t, tasks, "a", "b")
	assert.Equal(t, "lint", mustTake(t, s, "a").Name)
	assert.Equal(t, "browser", mustTake(t, s, "b").Name)
}

// The fast host's work adds up: with enough of it, the slow one does a share.
func TestSchedule_SlowHostHelpsWhenTheFastOneHasPlenty(t *testing.T) {
	s := startedSchedule(t, []TaskInfo{
		onHosts("one", map[string]int{"a": 40, "b": 60}),
		onHosts("two", map[string]int{"a": 39, "b": 59}),
		onHosts("three", map[string]int{"a": 38, "b": 58}),
	}, "a", "b")
	assert.Equal(t, "one", mustTake(t, s, "a").Name)
	assert.Equal(t, "two", mustTake(t, s, "b").Name, "a would be done with it at 79s")
}

// A host that hasn't run a task counts as average at it.
func TestSchedule_NoSamplesOnAHostUsesTheTaskEstimate(t *testing.T) {
	browser := onHosts("browser", map[string]int{"a": 40})
	browser.Estimate = 90 * time.Second
	assert.Equal(t, HostEstimate{Duration: 40 * time.Second, Samples: 1}, browser.EstimateOn("a"))
	assert.Equal(t, HostEstimate{Duration: 90 * time.Second}, browser.EstimateOn("new"))

	s := startedSchedule(t, []TaskInfo{browser, onHosts("lint", map[string]int{"a": 10})}, "new", "a")
	assert.Equal(t, "lint", mustTake(t, s, "new").Name)
	assert.Equal(t, "browser", mustTake(t, s, "a").Name)
}

// The sync and setup before a task aren't part of its estimate, so they don't
// bring the end of the task any closer.
func TestSchedule_TimeLeftCountsFromTheCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tasks := append(browserAndLint(), onHosts("e2e", map[string]int{"a": 100, "b": 300}))
		s := startedSchedule(t, tasks, "a", "b")
		e2e := mustTake(t, s, "a")
		require.Equal(t, "e2e", e2e.Name)

		time.Sleep(time.Minute) // setup
		s.started(e2e)
		next, _ := s.nextPending("b")
		assert.Equal(t, "browser", next.Name, "a would be done with it at 140s, b at 120s")

		time.Sleep(time.Minute)
		next, _ = s.nextPending("b")
		assert.Equal(t, "lint", next.Name, "a would be done with browser at 80s now")
	})
}

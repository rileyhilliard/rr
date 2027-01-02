package parallel

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
)

// Random sequences of everything a worker can tell the schedule, checked
// against records this test keeps itself.

// fuzzedRun is one schedule with what its hosts have in hand.
type fuzzedRun struct {
	t     *testing.T
	rnd   *rand.Rand
	s     *schedule
	tasks int
	hosts []string
	slots map[string]int
	limit int

	held    map[string]hold
	inHand  map[*scheduledTask]string // running, by host
	pulling map[*scheduledTask]string // ended but not pulled, by host
	settled map[int]int               // times each task got a result, by index
	refused map[string]bool           // "task@host" and hosts that are down
}

func newFuzzedRun(t *testing.T, seed uint64) *fuzzedRun {
	rnd := rand.New(rand.NewPCG(seed, 1))
	r := &fuzzedRun{
		t: t, rnd: rnd, slots: map[string]int{}, tasks: 1 + rnd.IntN(14), limit: rnd.IntN(5),
		held: map[string]hold{}, inHand: map[*scheduledTask]string{}, pulling: map[*scheduledTask]string{},
		settled: map[int]int{}, refused: map[string]bool{},
	}
	for i := range 1 + rnd.IntN(4) {
		host := fmt.Sprintf("host-%d", i)
		r.hosts = append(r.hosts, host)
		r.slots[host] = 1 + rnd.IntN(7)
	}
	tasks := make([]TaskInfo, r.tasks)
	for i := range tasks {
		tasks[i] = TaskInfo{Name: fmt.Sprintf("task-%d", i), Index: i, Exclusive: rnd.IntN(4) == 0}
		if rnd.IntN(3) == 0 {
			tasks[i].AllowedHosts = []string{r.anyHost(), r.anyHost()}
		}
		if rnd.IntN(2) == 0 {
			tasks[i].Pull = []config.PullItem{{Src: fmt.Sprintf("report-%d.xml", rnd.IntN(3))}}
		}
	}
	r.s = newSchedule(tasks, r.hosts, r.limit, r.slots, "")
	r.s.firstWorkers()
	return r
}

func (r *fuzzedRun) anyHost() string { return r.hosts[r.rnd.IntN(len(r.hosts))] }

// anyOf picks one of the tasks, always the same one for the same seed.
func (r *fuzzedRun) anyOf(tasks map[*scheduledTask]string) *scheduledTask {
	if len(tasks) == 0 {
		return nil
	}
	ordered := make([]*scheduledTask, 0, len(tasks))
	for task := range tasks {
		ordered = append(ordered, task)
	}
	slices.SortFunc(ordered, func(a, b *scheduledTask) int { return a.Index - b.Index })
	return ordered[r.rnd.IntN(len(ordered))]
}

// take has host take a task, and relocks it first when it has nothing in hand.
func (r *fuzzedRun) take(host string) bool {
	if !slices.Contains(r.hostsInUse(), host) {
		r.held[host], _ = r.s.holdFor(host)
	}
	saidWorkNow := r.s.outlookFor(host, r.held[host]) == workNow
	task := r.s.take(host, r.held[host], anyTask)
	require.Equal(r.t, saidWorkNow, task != nil, "outlookFor and take agree on %s", host)
	if task == nil {
		return false
	}
	require.NotContains(r.t, r.inHand, task)
	require.Zero(r.t, r.settled[task.Index], "%s already has its result", task.Name)
	require.False(r.t, r.refused[host] || r.refused[task.Name+"@"+host], "%s can't run %s", host, task.Name)
	require.True(r.t, task.AllowsHost(host))
	r.inHand[task] = host
	r.checkHost(host)
	require.True(r.t, r.limit == 0 || len(r.inHand) <= r.limit, "max_parallel")
	return true
}

func (r *fuzzedRun) hostsInUse() []string {
	var hosts []string
	for _, tasks := range []map[*scheduledTask]string{r.inHand, r.pulling} {
		for _, host := range tasks {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// checkHost checks that what host runs may run together.
func (r *fuzzedRun) checkHost(host string) {
	running, exclusive := 0, 0
	pulls := map[string]int{}
	for task, on := range r.inHand {
		if on != host {
			continue
		}
		running++
		if task.Exclusive {
			exclusive++
		}
		for _, item := range task.Pull {
			pulls[item.Src]++
		}
	}
	for task, on := range r.pulling {
		if on == host {
			pulls[task.Pull[0].Src]++
		}
	}
	require.LessOrEqual(r.t, running, min(r.slots[host], 5), "%s has %d slots", host, r.slots[host])
	require.True(r.t, exclusive == 0 || running == 1, "an exclusive task runs alone on %s", host)
	for src, count := range pulls {
		require.Equal(r.t, 1, count, "tasks that pull %s are apart on %s", src, host)
	}
}

func (r *fuzzedRun) finish(task *scheduledTask) {
	r.s.finish(task)
	r.settled[task.Index]++
	if len(task.Pull) > 0 {
		r.pulling[task] = r.inHand[task]
	}
	delete(r.inHand, task)
}

func (r *fuzzedRun) pulled(task *scheduledTask) {
	r.s.pulled(task)
	delete(r.pulling, task)
}

func (r *fuzzedRun) settleStranded() {
	stranded := r.s.takeStranded()
	for i := range stranded {
		r.settled[stranded[i].Index]++
	}
}

// step does one random thing.
func (r *fuzzedRun) step() {
	task, host := r.anyOf(r.inHand), r.anyHost()
	switch n := r.rnd.IntN(100); {
	case n < 50 || task == nil:
		r.take(host)
	case n < 70:
		r.finish(task)
	case n < 80:
		if ended := r.anyOf(r.pulling); ended != nil {
			r.pulled(ended)
		}
	case n < 88:
		r.s.putBack(task)
		delete(r.inHand, task)
	case n < 91:
		r.refused[task.Name+"@"+r.inHand[task]] = true
		r.s.exclude(task, r.inHand[task], errNoTool)
		delete(r.inHand, task)
	case n < 92:
		r.refused[host] = true
		r.s.markDown(host, errUnreachable)
	default:
		r.s.setHeldUp(host, r.rnd.IntN(2) == 0)
	}
	r.settleStranded()
}

// canStart is which hosts take would have a task for, by how they're locked.
func (r *fuzzedRun) canStart() map[string]bool {
	can := map[string]bool{}
	for _, host := range r.hosts {
		for _, h := range []hold{holdWhole, holdShared} {
			can[fmt.Sprint(host, h)] = r.s.outlookFor(host, h) == workNow
		}
	}
	return can
}

// drain runs the rest, with every host available that isn't down.
func (r *fuzzedRun) drain() {
	for _, host := range r.hosts {
		r.s.setHeldUp(host, false)
	}
	for busy := true; busy; {
		busy = false
		for len(r.inHand) > 0 {
			r.finish(r.anyOf(r.inHand))
		}
		for len(r.pulling) > 0 {
			r.pulled(r.anyOf(r.pulling))
		}
		for _, host := range r.hosts {
			for r.take(host) {
				busy = true
			}
		}
	}
}

func TestScheduleSlots_RandomSequencesLoseNothing(t *testing.T) {
	for seed := range uint64(400) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			r := newFuzzedRun(t, seed)
			r.settleStranded()
			for range 60 {
				before, waiting := r.canStart(), r.s.changes()
				r.step()
				for host, can := range r.canStart() {
					require.True(t, !can || before[host] || isClosed(waiting), "%s can start something, so waiting lanes look again", host)
				}
			}
			r.drain()

			for i := range r.tasks {
				require.Equal(t, 1, r.settled[i], "results of task-%d", i)
			}
			for _, host := range r.hosts {
				require.Equal(t, nothingLeft, r.s.outlookFor(host, holdShared))
			}
		})
	}
}

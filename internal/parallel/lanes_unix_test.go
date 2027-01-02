//go:build !windows

package parallel

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	rrexec "github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/lock/script"
	toolcheck "github.com/rileyhilliard/rr/internal/require"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// One run on hosts with several slots, with real commands under a real lock. The
// commands write down when they start and end and in which slot, and the tests
// judge from that.

// slotLog is the file the commands of a test write to.
type slotLog struct {
	t    *testing.T
	file journal
}

func newSlotLog(t *testing.T) slotLog {
	l := slotLog{t: t, file: newJournal(t)}
	require.NoError(t, os.WriteFile(string(l.file), nil, 0o600))
	return l
}

// during is the command that notes its start, runs body and notes its end.
func (l slotLog) during(name, body string) string {
	return fmt.Sprintf(`%s; %s; %s`, l.file.note("start:"+name+":$RR_SLOT/$RR_SLOTS"), body, l.file.note("end:"+name+":$RR_SLOT/$RR_SLOTS"))
}

// started is a command that waits until count commands have started.
func (l slotLog) started(count int) string {
	return fmt.Sprintf(`until [ "$(grep -c ^start: '%s')" -ge %d ]; do sleep 0.02; done`, string(l.file), count)
}

// wrote is a command that waits until something wrote word.
func (l slotLog) wrote(word string) string {
	return fmt.Sprintf(`until grep -q '^%s' '%s'; do sleep 0.02; done`, word, string(l.file))
}

// hasWritten is wrote for the test itself.
func (l slotLog) hasWritten(word string) func() bool {
	return func() bool {
		data, err := os.ReadFile(string(l.file))
		return err == nil && strings.Contains("\n"+string(data), "\n"+word)
	}
}

// note writes an entry as the commands do.
func (l slotLog) note(kind, name string, slot, slots int) {
	appendTo(l.t, l.file, fmt.Sprintf("%s:%s:%d/%d", kind, name, slot, slots))
}

// slotUse is what the log says about one host.
type slotUse struct {
	most    int                 // the most commands that ran at once
	beside  map[string][]string // for each command, those that ran at the same time as it
	slots   map[string]string   // the slot each had, as slot/slots
	entries []string            // kind:name in order
}

// check reads the log, and fails the test if two commands had the same slot at
// the same time or one didn't end.
func (l slotLog) check() slotUse {
	l.t.Helper()
	use := slotUse{beside: map[string][]string{}, slots: map[string]string{}}
	running := map[string]string{} // slot -> command
	for _, line := range l.file.words(l.t) {
		kind, rest, _ := strings.Cut(line, ":")
		name, slot, _ := strings.Cut(rest, ":")
		use.entries = append(use.entries, kind+":"+name)
		if kind == "end" {
			delete(running, slot)
			continue
		}
		if other, taken := running[slot]; taken {
			assert.Fail(l.t, "two commands in one slot", "%s and %s in %s", other, name, slot)
		}
		for _, other := range running {
			use.beside[other] = append(use.beside[other], name)
			use.beside[name] = append(use.beside[name], other)
		}
		running[slot] = name
		use.slots[name] = slot
		use.most = max(use.most, len(running))
	}
	assert.Empty(l.t, running, "every command ended")
	return use
}

// slotFleet is a fleet whose hosts have several slots.
func slotFleet(t *testing.T, slots int, names ...string) *lockFleet {
	f := newLockFleet(t, time.Hour, names...)
	for _, name := range names {
		f.giveSlots(name, slots)
	}
	return f
}

func TestLanes_SubtasksFillTheSlots(t *testing.T) {
	tests := []struct {
		name        string
		maxParallel int
		atOnce      int
	}{
		{"every slot", 0, 4},
		{"up to max_parallel", 2, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, log := slotFleet(t, 4, "a"), newSlotLog(t)
			var counter syncCounter
			tasks := numberedTasks(8)
			for i := range tasks {
				tasks[i].Command = log.during(tasks[i].Name, log.started(tt.atOnce))
			}
			result := f.run(t.Context(), Config{MaxParallel: tt.maxParallel, SyncOptions: counter.options}, []string{"a"}, tasks...)

			require.Equal(t, 8, result.Passed)
			use := log.check()
			assert.Equal(t, tt.atOnce, use.most)
			for i := range result.TaskResults {
				slot := result.TaskResults[i].Slot
				assert.Equal(t, use.slots[result.TaskResults[i].TaskName], fmt.Sprintf("%d/%d", slot.Index, slot.Count), "the result names the slot")
			}
			assert.Equal(t, 1, counter.syncs["a"])
			assert.False(t, f.isLocked("a"))
		})
	}
}

func TestLanes_SpreadOverHostsFirst(t *testing.T) {
	f, log := slotFleet(t, 4, "a", "b"), newSlotLog(t)
	tasks := numberedTasks(2)
	for i := range tasks {
		tasks[i].Command = log.file.note("start:") + "; " + log.started(2)
	}
	result := f.run(t.Context(), Config{}, []string{"a", "b"}, tasks...)
	hosts := result.HostsUsed
	slices.Sort(hosts)
	assert.Equal(t, []string{"a", "b"}, hosts)
}

// A setup changes the directory that the other subtasks work in, so it waits for
// them, and they for it.
func TestLanes_SetupRunsOnceAndAlone(t *testing.T) {
	f, log := slotFleet(t, 4, "a"), newSlotLog(t)
	const busy = "sleep 0.3"
	web, api := log.during("setup-web", busy), log.during("setup-api", busy)
	result := f.run(t.Context(), Config{Setup: log.during("setup", busy)}, []string{"a"},
		TaskInfo{Name: "web-1", Setup: web, Command: log.during("web-1", busy)},
		TaskInfo{Name: "web-2", Setup: web, Command: log.during("web-2", busy)},
		TaskInfo{Name: "api-1", Setup: api, Command: log.during("api-1", log.started(7))},
		TaskInfo{Name: "api-2", Setup: api, Command: log.during("api-2", log.started(7))})

	require.Equal(t, 4, result.Passed)
	use := log.check()
	for _, setup := range []string{"setup", "setup-web", "setup-api"} {
		assert.Empty(t, use.beside[setup], "%s ran alone", setup)
		ran := slices.DeleteFunc(slices.Clone(use.entries), func(e string) bool { return e != "start:"+setup })
		assert.Len(t, ran, 1, "%s ran once", setup)
	}
	assert.Equal(t, []string{"api-2"}, use.beside["api-1"], "subtasks with the same setup run together")
}

// The run drains the host before it takes it whole, and goes on sharing it after.
func TestLanes_ExclusiveSubtaskRunsAlone(t *testing.T) {
	f, log := slotFleet(t, 4, "a"), newSlotLog(t)
	result := f.run(t.Context(), Config{}, []string{"a"},
		TaskInfo{Name: "one", Command: log.during("one", log.started(3))},
		TaskInfo{Name: "two", Command: log.during("two", log.started(3))},
		TaskInfo{Name: "bench", Command: log.during("bench", "sleep 0.3"), Exclusive: true},
		TaskInfo{Name: "three", Command: log.during("three", log.started(3))})

	require.Equal(t, 4, result.Passed)
	use := log.check()
	assert.Equal(t, 3, use.most)
	assert.Empty(t, use.beside["bench"])
	assert.Equal(t, "0/1", use.slots["bench"])
}

// startsWhenFull queues another run up once the host runs count subtasks.
func (f *lockFleet) startsWhenFull(log slotLog, count int, queue func()) {
	f.when(func() bool {
		data, err := os.ReadFile(string(log.file))
		return err == nil && strings.Count(string(data), "start:") >= count
	}, queue)
}

// A run that needs the host empty gets in after the subtasks that run, although
// this one has more. Those end one after the other, so there's a free slot for
// a while that nothing may start in.
func TestLanes_ExclusiveRunGetsInAfterTheRunningSubtasks(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	tasks := numberedTasks(6)
	tasks[0].Command = log.during("1", log.started(2)+"; "+f.untilQueued("a"))
	tasks[1].Command = log.during("2", log.wrote("end:1")+"; sleep 1")
	for i := 2; i < len(tasks); i++ {
		tasks[i].Command = log.during(tasks[i].Name, "true")
	}
	f.startsWhenFull(log, 2, func() {
		f.queueUpWith("a", t.TempDir(), func(*lock.Lock) {
			log.note("start", "other", 0, 1)
			time.Sleep(200 * time.Millisecond)
			log.note("end", "other", 0, 1)
		}, lock.WithExclusive(true))
	})
	result := f.run(t.Context(), Config{}, []string{"a"}, tasks...)

	require.Equal(t, 6, result.Passed)
	use := log.check()
	assert.Equal(t, []string{"start:1", "start:2", "end:1", "end:2", "start:other", "end:other"}, sortedStarts(use.entries[:6]))
	assert.Equal(t, []string{"a"}, f.yields)
	assert.False(t, f.isLocked("a"))
}

// sortedStarts puts the first two entries, which can come in either order, in one.
func sortedStarts(entries []string) []string {
	slices.Sort(entries[:2])
	return entries
}

// A run that's content with a slot gets one while this run goes on in the rest.
func TestLanes_SharingRunGetsASlot(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	tasks := numberedTasks(8)
	for i := range tasks {
		tasks[i].Command = log.during(tasks[i].Name, "sleep 0.2")
	}
	for i := range 2 {
		tasks[i].Command = log.during(tasks[i].Name, f.untilQueued("a"))
	}
	f.startsWhenFull(log, 2, func() {
		f.queueUpWith("a", t.TempDir(), func(held *lock.Lock) {
			slot, slots := held.Slot()
			log.note("start", "other", slot, slots)
			f.until("the run goes on beside it", log.hasWritten("end:5"))
			log.note("end", "other", slot, slots)
		})
	})
	result := f.run(t.Context(), Config{}, []string{"a"}, tasks...)

	require.Equal(t, 8, result.Passed)
	use := log.check()
	assert.Equal(t, 2, use.most, "never more than the host has slots")
	assert.NotEmpty(t, use.beside["other"])
	assert.Empty(t, f.yields, "the run kept its other slot")
}

// The commands that take another slot and give one back.
const (
	takesASlot    = "add_slot"
	givesBackSlot = "drop_slot"
)

// lostAnswerClient carries out every command, but the answers to those with this
// name get lost, except the first few.
type lostAnswerClient struct {
	sshutil.SSHClient
	name     string
	answered *atomic.Int32 // how many of them are still answered
}

func (c lostAnswerClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	stdout, stderr, exitCode, err = c.SSHClient.Exec(cmd)
	if sshtesting.LockCommand(cmd) == c.name && c.answered.Add(-1) < 0 {
		return nil, nil, -1, stderrors.New("the session ended early")
	}
	return stdout, stderr, exitCode, err
}

// losesAnswers makes the answers of a host to commands with this name get
// lost, after the first answered ones.
func (f *lockFleet) losesAnswers(name, command string, answered int32) {
	left := &atomic.Int32{}
	left.Store(answered)
	f.wrap[name] = func(inner sshutil.SSHClient) sshutil.SSHClient { return lostAnswerClient{inner, command, left} }
}

// busyMutexClient is a host where others are changing the lock when the first
// command with this name comes.
type busyMutexClient struct {
	sshutil.SSHClient
	name string
	met  *atomic.Bool
}

func (c busyMutexClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	if sshtesting.LockCommand(cmd) == c.name && !c.met.Swap(true) {
		return nil, nil, script.ExitBusy, nil
	}
	return c.SSHClient.Exec(cmd)
}

// setIntervals changes how often a host looks at the line, and how soon it asks
// about a slot again, until the test ends.
func setIntervals(t *testing.T, line, slotRetry time.Duration) {
	oldLine, oldRetry := lineInterval, slotRetryInterval
	lineInterval, slotRetryInterval = line, slotRetry
	t.Cleanup(func() { lineInterval, slotRetryInterval = oldLine, oldRetry })
}

// A host whose lock others are changing at the moment is asked again.
func TestLanes_BusyMutexOnlyPutsASlotOff(t *testing.T) {
	tests := []struct {
		name  string
		part  string
		first func(f *lockFleet, log slotLog) string // what the first subtask waits for
		long  func(log slotLog) string               // what the second one waits for
	}{
		{"taking one", takesASlot,
			func(_ *lockFleet, log slotLog) string { return log.started(2) },
			func(log slotLog) string { return log.started(2) + "; " + log.wrote("start:other") }},
		{"giving one back", givesBackSlot,
			func(f *lockFleet, log slotLog) string { return log.started(2) + "; " + f.untilQueued("a") },
			func(log slotLog) string { return log.wrote("start:other") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setIntervals(t, time.Hour, 50*time.Millisecond)
			f, log := slotFleet(t, 2, "a"), newSlotLog(t)
			met := &atomic.Bool{}
			f.wrap["a"] = func(inner sshutil.SSHClient) sshutil.SSHClient { return busyMutexClient{inner, tt.part, met} }
			f.startsWhenFull(log, 2, func() {
				f.queueUp("a", t.TempDir(), func() { log.note("start", "other", 9, 9); log.note("end", "other", 9, 9) })
			})
			result := f.run(t.Context(), Config{}, []string{"a"},
				TaskInfo{Name: "first", Command: log.during("first", tt.first(f, log))},
				TaskInfo{Name: "long", Command: log.during("long", tt.long(log))})

			require.Equal(t, 2, result.Passed)
			log.check()
			assert.True(t, met.Load())
			assert.Equal(t, 1, f.warningCount)
			assert.Contains(t, f.warnings["a"], "another run has been changing the lock")
		})
	}
}

// slowAnswerClient is a host that takes this long to answer a command of this name.
type slowAnswerClient struct {
	sshutil.SSHClient
	name string
	by   time.Duration
}

func (c slowAnswerClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	if sshtesting.LockCommand(cmd) == c.name {
		time.Sleep(c.by)
	}
	return c.SSHClient.Exec(cmd)
}

// A run that only ever asked who waits would start nothing more, and not notice
// when a subtask ends.
func TestLanes_HostAnswersMoreSlowlyThanItIsAsked(t *testing.T) {
	setIntervals(t, 20*time.Millisecond, 20*time.Millisecond)
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	f.wrap["a"] = func(inner sshutil.SSHClient) sshutil.SSHClient {
		return slowAnswerClient{inner, "read_state", 100 * time.Millisecond}
	}
	tasks := numberedTasks(3)
	tasks[0].Command = log.during("1", log.started(2))
	tasks[1].Command = log.during("2", "true")
	tasks[2].Command = log.during("3", "true")
	result := f.run(t.Context(), Config{}, []string{"a"}, tasks...)

	require.Equal(t, 3, result.Passed)
	assert.Contains(t, log.check().beside["1"], "2")
}

// A run that can't tell which slots it has still gives others the one it doesn't
// use. Here it doesn't know that it got the third.
func TestLanes_UnusedSlotGoesToAWaitingRunWhenAnotherIsUnknown(t *testing.T) {
	setIntervals(t, 50*time.Millisecond, 50*time.Millisecond)
	f, log := slotFleet(t, 3, "a"), newSlotLog(t)
	f.losesAnswers("a", takesASlot, 1)
	f.when(log.hasWritten("end:3"), func() {
		f.queueUp("a", t.TempDir(), func() { log.note("start", "other", 9, 9); log.note("end", "other", 9, 9) })
	})
	tasks := numberedTasks(3)
	tookTheThird := fmt.Sprintf(`until ls '%s'/runs/*/slot.2; do sleep 0.02; done >/dev/null 2>&1`, f.lockDir("a"))
	tasks[0].Command = log.during("1", log.started(2)+"; "+tookTheThird)
	tasks[1].Command = log.during("2", log.wrote("start:other"))
	tasks[2].Command = log.during("3", "true")
	result := f.run(t.Context(), Config{}, []string{"a"}, tasks...)

	require.Equal(t, 3, result.Passed)
	assert.Contains(t, f.warnings["a"], "couldn't take another slot on a")
	assert.NotContains(t, log.check().beside["1"], "3", "the unknown slot isn't used")
	assert.False(t, f.isLocked("a"))
}

// A slot that may be another run's by now gets no more subtasks.
func TestLanes_SlotThatMayBeGoneIsLeftAlone(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	f.losesAnswers("a", givesBackSlot, 0)
	tasks := numberedTasks(6)
	for i := range tasks {
		tasks[i].Command = log.during(tasks[i].Name, "sleep 0.2")
	}
	for i := range 2 {
		tasks[i].Command = log.during(tasks[i].Name, f.untilQueued("a"))
	}
	f.startsWhenFull(log, 2, func() {
		f.queueUpWith("a", t.TempDir(), func(held *lock.Lock) {
			slot, slots := held.Slot()
			log.note("start", "other", slot, slots)
			f.until("the run goes on beside it", log.hasWritten("end:4"))
			log.note("end", "other", slot, slots)
		})
	})
	result := f.run(t.Context(), Config{}, []string{"a"}, tasks...)

	require.Equal(t, 6, result.Passed)
	assert.NotEmpty(t, log.check().beside["other"])
}

// The slot of a subtask that ended isn't kept when nothing is left to run in it.
func TestLanes_IdleSlotGoesToAnotherRun(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	f.startsWhenFull(log, 2, func() {
		f.queueUp("a", t.TempDir(), func() { log.note("start", "other", 9, 9); log.note("end", "other", 9, 9) })
	})
	result := f.run(t.Context(), Config{}, []string{"a"},
		TaskInfo{Name: "quick", Command: log.during("quick", log.started(2)+"; "+f.untilQueued("a"))},
		TaskInfo{Name: "long", Command: log.during("long", log.wrote("start:other"))})
	require.Equal(t, 2, result.Passed)
	log.check()
}

// Each subtask's files are pulled before another one that writes them starts, and
// in its slot, so nothing else starts there either.
func TestLanes_PullsOfTheSameFilesStayApart(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	f.projectRoot = f.hosts["a"].Dir
	report := filepath.Join(f.projectRoot, "report.txt")
	require.NoError(t, os.Symlink(".", filepath.Join(f.projectRoot, "latest")))
	require.NoError(t, os.MkdirAll(filepath.Join(f.projectRoot, "out", "sub"), 0o755))
	require.NoError(t, os.Symlink("out/sub", filepath.Join(f.projectRoot, "deep")))
	tasks := []TaskInfo{pulling("one", "report.txt"), pulling("two", "./report.txt"), pulling("three", "latest/report.txt"), pulling("four", "lat*/report.txt"), pulling("five", "deep/../report.txt"), {Name: "lint"}}
	for i := range tasks {
		body := "sleep 0.1"
		if len(tasks[i].Pull) > 0 {
			body = "echo " + tasks[i].Name + " > report.txt; sleep 0.1"
		}
		tasks[i].Command = log.during(tasks[i].Name, body)
	}
	pulled := map[string]string{}
	var warnings []string
	result := f.run(t.Context(), Config{
		AfterTask: func(_ context.Context, task TaskInfo, result TaskResult) {
			if len(task.Pull) == 0 {
				return
			}
			log.note("start", "pull-"+task.Name, result.Slot.Index, result.Slot.Count)
			time.Sleep(200 * time.Millisecond)
			content, err := os.ReadFile(report)
			assert.NoError(t, err)
			pulled[task.Name] = strings.TrimSpace(string(content)) // one at a time, which -race checks too
			log.note("end", "pull-"+task.Name, result.Slot.Index, result.Slot.Count)
		},
		OnPullsOverlap: func(task, msg string) { warnings = append(warnings, task+": "+msg) },
	}, []string{"a"}, tasks...)

	require.Equal(t, 6, result.Passed)
	assert.Equal(t, map[string]string{"one": "one", "two": "two", "three": "three", "four": "four", "five": "five"}, pulled)
	assert.NotEmpty(t, log.check().beside["lint"], "a subtask without a pull runs beside them")
	assert.Equal(t, []string{"two: two can't run beside another subtask on its host, because its pull: could fetch the same files. " +
		"Give each subtask paths of its own to run them together. Shards can have {shard} in the path."}, warnings, "said once per run")
}

// A slot stays taken for other runs until the files of its subtask are here.
func TestLanes_SlotIsKeptForThePull(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	otherHost := f.hosts["a"]
	otherHost.Dir = t.TempDir()
	other, err := f.connect(t.Context(), "a", otherHost)
	require.NoError(t, err)
	result := f.run(t.Context(), Config{
		AfterTask: func(_ context.Context, task TaskInfo, _ TaskResult) {
			if task.Name != "report" {
				return
			}
			held, err := lock.TryAcquire(other, f.lockCfg, "other run")
			if !assert.ErrorIs(t, err, lock.ErrLocked) {
				assert.NoError(t, held.Release())
			}
			appendTo(t, log.file, "tried")
		},
	}, []string{"a"},
		TaskInfo{Name: "report", Pull: []config.PullItem{{Src: "report.txt"}}, Command: log.during("report", log.started(2))},
		TaskInfo{Name: "long", Command: log.wrote("start:report") + "; " + log.during("long", log.wrote("tried"))})
	assert.Equal(t, 2, result.Passed)
}

func TestLanes_PullsOfDifferentFilesRunTogether(t *testing.T) {
	f, log := slotFleet(t, 3, "a"), newSlotLog(t)
	tasks := []TaskInfo{pulling("one", "report-1.xml"), pulling("two", "report-2.xml"), pulling("three", "report-3.xml")}
	for i := range tasks {
		tasks[i].Command = log.during(tasks[i].Name, log.started(3))
	}
	result := f.run(t.Context(), Config{
		AfterTask:      func(context.Context, TaskInfo, TaskResult) {},
		OnPullsOverlap: func(task, _ string) { t.Errorf("%s was kept apart", task) },
	}, []string{"a"}, tasks...)
	assert.Equal(t, 3, result.Passed)
	assert.Equal(t, 3, log.check().most)
}

// What ends the run stops every lane, and the host is free once the run returns.
func TestLanes_EveryLaneStops(t *testing.T) {
	tests := []struct {
		name      string
		first     string // the first of 4 subtasks that run at once
		cfg       Config
		interrupt bool
		code      string
		stopped   bool
	}{
		{"fail-fast", "exit 3", Config{FailFast: true}, false, errors.ErrExec, false},
		{"Ctrl+C", "exec sleep 60", Config{}, true, errors.ErrInterrupted, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, log := slotFleet(t, 4, "a"), newSlotLog(t)
			pids := newJournal(t)
			tasks := numberedTasks(6)
			for i := range tasks {
				body := "exec sleep 60"
				if i == 0 {
					body = tt.first
				}
				tasks[i].Command = pids.note("$$") + "; " + log.file.note("start:") + "; " + log.started(4) + "; " + body
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.interrupt {
				f.startsWhenFull(log, 4, cancel)
			}
			result := f.run(ctx, tt.cfg, []string{"a"}, tasks...)

			assert.Equal(t, tt.stopped, result.Stopped)
			ran := 0
			for i := range result.TaskResults {
				r := &result.TaskResults[i]
				if r.Ran && r.Error != nil {
					assert.True(t, errors.IsCode(r.Error, tt.code), "%s: %v", r.TaskName, r.Error)
				}
				if r.Ran {
					ran++
				}
			}
			assert.Equal(t, 4, ran, "nothing starts after the stop")
			for _, pid := range pids.words(t) {
				id, err := strconv.Atoi(pid)
				require.NoError(t, err)
				assert.ErrorIs(t, syscall.Kill(id, 0), syscall.ESRCH, "%s still runs", pid)
			}
			assert.False(t, f.isLocked("a"))
		})
	}
}

// Another run can take the host over while several subtasks run there. Each of
// them may have shared it, and the rest run once this run has the host again.
func TestLanes_LostLockCountsForEveryLane(t *testing.T) {
	f, log := slotFleet(t, 3, "a"), newSlotLog(t)
	tasks := numberedTasks(4)
	for i := range tasks {
		tasks[i].Command = log.during(tasks[i].Name, log.wrote("unlocked"))
	}
	f.startsWhenFull(log, 3, func() {
		assert.NoError(t, os.RemoveAll(f.lockDir("a"))) // as rr unlock does
		appendTo(t, log.file, "unlocked")
	})
	result := f.run(t.Context(), Config{}, []string{"a"}, tasks...)

	assert.Equal(t, 4, result.Passed)
	lost := []string{}
	for i := range result.TaskResults {
		if result.TaskResults[i].LockLost {
			lost = append(lost, result.TaskResults[i].TaskName)
		}
	}
	slices.Sort(lost)
	assert.Equal(t, []string{"1", "2", "3"}, lost)
	assert.Equal(t, "4@a", ranOn(result)[3])
	assert.Empty(t, f.handed, "the host stays in the run")
	assert.False(t, f.isLocked("a"))
}

// takenOverClient is a host that refuses commands because another run has it now.
type takenOverClient struct {
	sshutil.SSHClient
	started chan struct{} // gets a value for each command that got here
	refuse  chan struct{} // closed once they're refused
}

func (c *takenOverClient) ExecStreamContext(context.Context, string, io.Writer, io.Writer) (int, error) {
	c.started <- struct{}{}
	<-c.refuse
	return -1, lock.LostError("a")
}

// Each subtask that never ran goes to another host once, and the host that lost
// them is reported once.
func TestLanes_EveryRefusedSubtaskMovesOn(t *testing.T) {
	f := slotFleet(t, 3, "a")
	f.roots["b"], f.hosts["b"] = t.TempDir(), host.NewLocalHostConnection("b", f.hosts["a"]).Host
	f.giveSlots("b", 1)
	client := &takenOverClient{started: make(chan struct{}, 3), refuse: make(chan struct{})}
	f.wrap["a"] = func(inner sshutil.SSHClient) sshutil.SSHClient {
		client.SSHClient = inner
		return client
	}
	f.dialing["b"] = func() { f.until("a leaves", f.requeued("a")) }
	f.when(func() bool { return len(client.started) == 3 }, func() { close(client.refuse) })
	tasks := numberedTasks(4)
	for i := range tasks {
		tasks[i].Command = "true"
	}
	result := f.run(t.Context(), Config{}, []string{"a", "b"}, tasks...)

	assert.Equal(t, []string{"1@b", "2@b", "3@b", "4@b"}, ranOn(result))
	assert.Len(t, f.handed, 1, "a is reported once: %v", f.handed)
	assert.Equal(t, map[string]RequeueReason{"a": LockLost}, f.reasons)
}

// rr ps and waiting runs see everything that runs there.
func TestLanes_LockNamesEveryRunningSubtask(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	named := func() []string {
		files, _ := filepath.Glob(filepath.Join(f.lockDir("a"), "runs", "*", "info.json"))
		var names []string
		for _, file := range files {
			data, _ := os.ReadFile(file)
			if info, err := lock.ParseLockInfo(data); err == nil {
				names = append(names, info.Command)
			}
		}
		return names
	}
	f.when(func() bool { return slices.Equal(named(), []string{"lint, test"}) }, func() { appendTo(t, log.file, "both") })
	f.when(func() bool { return log.hasWritten("both")() && slices.Equal(named(), []string{"test"}) }, func() { appendTo(t, log.file, "rest") })
	result := f.run(t.Context(), Config{}, []string{"a"},
		TaskInfo{Name: "lint", Command: log.wrote("both")},
		TaskInfo{Name: "test", Command: log.wrote("rest")})
	assert.Equal(t, 2, result.Passed)
}

// lookupCounter notes how many lookups of a tool its host got at once.
type lookupCounter struct {
	sshutil.SSHClient
	running, most *atomic.Int32
}

func (c lookupCounter) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	if strings.Contains(cmd, "command -v") {
		c.most.Store(max(c.most.Load(), c.running.Add(1)))
		defer c.running.Add(-1)
		time.Sleep(50 * time.Millisecond) // long enough for others to come
	}
	return c.SSHClient.Exec(cmd)
}

// Each lookup takes a session on the connection, and the subtasks that run there
// leave few.
func TestLanes_ToolsAreCheckedOneAtATimeBesideOthers(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	var running, most atomic.Int32
	f.wrap["a"] = func(inner sshutil.SSHClient) sshutil.SSHClient { return lookupCounter{inner, &running, &most} }
	result := f.run(t.Context(), Config{CheckTask: func(ctx context.Context, conn *host.Connection, task TaskInfo) error {
		_, err := toolcheck.CheckAll(ctx, conn, task.Require, toolcheck.NewCache())
		return err
	}}, []string{"a"},
		TaskInfo{Name: "first", Command: log.during("first", log.started(2))},
		TaskInfo{Name: "second", Command: log.during("second", log.started(2)), Require: []string{"sh", "ls", "cat", "grep"}})

	require.Equal(t, 2, result.Passed)
	assert.Equal(t, int32(1), most.Load())
}

// Without the lock nobody hands out slots.
func TestLanes_OneAtATimeWithoutTheLock(t *testing.T) {
	f, log := slotFleet(t, 4, "a"), newSlotLog(t)
	f.lockCfg.Enabled = false
	tasks := numberedTasks(3)
	for i := range tasks {
		tasks[i].Command = log.during(tasks[i].Name, "sleep 0.1")
	}
	result := f.run(t.Context(), Config{}, []string{"a"}, tasks...)
	assert.Equal(t, 3, result.Passed)
	assert.Equal(t, 1, log.check().most)
	assert.Equal(t, rrexec.Slot{Index: 0, Count: 1}, result.TaskResults[0].Slot)
}

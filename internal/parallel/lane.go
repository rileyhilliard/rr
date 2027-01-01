package parallel

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	rrexec "github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/lock"
)

// This file is one subtask in one slot of a host: its command, its result and
// its pull. Several lanes of a host run at once, each in its own goroutine. They
// only read the hostWorker, which changes its connection and lock only while no
// lane runs (see shift.go).

// lane is a subtask at work in a slot.
type lane struct {
	host *hostWorker
	task *scheduledTask
	slot rrexec.Slot
}

// laneReport is what a lane tells its host when it's done. The lane uses neither
// its slot nor the host from then on.
type laneReport struct {
	lane     *lane
	refused  error // why the command never ran, so the host still has the task in hand; nil when it has its result
	lockLost bool  // another run got the host meanwhile
}

// run takes a subtask whose host is ready from its command to its result and
// pull. The slot and the pull paths are the lane's until it returns.
func (l *lane) run(ctx context.Context) laneReport {
	w := l.host
	result := w.runCommand(ctx, l.task.TaskInfo, l.slot)
	if _, refused := lockRefusal(result.Error); refused {
		return laneReport{lane: l, refused: result.Error}
	}
	result.LockLost = w.hostLock.Lost()
	if result.LockLost && result.ExitCode != 0 && result.Error == nil {
		result.Error = lock.LostError(w.hostName)
	}
	return laneReport{lane: l, lockLost: w.settle(l.task, result)}
}

// settle gives a task its result and pulls its files. It reports whether another
// run got the host before the files were here.
func (w *hostWorker) settle(task *scheduledTask, result TaskResult) (lockLost bool) {
	o := w.orchestrator
	o.record(result) // before finish, so fail-fast stops the run before another task may start
	o.schedule.finish(task)
	o.afterTask(task.TaskInfo, result) // after finish, so a slow pull doesn't count for max_parallel
	lockLost = result.LockLost
	if len(task.Pull) > 0 && result.Ran && !lockLost && w.hostLock.Lost() {
		o.markLockLost(task.Index) // the files may be another run's
		lockLost = true
	}
	o.schedule.pulled(task)
	return lockLost
}

// newResult returns the result of a task this host has in hand, to be filled
// in. The alias that connected is kept so a later pull goes through it too.
func (w *hostWorker) newResult(task TaskInfo, slot rrexec.Slot) TaskResult {
	return TaskResult{
		TaskName:  task.Name,
		TaskIndex: task.Index,
		Command:   task.Command,
		Host:      w.hostName,
		Alias:     w.conn.Alias,
		Slot:      slot,
		HostSlots: w.host.SlotCount(),
		StartTime: time.Now(),
	}
}

// runCommand runs a task's command on the host, which is synced and set up. The
// load it measures is the whole host's while the command ran, so with other
// lanes at work it's theirs too.
func (w *hostWorker) runCommand(ctx context.Context, task TaskInfo, slot rrexec.Slot) TaskResult {
	w.orchestrator.outputMgr.TaskExecuting(task.Name, task.Index)

	execCtx, cancel := w.orchestrator.config.withTimeout(ctx, task)
	defer cancel()
	stopCtx, commandOver := w.stops.inTurn(execCtx)
	defer commandOver()

	workDir := task.WorkDir
	if workDir == "" {
		workDir = w.remoteDir()
	}

	log, closeLog := w.orchestrator.config.openLog(task)
	defer closeLog()
	both := &taskOutput{log: log}
	stdout := newStreamWriter(w.orchestrator.outputMgr, task, false, both)
	stderr := newStreamWriter(w.orchestrator.outputMgr, task, true, both)
	cmd := w.orchestrator.config.Subdir.Enter(workDir, task.Command)
	stopLoad := w.sampler.Start(execCtx, w.conn)
	result := w.newResult(task, slot)
	exitCode, err := w.execCommand(stopCtx, w.fullCommand(cmd, task.Env, workDir, slot), stdout, stderr)
	result.EndTime = time.Now()
	result.Load = stopLoad()
	result.Duration = result.EndTime.Sub(result.StartTime)
	if stderrors.Is(err, context.DeadlineExceeded) {
		exitCode, err = config.TimeoutExitCode, w.orchestrator.config.timeoutError(task, err)
	} else {
		err = stopError(ctx, task, err)
	}
	result.Ran = true
	result.ExitCode = exitCode
	result.Error = err
	stdout.finish()
	stderr.finish()
	result.Output = both.lines
	return result
}

// execCommand executes a complete command on the host with output capture.
func (w *hostWorker) execCommand(ctx context.Context, cmd string, stdout, stderr io.Writer) (int, error) {
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	if w.conn.Client == nil {
		return 1, fmt.Errorf("no SSH connection available for host %s", w.hostName)
	}
	return w.conn.Client.ExecStreamContext(ctx, cmd, stdout, stderr)
}

// laneNames lists the subtasks of lanes, and then next.
func laneNames(lanes []*lane, next ...string) []string {
	names := make([]string, 0, len(lanes)+len(next))
	for _, l := range lanes {
		names = append(names, l.task.Name)
	}
	return slices.Concat(names, next)
}

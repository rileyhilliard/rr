package parallel

import (
	"context"
	stderrors "errors"
	"fmt"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// This file is what one host does over a run: when it connects, locks, takes
// tasks, gives its lock up and leaves. How each of those works is in
// worker.go, and which task comes next is in schedule.go.

// errNothingLeft ends a host's lock wait once no pending task may run there with
// the lock held that way.
var errNothingLeft = stderrors.New("no task left for this host")

// slotSettleTime is how long a max_parallel slot has to stay free before a host
// that had nothing to do goes for it. The host that freed the slot usually
// takes its next task right away, and losing the slot would make it give up
// its lock and sync again.
const slotSettleTime = 50 * time.Millisecond

// run connects to the host and runs tasks on it until none is left for it, the
// host fails, or ctx ends. The host is locked only while it has tasks to run.
func (w *hostWorker) run(ctx context.Context) {
	defer w.close()
	if ctx.Err() != nil {
		return
	}
	if err := w.ensureConnection(ctx); err != nil {
		w.leaveUnavailable(ctx, ConnectFailed, err)
		return
	}
	for {
		next, ok := w.awaitWork(ctx)
		if !ok {
			return
		}
		w.hold = next
		// Ask for the lock before checking liveness. If a cancelled wait
		// closed the connection, the lock command tells us why.
		err := w.lockForWork(ctx)
		if stderrors.Is(err, errNothingLeft) {
			continue
		}
		if err != nil {
			w.leaveUnlocked(ctx, err)
			return
		}
		canGoOn := w.runTasks(ctx)
		err = w.release()
		if !canGoOn {
			return
		}
		if err != nil {
			w.orchestrator.schedule.markDown(w.hostName, err)
			w.settleFault(ctx)
			return
		}
	}
}

// leaveUnavailable takes a host that can't run anything out of the run. It has
// no task in hand, so the report names the one it would have run next. After a
// stop no task moves anywhere, so there's nothing to report.
func (w *hostWorker) leaveUnavailable(ctx context.Context, reason RequeueReason, err error) {
	if ctx.Err() != nil {
		w.orchestrator.schedule.markDown(w.hostName, err)
		return
	}
	var next *TaskInfo
	if task, ok := w.orchestrator.schedule.nextPending(w.hostName); ok {
		next = &task
	}
	w.unavailable = true
	w.orchestrator.reportUnavailable(w.hostName, reason, err, next)
	w.orchestrator.schedule.markDown(w.hostName, err)
	w.settleFault(ctx)
}

// awaitWork blocks until the host can take a task, and returns how to lock the
// host for it. ok is false when no task will come any more or ctx ended. The
// host isn't locked meanwhile.
func (w *hostWorker) awaitWork(ctx context.Context) (next hold, ok bool) {
	schedule := w.orchestrator.schedule
	waited := false
	for ctx.Err() == nil {
		changed := schedule.changes()
		next, _ = schedule.holdFor(w.hostName) // with nothing pending, the outlook is the same for both
		var settled <-chan time.Time
		switch schedule.outlookFor(w.hostName, next) {
		case nothingLeft:
			return next, false
		case otherHold: // another host just took what next was for
			continue
		case workNow:
			if !waited {
				return next, true
			}
			settled = time.After(slotSettleTime)
		case mustWait:
			waited = true
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-settled: // never, unless there's work now
			return next, true
		}
	}
	return next, false
}

// lockForWork takes the host's lock the way w.hold says. Another host steps in
// while this one waits. It returns errNothingLeft like waitWhileNeeded.
func (w *hostWorker) lockForWork(ctx context.Context) error {
	return w.waitWhileNeeded(ctx, func(waitCtx context.Context) error {
		return w.acquireLock(waitCtx, func() { w.heldUp(ctx) })
	})
}

// letOthersIn gives the host to runs of other directories that wait for it,
// and takes it back after them. It keeps the host when nobody waits, and when
// this run has no task to start there, since it's about to give the host up
// anyway. The worker has no task in hand meanwhile, so other hosts can do the
// rest. It returns errNothingLeft like waitWhileNeeded.
func (w *hostWorker) letOthersIn(ctx context.Context) error {
	if w.hostLock == nil || w.orchestrator.schedule.outlookFor(w.hostName, w.hold) != workNow {
		return nil
	}
	return w.waitWhileNeeded(ctx, func(waitCtx context.Context) error {
		return w.yieldLock(waitCtx, func() { w.heldUp(ctx) })
	})
}

// heldUp leaves the pending tasks to other hosts while this one waits for its
// lock, and has a spare one step in.
func (w *hostWorker) heldUp(ctx context.Context) {
	w.orchestrator.schedule.setHeldUp(w.hostName, true)
	w.orchestrator.startSpares(ctx)
}

// waitWhileNeeded runs wait, which waits for the host's lock until its context
// ends. That's with ctx, or once no pending task may run on the host with the
// lock it waits for: a run never waits for what it has no use for. It then
// returns errNothingLeft.
func (w *hostWorker) waitWhileNeeded(ctx context.Context, wait func(context.Context) error) error {
	waitCtx, endWait := context.WithCancelCause(ctx)
	defer endWait(nil)
	go w.endWaitWhenNothingLeft(waitCtx, endWait)

	err := wait(waitCtx)
	w.orchestrator.schedule.setHeldUp(w.hostName, false)
	if errors.IsCode(err, errors.ErrInterrupted) && stderrors.Is(context.Cause(waitCtx), errNothingLeft) {
		return errNothingLeft
	}
	return err
}

// endWaitWhenNothingLeft calls endWait once no pending task may run on the
// host with its lock held as w.hold. It returns when waitCtx ends.
func (w *hostWorker) endWaitWhenNothingLeft(waitCtx context.Context, endWait context.CancelCauseFunc) {
	for {
		changed := w.orchestrator.schedule.changes()
		if !w.orchestrator.schedule.hasPending(w.hostName, w.hold) {
			endWait(errNothingLeft)
			return
		}
		select {
		case <-waitCtx.Done():
			return
		case <-changed:
		}
	}
}

// leaveUnlocked takes the host out of the run because it didn't get its lock.
func (w *hostWorker) leaveUnlocked(ctx context.Context, err error) {
	switch {
	case stoppedByFailFast(ctx):
		return
	case ctx.Err() != nil:
		// Nothing to report, but the tasks that waited for this host get err.
		w.orchestrator.schedule.markDown(w.hostName, err)
	case errors.IsCode(err, errors.ErrLock): // another run still has the host
		subtasks := "no subtasks"
		if w.hadLock {
			subtasks = "no more subtasks"
		}
		w.reportLockWarning(fmt.Sprintf("Warning: %s takes %s in this run: %s", w.hostName, subtasks, errorMessage(err)))
		w.orchestrator.schedule.markDown(w.hostName, err)
		w.settleFault(ctx)
	default: // the host can't be locked at all, so it's no more use than one that can't be reached
		w.leaveUnavailable(ctx, LockFailed, err)
	}
}

// runTasks runs tasks on the locked host until there's none it may take now with
// its lock held as it is, and lets other runs in between them. It returns false
// when the host is done with the run.
func (w *hostWorker) runTasks(ctx context.Context) bool {
	for ctx.Err() == nil {
		task := w.orchestrator.schedule.take(w.hostName, w.hold)
		if task == nil {
			return true
		}
		if !w.runTask(ctx, task) {
			return false
		}
		err := w.letOthersIn(ctx)
		if stderrors.Is(err, errNothingLeft) {
			return true
		}
		if err != nil {
			w.leaveUnlocked(ctx, err)
			return false
		}
	}
	return false
}

// runTask takes one task from the schedule to its result, or puts it back for
// another host. It returns false when the host can't take more tasks.
func (w *hostWorker) runTask(ctx context.Context, task *scheduledTask) bool {
	if err := w.claimHost(task.Name); err != nil {
		w.leaveWithTask(ctx, task, orLockLost(ConnectionLost, err), err)
		return false
	}
	if check := w.orchestrator.config.CheckTask; check != nil {
		if err := check(ctx, w.conn, task.TaskInfo); err != nil {
			return w.failedCheck(ctx, task, err)
		}
	}

	w.orchestrator.outputMgr.TaskSyncing(task.Name, task.Index, w.hostName)
	if err := w.ensureSync(ctx); err != nil {
		err = w.hostLock.OrLost(err)
		w.leaveWithTask(ctx, task, orLockLost(SyncFailed, err), err)
		return false
	}
	setupErr := w.ensureSetup(ctx, task.TaskInfo)
	if ctx.Err() != nil { // the task never started
		w.orchestrator.schedule.putBack(task)
		return false
	}
	if setupErr = w.hostLock.OrLost(setupErr); errors.IsCode(setupErr, errors.ErrLock) {
		w.leaveWithTask(ctx, task, LockLost, setupErr)
		return false
	}

	var result TaskResult
	if setupErr != nil {
		result = w.newResult(task.TaskInfo)
		result.ExitCode, result.Error, result.EndTime = 1, setupErr, time.Now()
	} else {
		w.orchestrator.schedule.started(task)
		result = w.runCommand(ctx, task.TaskInfo)
		if errors.IsCode(result.Error, errors.ErrLock) { // refused, so it never ran
			w.leaveWithTask(ctx, task, LockLost, result.Error)
			return false
		}
		if errors.IsCode(result.Error, errors.ErrLockFailed) { // couldn't be recorded, so it never ran either
			w.leaveWithTask(ctx, task, LockFailed, result.Error)
			return false
		}
		result.LockLost = w.hostLock.Lost()
		if result.LockLost && result.ExitCode != 0 && result.Error == nil {
			result.Error = lock.LostError(w.hostName)
		}
	}
	w.orchestrator.record(result) // before finish, so fail-fast stops the run before another task gets the slot
	w.orchestrator.schedule.finish(task)
	w.orchestrator.afterTask(task.TaskInfo, result) // after finish, so a slow pull holds no slot
	if len(task.Pull) > 0 && result.Ran && !result.LockLost && w.hostLock.Lost() {
		w.orchestrator.markLockLost(task.Index) // the files may be another run's
	}
	w.orchestrator.schedule.pulled(task)
	return true
}

// orLockLost is why the host leaves the run, given the step that failed with err.
func orLockLost(reason RequeueReason, err error) RequeueReason {
	if errors.IsCode(err, errors.ErrLock) {
		return LockLost
	}
	return reason
}

// leaveWithTask takes the host out of the run because of cause and puts back
// the task it had in hand.
func (w *hostWorker) leaveWithTask(ctx context.Context, task *scheduledTask, reason RequeueReason, cause error) {
	if ctx.Err() == nil { // a stop can be what made the step fail
		// While the task is still ours, or this resets what its next host shows.
		w.unavailable = true
		w.orchestrator.reportUnavailable(w.hostName, reason, cause, &task.TaskInfo)
		w.orchestrator.outputMgr.Warn(fmt.Sprintf("%s takes no more subtasks in this run: %s", w.hostName, errorMessage(cause)))
	}
	w.orchestrator.schedule.markDown(w.hostName, cause)
	w.orchestrator.schedule.putBack(task)
	w.settleFault(ctx)
}

// failedCheck gives the task back and reports whether the host can take
// others. A check that lost its connection says nothing about the tools.
func (w *hostWorker) failedCheck(ctx context.Context, task *scheduledTask, err error) bool {
	if stderrors.Is(err, sshutil.ErrNoAnswer) {
		w.leaveWithTask(ctx, task, ConnectionLost, err)
		return false
	}
	if lost := w.checkConnection(); lost != nil {
		w.leaveWithTask(ctx, task, ConnectionLost, lost)
		return false
	}
	w.refuseTask(ctx, task, err)
	return true
}

// refuseTask leaves a task CheckTask turned down to the other hosts. This one
// stays in the run for the rest.
func (w *hostWorker) refuseTask(ctx context.Context, task *scheduledTask, cause error) {
	w.orchestrator.outputMgr.Warn(fmt.Sprintf("%s can't run %s: %s", w.hostName, task.Name, errorMessage(cause)))
	w.orchestrator.markHandedBack(&task.TaskInfo)
	if onRequeue := w.orchestrator.config.OnRequeue; onRequeue != nil {
		onRequeue(task.Name, w.hostName, MissingRequirements, cause)
	}
	w.orchestrator.schedule.exclude(task, w.hostName, cause)
	w.settleFault(ctx)
}

// settleFault follows up on a host losing one or all of its tasks: tasks no
// host can run any more fail, and another host steps in for the rest. Call it
// once the schedule has the fault and any task that was in hand. After a stop
// there's nothing to do, since Run accounts for what's left.
func (w *hostWorker) settleFault(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	w.orchestrator.failStranded()
	w.orchestrator.startSpares(ctx)
}

package parallel

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// errFailFast is the cause a run's context ends with when a failed task
// stopped it. Any other end of that context is the caller stopping the run.
var errFailFast = stderrors.New("a task failed with fail_fast on")

// Orchestrator coordinates parallel task execution across multiple hosts. It
// owns the results and the workers' lifetimes. What runs where is the
// schedule's to decide, and each host's connection, lock and sync belong to
// that host's worker (host_loop.go).
type Orchestrator struct {
	tasks    []TaskInfo
	hosts    map[string]config.Host
	hostList []string // Ordered list of host names
	config   Config
	resolved *config.ResolvedConfig

	// connect opens a host's connection. Tests replace it.
	connect func(ctx context.Context, hostName string, h config.Host) (*host.Connection, error)

	outputMgr *OutputManager
	schedule  *schedule
	workers   sync.WaitGroup
	stop      context.CancelCauseFunc // ends the run early, with why
	callerCtx context.Context         // Run's argument, which fail-fast doesn't end

	resultsMu   sync.Mutex
	results     []TaskResult
	durations   map[string]PhaseDurations
	hostReached bool
	atWork      map[string]bool // hosts that have their lock, or gave it to others for a while
	warnPulls   sync.Once
	// handedBack has the index of each task reported as moving to another
	// host. It gets a result even when fail-fast stops the run first.
	handedBack map[int]bool
}

// NewOrchestrator creates a new orchestrator for parallel task execution.
// The hostOrder parameter specifies the priority order for host selection - hosts earlier
// in the list are preferred. If hostOrder is nil, an arbitrary order is used.
func NewOrchestrator(tasks []TaskInfo, hosts map[string]config.Host, hostOrder []string, resolved *config.ResolvedConfig, cfg Config) *Orchestrator {
	// Use provided order if available, otherwise fall back to map iteration (arbitrary order)
	hostList := hostOrder
	if len(hostList) == 0 && len(hosts) > 0 {
		hostList = make([]string, 0, len(hosts))
		for name := range hosts {
			hostList = append(hostList, name)
		}
	}

	return &Orchestrator{
		tasks:    tasks,
		hosts:    hosts,
		hostList: hostList,
		config:   cfg,
		resolved: resolved,
		connect:  connectWithin(connectTimeout(cfg, resolved)),
		// Run replaces it with one for the configured mode.
		outputMgr:  NewOutputManager(OutputNone, false),
		durations:  make(map[string]PhaseDurations),
		results:    make([]TaskResult, 0, len(tasks)),
		atWork:     make(map[string]bool),
		handedBack: make(map[int]bool),
	}
}

// Run distributes tasks across hosts. With no hosts, tasks run on this
// machine one after another. Fail-fast counts unstarted tasks as skipped,
// except those reported as moving to another host, which get a result.
//
// One worker per host takes tasks from a shared schedule, so faster hosts do
// more of them. A host that can't be reached, locked or synced drops out and
// its tasks go to the others. A task fails without running only when no host
// is left that may run it, or when ctx ends first.
func (o *Orchestrator) Run(ctx context.Context) (*Result, error) {
	if len(o.tasks) == 0 {
		return &Result{}, nil
	}

	o.callerCtx = ctx
	ctx, o.stop = context.WithCancelCause(ctx)
	defer o.stop(nil)

	o.outputMgr = NewOutputManager(o.config.OutputMode, isTerminal())
	defer o.outputMgr.Close()
	o.outputMgr.InitTasks(o.tasks) // Show all tasks as pending upfront

	startTime := o.config.StartTime
	if startTime.IsZero() {
		startTime = time.Now()
	}
	if len(o.hosts) == 0 {
		o.runLocal(ctx)
	} else {
		o.runOnHosts(ctx)
	}
	result := o.buildResult(time.Since(startTime))
	result.Timing = o.timing(startTime)
	result.Stopped = !stoppedByFailFast(ctx) && slices.ContainsFunc(result.TaskResults, func(r TaskResult) bool {
		return errors.IsCode(r.Error, errors.ErrInterrupted)
	})
	return result, nil
}

// runOnHosts runs the tasks on the run's hosts, one worker per host.
func (o *Orchestrator) runOnHosts(ctx context.Context) {
	o.schedule = newSchedule(o.tasks, o.hostList, o.config.MaxParallel, o.slotCounts(), resolveWorkDir(o.resolved))
	o.failStranded()
	o.startWorkers(ctx, o.schedule.firstWorkers())
	o.workers.Wait()

	unstarted := o.schedule.takeUnstarted()
	for i := range unstarted {
		if !stoppedByFailFast(ctx) || o.handedBack[unstarted[i].Index] {
			o.record(notRunResult(&unstarted[i], ctx.Err()))
		}
	}
}

// slotCounts is how many slots each of the run's hosts has. Without the lock
// nobody hands them out, so then a host runs one subtask at a time.
func (o *Orchestrator) slotCounts() map[string]int {
	counts := make(map[string]int, len(o.hosts))
	if !o.lockConfig().Enabled {
		return counts
	}
	for name := range o.hosts {
		counts[name] = o.hosts[name].SlotCount()
	}
	return counts
}

// runLocal runs the tasks in order on this machine, with no lock. With a local
// host in the global config, a local target gets it as its one host instead
// (see the CLI's resolveTargetHosts), so it never comes here.
func (o *Orchestrator) runLocal(ctx context.Context) {
	worker := &localWorker{orchestrator: o}
	defer func() { o.durations[host.LocalAlias] = worker.durations }()
	for i := range o.tasks {
		if stoppedByFailFast(ctx) {
			return
		}
		task := o.tasks[i]
		var result TaskResult
		if ctx.Err() == nil {
			result = worker.executeTask(ctx, task)
		}
		if err := ctx.Err(); err != nil && !result.Ran {
			result = notRunResult(&strandedTask{TaskInfo: task}, err)
		}
		o.record(result)
		o.afterTask(task, result)
	}
}

// startWorkers starts a worker on each host. Only Run and running workers may
// call it, so Run can't stop waiting before a new worker counts.
func (o *Orchestrator) startWorkers(ctx context.Context, hostNames []string) {
	for _, hostName := range hostNames {
		worker := &hostWorker{orchestrator: o, hostName: hostName, host: o.hosts[hostName]}
		o.workers.Go(func() {
			worker.run(ctx)
			o.resultsMu.Lock()
			o.durations[hostName] = worker.durations
			o.resultsMu.Unlock()
		})
	}
}

// startSpares starts workers on unused hosts when one in use is held up or
// can't run something. ctx is the run's context, not that of one lock wait.
func (o *Orchestrator) startSpares(ctx context.Context) {
	if ctx.Err() == nil {
		o.startWorkers(ctx, o.schedule.spareWorkers())
	}
}

// failStranded gives each task no host can run any more its failed result.
func (o *Orchestrator) failStranded() {
	stranded := o.schedule.takeStranded()
	for i := range stranded {
		o.record(notRunResult(&stranded[i], nil))
	}
}

// record shows a task as done, reports it, and keeps its result. A failure
// ends the run when fail-fast is on.
func (o *Orchestrator) record(result TaskResult) {
	o.outputMgr.TaskCompleted(result)
	if o.config.OnTaskDone != nil {
		o.config.OnTaskDone(result)
	}

	o.resultsMu.Lock()
	o.results = append(o.results, result)
	o.resultsMu.Unlock()

	if o.config.FailFast && !result.Success() {
		// Does nothing once the caller stopped the run, so a task that stop
		// cut off doesn't count as a fail-fast failure.
		o.stop(errFailFast)
	}
}

// warnKeptApart says once per run that subtasks can't run together on a host with
// several slots, because they pull the same files. Without an AfterTask the run
// pulls nothing, so then that isn't true and it says nothing.
func (o *Orchestrator) warnKeptApart() {
	task := o.schedule.keptApart()
	if task == "" || o.config.AfterTask == nil {
		return
	}
	o.warnPulls.Do(func() {
		msg := fmt.Sprintf("%s can't run beside another subtask on its host, because its pull: could fetch the same files. "+
			"Give each subtask paths of its own to run them together. Shards can have {shard} in the path.", task)
		o.outputMgr.Warn(msg)
		if o.config.OnPullsOverlap != nil {
			o.config.OnPullsOverlap(task, msg)
		}
	})
}

// markLockLost notes on a task's result that its host went to another run.
func (o *Orchestrator) markLockLost(taskIndex int) {
	o.resultsMu.Lock()
	defer o.resultsMu.Unlock()
	for i := range o.results {
		if o.results[i].TaskIndex == taskIndex {
			o.results[i].LockLost = true
		}
	}
}

// afterTask hands a task that ran to Config.AfterTask, unless the caller
// stopped the run.
func (o *Orchestrator) afterTask(task TaskInfo, result TaskResult) {
	if o.config.AfterTask == nil || !result.Ran || o.callerCtx.Err() != nil {
		return
	}
	o.config.AfterTask(o.callerCtx, task, result)
}

// stoppedByFailFast reports whether a failed task ended the run's context.
func stoppedByFailFast(ctx context.Context) bool {
	return stderrors.Is(context.Cause(ctx), errFailFast)
}

// markReached records that a host answered.
func (o *Orchestrator) markReached() {
	o.resultsMu.Lock()
	defer o.resultsMu.Unlock()
	o.hostReached = true
}

// setAtWork notes whether a host is getting through the run's tasks. It is from
// when it gets its lock until it releases it. That includes a Yield, which ends
// by itself: the host then goes on, or leaves the run.
func (o *Orchestrator) setAtWork(hostName string, atWork bool) {
	o.resultsMu.Lock()
	defer o.resultsMu.Unlock()
	if atWork {
		o.atWork[hostName] = true
	} else {
		delete(o.atWork, hostName)
	}
}

// othersAtWork reports whether the run goes on without hostName. Hosts that only
// wait for their lock don't count, or two of them could wait forever.
func (o *Orchestrator) othersAtWork(hostName string) bool {
	o.resultsMu.Lock()
	defer o.resultsMu.Unlock()
	for other := range o.atWork {
		if other != hostName {
			return true
		}
	}
	return false
}

// reportUnavailable tells the user a host left the run because of cause. A
// connection that turns out to be dead is the reason, whatever step it broke.
// task is the one that moves to another host because of it, nil when there is
// none.
func (o *Orchestrator) reportUnavailable(hostName string, reason RequeueReason, cause error, task *TaskInfo) {
	if stderrors.Is(cause, sshutil.ErrNoAnswer) {
		reason = NotAnswering
	} else if sshutil.IsConnectionLost(cause) {
		reason = ConnectionLost
	}
	taskName := ""
	if task != nil {
		taskName = task.Name
		o.outputMgr.TaskRequeued(task.Name, task.Index, hostName)
		o.markHandedBack(task)
	} else {
		o.outputMgr.Warn(hostName + " unavailable")
	}
	if o.config.OnRequeue != nil {
		o.config.OnRequeue(taskName, hostName, reason, cause)
	}
}

// markHandedBack notes that a task is reported as moving to another host, so
// it has to turn up in the result.
func (o *Orchestrator) markHandedBack(task *TaskInfo) {
	o.resultsMu.Lock()
	defer o.resultsMu.Unlock()
	o.handedBack[task.Index] = true
}

// buildResult constructs the final Result from collected task results.
func (o *Orchestrator) buildResult(duration time.Duration) *Result {
	o.resultsMu.Lock()
	defer o.resultsMu.Unlock()

	result := &Result{
		TaskResults: o.results,
		Skipped:     len(o.tasks) - len(o.results),
		Duration:    duration,
		HostsUsed:   []string{},
		HostReached: o.hostReached,
	}
	for i := range o.results {
		hostName := o.results[i].Host
		if hostName != NoHost && !slices.Contains(result.HostsUsed, hostName) {
			result.HostsUsed = append(result.HostsUsed, hostName)
		}
		if o.results[i].Success() {
			result.Passed++
		} else {
			result.Failed++
		}
	}
	return result
}

// stopError is the error of a task that the end of the run's context cut off,
// given what its command returned. Any other error is returned as it is.
func stopError(ctx context.Context, task TaskInfo, err error) error {
	switch {
	case !stderrors.Is(err, context.Canceled):
		return err
	case stoppedByFailFast(ctx):
		return errors.WrapWithCode(err, errors.ErrExec,
			fmt.Sprintf("Task '%s' was stopped because another one failed and fail_fast is on", task.Name),
			"Fix the task that failed, or turn fail_fast off to let the others finish.")
	default:
		return errors.WrapWithCode(err, errors.ErrInterrupted,
			fmt.Sprintf("Stopped while '%s' was running", task.Name),
			"Run the command again when you want it to finish.")
	}
}

// notRunResult is the failure recorded for a task no host ran. stopped is the
// caller's context error when it stopped the run, else nil.
//
// A task that lost out to a host's lock reports that error as it is, under the
// host's name, since it says who holds the host. Any other cause is wrapped,
// so the caller still sees its code.
func notRunResult(task *strandedTask, stopped error) TaskResult {
	now := time.Now()
	result := TaskResult{
		TaskName:  task.Name,
		TaskIndex: task.Index,
		Command:   task.Command,
		Host:      NoHost,
		ExitCode:  1,
		StartTime: now,
		EndTime:   now,
	}

	lockCode := errors.ErrLock
	if stopped != nil {
		lockCode = errors.ErrInterrupted // the stop ended the wait for the lock
	}
	switch {
	case errors.IsCode(task.cause, lockCode):
		result.Host, result.Error = task.host, task.cause
	case stopped != nil:
		result.Error = errors.WrapWithCode(stopped, errors.ErrInterrupted,
			fmt.Sprintf("Stopped before '%s' started", task.Name),
			"Run the command again when you want it to run.")
	default:
		result.Error = noHostError(task)
	}
	return result
}

// noHostError says why no host was left for a task.
func noHostError(task *strandedTask) error {
	msg := "all hosts unavailable"
	if len(task.AllowedHosts) > 0 {
		msg = fmt.Sprintf("no available host allowed for this task (hosts: %v)", task.AllowedHosts)
	}
	if task.cause == nil {
		return stderrors.New(msg)
	}
	return fmt.Errorf("%s: %w", msg, task.cause)
}

// errorMessage is a structured error's one-line message, for use inside
// another message; Error() spans several lines.
func errorMessage(err error) string {
	var rrErr *errors.Error
	if stderrors.As(err, &rrErr) {
		return rrErr.Message
	}
	return err.Error()
}

// lockConfig is the project's lock config, or the defaults without a project.
func (o *Orchestrator) lockConfig() config.LockConfig {
	if project := o.project(); project != nil {
		return project.Lock
	}
	return config.DefaultConfig().Lock
}

// project returns the loaded project config, or nil when there is none.
func (o *Orchestrator) project() *config.Config {
	if o.resolved == nil {
		return nil
	}
	return o.resolved.Project
}

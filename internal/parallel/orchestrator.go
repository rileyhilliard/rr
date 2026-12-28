package parallel

import (
	"context"
	stderrors "errors"
	"fmt"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// Orchestrator coordinates parallel task execution across multiple hosts.
type Orchestrator struct {
	tasks    []TaskInfo
	hosts    map[string]config.Host
	hostList []string // Ordered list of host names
	config   Config
	resolved *config.ResolvedConfig

	// Sync tracking
	syncedHosts map[string]bool
	syncMu      sync.Mutex

	// Performance tracking for work-stealing optimization
	// Tracks first-task completion time per host to identify slow hosts
	hostFirstTaskTime map[string]time.Duration
	hostTimeMu        sync.Mutex
	fastestFirstTask  time.Duration // Duration of fastest first-task completion

	// Setup tracking (runs once per host after sync)
	// setupHosts tracks whether setup has been attempted for each host
	// setupErrors stores any error from setup failure (nil = success)
	setupHosts  map[string]bool
	setupErrors map[string]error
	setupMu     sync.Mutex

	// Hosts that dropped out of the run: their connection or their lock wait
	// failed. They take no more tasks, and queued ones go to other hosts.
	// lockErrs holds the lock error of each host that didn't get its lock,
	// so a task only that host could run fails with it. dropCauses holds what
	// took each of the other hosts out.
	unavailableHosts map[string]bool
	lockErrs         map[string]error
	dropCauses       map[string]error
	unavailableMu    sync.Mutex

	// requeueMu makes "is a host left for this task? then queue it" and "drop
	// this host and empty the queue" exclusive. Otherwise a task could be
	// queued for a host just after that host dropped out.
	requeueMu sync.Mutex

	// connect opens a host's connection. Tests replace it.
	connect func(hostName string, h config.Host) (*host.Connection, error)

	// workerHosts is the subset of hostList that got a worker goroutine in
	// this run. Tasks with host restrictions can only be served by a worker
	// host, so this is what hasAvailableHostFor consults.
	workerHosts []string

	// Output management
	outputMgr *OutputManager

	// Results collection. handedBack has the index of each task reported as
	// moving off a host that dropped out, which gets a result even when the
	// run stops before another host takes it.
	results    []TaskResult
	handedBack map[int]bool
	resultsMu  sync.Mutex

	// Cancellation
	cancelOnce sync.Once
	cancelFunc context.CancelFunc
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
		tasks:             tasks,
		hosts:             hosts,
		hostList:          hostList,
		config:            cfg,
		resolved:          resolved,
		syncedHosts:       make(map[string]bool),
		hostFirstTaskTime: make(map[string]time.Duration),
		setupHosts:        make(map[string]bool),
		setupErrors:       make(map[string]error),
		unavailableHosts:  make(map[string]bool),
		lockErrs:          make(map[string]error),
		dropCauses:        make(map[string]error),
		connect:           connectWithin(connectTimeout(cfg, resolved)),
		results:           make([]TaskResult, 0, len(tasks)),
		handedBack:        make(map[int]bool),
	}
}

// Run executes all tasks in parallel across available hosts.
//
// Work-stealing queue design: Tasks are placed in a buffered channel that acts
// as a shared queue. Each host worker pulls tasks from this channel independently
// (work stealing). This approach:
//   - Naturally load-balances: fast hosts grab more work
//   - Handles heterogeneous hosts: no pre-assignment needed
//   - Simplifies cancellation: just close the channel
//
// A worker connects and takes its host's lock before it takes a task, so a
// host locked by another run holds nothing: it joins if the lock frees while
// tasks are queued, and stops waiting once every task has a result.
//
// Graceful host failover: a host whose connection or lock fails drops
// out, and queued tasks go to the others. A task fails only when no remaining
// host may run it.
//
// The channel-based approach avoids explicit locking on the queue itself since
// Go channels are already synchronized.
//
// If no remote hosts are configured, tasks run locally (sequentially).
func (o *Orchestrator) Run(ctx context.Context) (*Result, error) {
	if len(o.tasks) == 0 {
		return &Result{}, nil
	}

	// If no hosts configured, run locally
	if len(o.hosts) == 0 {
		return o.runLocal(ctx)
	}

	// Create cancellable context. It ends when the caller stops the run, on
	// fail-fast, or once every task has a result, which is what ends the
	// dispatcher and any worker still waiting for a lock. callerCtx tells the
	// first case from the other two.
	callerCtx := ctx
	ctx, cancel := context.WithCancel(ctx)
	o.cancelFunc = cancel
	defer cancel()

	// Determine TTY status for output manager
	isTTY := isTerminal()

	// Initialize output manager
	o.outputMgr = NewOutputManager(o.config.OutputMode, isTTY)
	defer o.outputMgr.Close()

	// Show all tasks as pending upfront (pass full TaskInfo for Index tracking)
	o.outputMgr.InitTasks(o.tasks)

	startTime := time.Now()

	// Create task queue (channel-based work stealing). Both channels have room
	// for every task, and a task is only ever in one place, so sends to them
	// never block.
	taskQueue := make(chan TaskInfo, len(o.tasks))
	for i := range o.tasks {
		taskQueue <- o.tasks[i]
	}

	// Re-queue channel for tasks that need to be assigned to a different host
	// (e.g., when the original host is unavailable)
	requeueChan := make(chan TaskInfo, len(o.tasks))

	// Determine number of workers, then pick which hosts get one. A task
	// pinned to a host (`hosts:` on the subtask) needs a worker on that
	// host, so the pick can exceed the count when the first N hosts in
	// priority order would leave a pinned task with nowhere to run.
	numWorkers := len(o.hostList)
	if o.config.MaxParallel > 0 && o.config.MaxParallel < numWorkers {
		numWorkers = o.config.MaxParallel
	}
	if numWorkers > len(o.tasks) {
		numWorkers = len(o.tasks)
	}
	o.workerHosts = o.pickWorkerHosts(numWorkers)
	numWorkers = len(o.workerHosts)

	// Result channel for collecting task results
	resultChan := make(chan TaskResult, len(o.tasks))

	// Failed flag for fail-fast mode
	var failed bool
	var failedMu sync.Mutex

	dispatcherDone := make(chan struct{})
	go func() {
		defer close(dispatcherDone)
		defer close(taskQueue)
		o.dispatchRequeued(ctx, taskQueue, requeueChan, resultChan)
	}()

	// Start workers
	var wg sync.WaitGroup
	for i := 0; i < numWorkers; i++ {
		hostName := o.workerHosts[i]
		wg.Add(1)
		go func(hostName string) {
			defer wg.Done()
			o.hostWorkerWithRequeue(ctx, hostName, taskQueue, requeueChan, resultChan, &failed, &failedMu)
		}(hostName)
	}

	// Collect results, signal completion, then wait for shutdown
	go func() {
		wg.Wait()
		close(requeueChan)
		<-dispatcherDone
		close(resultChan)
	}()

	// Gather results
	hostsUsed := make(map[string]bool)
	failedFast := false
	collect := func(result TaskResult) {
		o.resultsMu.Lock()
		o.results = append(o.results, result)
		o.resultsMu.Unlock()
		if result.Host != NoHost {
			hostsUsed[result.Host] = true
		}
	}
	for result := range resultChan {
		collect(result)
		// A subtask cut off by the caller's stop isn't a fail-fast failure.
		if o.config.FailFast && !result.Success() && callerCtx.Err() == nil {
			failedFast = true
		}
		if failedFast || len(o.results) >= len(o.tasks) {
			cancel()
		}
	}

	// Tasks left without a result: the caller stopped the run, or no host
	// was left to take them. Fail-fast leaves them out on purpose, except one
	// already reported as moving to another host.
	unstarted := o.tasksWithoutResult()
	for i := range unstarted {
		if !failedFast || o.handedBack[unstarted[i].Index] {
			collect(o.failUnstarted(unstarted[i], ctx.Err()))
		}
	}

	// Build final result
	duration := time.Since(startTime)
	return o.buildResult(duration, hostsUsed), nil
}

// dispatchRequeued puts tasks workers handed back into the queue again, and
// fails the ones no remaining host may run. It returns when ctx ends or, once
// every worker has exited, when requeueChan closes.
func (o *Orchestrator) dispatchRequeued(ctx context.Context, taskQueue chan<- TaskInfo, requeueChan <-chan TaskInfo, resultChan chan<- TaskResult) {
	for {
		select {
		case <-ctx.Done():
			return
		case task, ok := <-requeueChan:
			if !ok || ctx.Err() != nil {
				return // Run collects a task left here
			}
			o.requeueMu.Lock()
			if o.hasAvailableHostFor(task) {
				taskQueue <- task
			} else {
				resultChan <- o.failUnstarted(task, nil)
			}
			o.requeueMu.Unlock()
		}
	}
}

// hostWorkerWithRequeue is a goroutine that takes its host's lock, then grabs
// tasks from the queue and executes them. If the host becomes unavailable
// (its connection or lock wait fails), tasks are re-queued for other hosts.
func (o *Orchestrator) hostWorkerWithRequeue(
	ctx context.Context,
	hostName string,
	taskQueue <-chan TaskInfo,
	requeueChan chan<- TaskInfo,
	resultChan chan<- TaskResult,
	failed *bool,
	failedMu *sync.Mutex,
) {
	worker := &hostWorker{
		orchestrator: o,
		hostName:     hostName,
		host:         o.hosts[hostName],
		resultChan:   resultChan,
		failed:       failed,
		failedMu:     failedMu,
	}
	defer worker.Close()

	if !o.joinRun(ctx, worker, taskQueue, requeueChan) {
		return
	}

	isFirstTask := true

	for {
		// Check if this host is marked unavailable
		if o.isHostUnavailable(hostName) {
			return
		}

		// Check for cancellation
		select {
		case <-ctx.Done():
			return
		default:
		}

		// Check fail-fast
		if o.config.FailFast {
			failedMu.Lock()
			shouldStop := *failed
			failedMu.Unlock()
			if shouldStop {
				return
			}
		}

		task, ok := o.nextTask(ctx, hostName, taskQueue, isFirstTask)
		if !ok {
			return // Queue closed or run cancelled
		}

		// A task pinned to other hosts goes back to the queue for a worker
		// that may run it. This host stays available; the short pause keeps
		// this worker from racing the allowed host for the same task.
		if !task.AllowsHost(hostName) {
			if !bounceTask(ctx, task, requeueChan) {
				return
			}
			continue
		}

		// Execute the task
		taskStart := time.Now()
		result, requeue := worker.executeTaskWithRequeue(ctx, task)

		if requeue {
			queued := o.dropHost(hostName, result.Error, taskQueue)
			o.reportUnavailable(hostName, result.Error, &task)
			requeueChan <- task
			requeueAll(queued, requeueChan)

			// This worker is done (host unavailable)
			return
		}

		resultChan <- result

		// Record first-task duration for performance tracking
		if isFirstTask {
			o.recordFirstTaskTime(hostName, time.Since(taskStart))
			isFirstTask = false
		}

		// Update failed flag for fail-fast
		if !result.Success() && o.config.FailFast {
			failedMu.Lock()
			*failed = true
			failedMu.Unlock()
			// Cancel remaining tasks
			o.cancelOnce.Do(func() {
				if o.cancelFunc != nil {
					o.cancelFunc()
				}
			})
		}
	}
}

// joinRun connects to the worker's host and takes its lock, so the worker is
// ready to run whatever it takes from the queue. It returns false when the
// worker should exit: the run ended first, or the host dropped out, which
// joinRun reports.
func (o *Orchestrator) joinRun(ctx context.Context, worker *hostWorker, taskQueue <-chan TaskInfo, requeueChan chan<- TaskInfo) bool {
	if ctx.Err() != nil {
		return false
	}
	if err := worker.ensureConnection(ctx); err != nil {
		o.leaveRun(worker.hostName, err, taskQueue, requeueChan)
		return false
	}
	err := worker.acquireLock(ctx)
	if err == nil {
		return true
	}
	o.recordLockError(worker.hostName, err)
	if ctx.Err() != nil {
		return false
	}
	if !errors.IsCode(err, errors.ErrLock) {
		// The host refused the lock, or the connection dropped while taking
		// it: nothing can run there, as when it can't be reached.
		o.leaveRun(worker.hostName, err, taskQueue, requeueChan)
		return false
	}
	queued := o.dropHost(worker.hostName, err, taskQueue)
	worker.reportLockWarning(fmt.Sprintf("Warning: %s takes no subtasks in this run: %s", worker.hostName, errorMessage(err)))
	requeueAll(queued, requeueChan)
	return false
}

// leaveRun drops a host that can't run anything and reports it as
// unavailable, naming the subtask it would have run next.
func (o *Orchestrator) leaveRun(hostName string, cause error, taskQueue <-chan TaskInfo, requeueChan chan<- TaskInfo) {
	queued := o.dropHost(hostName, cause, taskQueue)
	var next *TaskInfo
	for i := range queued {
		if queued[i].AllowsHost(hostName) {
			next = &queued[i]
			break
		}
	}
	o.reportUnavailable(hostName, cause, next)
	requeueAll(queued, requeueChan)
}

// dropHost takes a host out of the run because of cause and empties the queue.
// The caller sends the returned tasks back with requeueAll, and the dispatcher
// fails the ones no remaining host may run. Left in the queue, those would
// keep a host that is waiting for its lock waiting for nothing.
func (o *Orchestrator) dropHost(hostName string, cause error, taskQueue <-chan TaskInfo) []TaskInfo {
	o.requeueMu.Lock()
	defer o.requeueMu.Unlock()
	o.markHostUnavailable(hostName, cause)
	var queued []TaskInfo
	for {
		select {
		case task, ok := <-taskQueue:
			if !ok {
				return queued
			}
			queued = append(queued, task)
		default:
			return queued
		}
	}
}

// requeueAll sends tasks to the dispatcher in order.
func requeueAll(tasks []TaskInfo, requeueChan chan<- TaskInfo) {
	for i := range tasks {
		requeueChan <- tasks[i]
	}
}

// reportUnavailable tells the user a host can't be used. task is the
// one that moves to another host because of it, nil when there is none.
func (o *Orchestrator) reportUnavailable(hostName string, cause error, task *TaskInfo) {
	taskName := ""
	if task != nil {
		taskName = task.Name
		o.resultsMu.Lock()
		o.handedBack[task.Index] = true
		o.resultsMu.Unlock()
	}
	if o.outputMgr != nil {
		if task != nil {
			o.outputMgr.TaskRequeued(task.Name, task.Index, hostName)
		} else {
			o.outputMgr.Warn(hostName + " unavailable")
		}
	}
	if o.config.OnRequeue != nil {
		o.config.OnRequeue(taskName, hostName, cause)
	}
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

// buildResult constructs the final Result from collected task results.
func (o *Orchestrator) buildResult(duration time.Duration, hostsUsed map[string]bool) *Result {
	o.resultsMu.Lock()
	defer o.resultsMu.Unlock()

	result := &Result{
		TaskResults: o.results,
		Duration:    duration,
		HostsUsed:   make([]string, 0, len(hostsUsed)),
	}

	for host := range hostsUsed {
		result.HostsUsed = append(result.HostsUsed, host)
	}

	for i := range o.results {
		if o.results[i].Success() {
			result.Passed++
		} else {
			result.Failed++
		}
	}

	return result
}

// project returns the loaded project config, or nil when there is none.
func (o *Orchestrator) project() *config.Config {
	if o.resolved == nil {
		return nil
	}
	return o.resolved.Project
}

// markHostSynced marks a host as synced and returns whether it was already synced.
func (o *Orchestrator) markHostSynced(hostName string) bool {
	o.syncMu.Lock()
	defer o.syncMu.Unlock()

	if o.syncedHosts[hostName] {
		return true
	}
	o.syncedHosts[hostName] = true
	return false
}

// checkHostSetup checks if setup has already been attempted for a host.
// Returns (alreadyAttempted, previousError).
// If alreadyAttempted is true, previousError contains any error from the prior attempt.
func (o *Orchestrator) checkHostSetup(hostName string) (bool, error) {
	o.setupMu.Lock()
	defer o.setupMu.Unlock()

	if o.setupHosts[hostName] {
		return true, o.setupErrors[hostName]
	}
	return false, nil
}

// recordHostSetup records the result of a setup attempt for a host.
// Call this after setup completes (successfully or with error).
func (o *Orchestrator) recordHostSetup(hostName string, err error) {
	o.setupMu.Lock()
	defer o.setupMu.Unlock()

	o.setupHosts[hostName] = true
	o.setupErrors[hostName] = err
}

// markHostUnavailable marks a host as out of the run (see dropHost).
func (o *Orchestrator) markHostUnavailable(hostName string, cause error) {
	o.unavailableMu.Lock()
	defer o.unavailableMu.Unlock()
	o.unavailableHosts[hostName] = true
	if cause != nil {
		o.dropCauses[hostName] = cause
	}
}

// isHostUnavailable checks if a host has been marked unavailable.
func (o *Orchestrator) isHostUnavailable(hostName string) bool {
	o.unavailableMu.Lock()
	defer o.unavailableMu.Unlock()
	return o.unavailableHosts[hostName]
}

// recordLockError keeps the error a host's lock wait ended with.
func (o *Orchestrator) recordLockError(hostName string, err error) {
	o.unavailableMu.Lock()
	defer o.unavailableMu.Unlock()
	o.lockErrs[hostName] = err
}

// lockError returns the error a host's lock wait ended with, or nil.
func (o *Orchestrator) lockError(hostName string) error {
	o.unavailableMu.Lock()
	defer o.unavailableMu.Unlock()
	return o.lockErrs[hostName]
}

// bounceBackoff is how long a worker waits after handing back a task it is
// not allowed to run, so the allowed host's worker wins the next read.
const bounceBackoff = 50 * time.Millisecond

// nextTask pulls the next task for this worker. Subsequent tasks on a slow
// host wait out getSlowHostDelay first, but only when nothing is already
// queued, so fast hosts get first claim without idling the slow one. ok is
// false when the queue closed or the run was cancelled.
func (o *Orchestrator) nextTask(ctx context.Context, hostName string, taskQueue <-chan TaskInfo, isFirstTask bool) (TaskInfo, bool) {
	if !isFirstTask {
		select {
		case task, ok := <-taskQueue:
			return task, ok
		default:
		}
		if delay := o.getSlowHostDelay(hostName); delay > 0 {
			select {
			case <-ctx.Done():
				return TaskInfo{}, false
			case <-time.After(delay):
			}
		}
	}
	select {
	case task, ok := <-taskQueue:
		return task, ok
	case <-ctx.Done():
		return TaskInfo{}, false
	}
}

// bounceTask returns a task this worker may not run to the dispatcher, then
// pauses so the allowed host's worker wins the next read. It reports false
// when the run was cancelled and the worker should exit.
func bounceTask(ctx context.Context, task TaskInfo, requeueChan chan<- TaskInfo) bool {
	select {
	case requeueChan <- task:
	case <-ctx.Done():
		return false
	}
	select {
	case <-time.After(bounceBackoff):
	case <-ctx.Done():
		return false
	}
	return true
}

// pickWorkerHosts returns the hosts that get a worker goroutine: the first n
// in priority order that may run some task, plus any further host a restricted
// task needs. A host no task may run on is left out, since a worker locks its
// host before it looks at the queue. Returns hostList order, deduplicated.
func (o *Orchestrator) pickWorkerHosts(n int) []string {
	picked := make([]string, 0, n)
	for _, h := range o.hostList {
		if len(picked) >= n {
			break
		}
		if o.anyTaskAllows(h) {
			picked = append(picked, h)
		}
	}
	has := func(name string) bool {
		for _, p := range picked {
			if p == name {
				return true
			}
		}
		return false
	}
	for i := range o.tasks {
		task := o.tasks[i]
		if len(task.AllowedHosts) == 0 {
			continue
		}
		covered := false
		for _, p := range picked {
			if task.AllowsHost(p) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		for _, h := range o.hostList {
			if task.AllowsHost(h) && !has(h) {
				picked = append(picked, h)
				break
			}
		}
	}
	return picked
}

// anyTaskAllows reports whether at least one of the run's tasks may run on
// the host.
func (o *Orchestrator) anyTaskAllows(hostName string) bool {
	for i := range o.tasks {
		if o.tasks[i].AllowsHost(hostName) {
			return true
		}
	}
	return false
}

// hasAvailableHostFor reports whether some worker host that the task allows
// is still available.
func (o *Orchestrator) hasAvailableHostFor(task TaskInfo) bool {
	hosts := o.workerHosts
	if len(hosts) == 0 {
		hosts = o.hostList
	}
	for _, h := range hosts {
		if task.AllowsHost(h) && !o.isHostUnavailable(h) {
			return true
		}
	}
	return false
}

// noHostResult is the failure recorded when no live host may run a task. It
// wraps what took one of the task's hosts out, so the caller sees that error's
// code.
func (o *Orchestrator) noHostResult(task TaskInfo) TaskResult {
	msg := "all hosts unavailable"
	if len(task.AllowedHosts) > 0 {
		msg = fmt.Sprintf("no available host allowed for this task (hosts: %v)", task.AllowedHosts)
	}
	err := stderrors.New(msg)
	if cause := o.dropCauseFor(task); cause != nil {
		err = fmt.Errorf("%s: %w", msg, cause)
	}
	now := time.Now()
	return TaskResult{
		TaskName:  task.Name,
		TaskIndex: task.Index,
		Command:   task.Command,
		Host:      NoHost,
		ExitCode:  1,
		Error:     err,
		StartTime: now,
		EndTime:   now,
	}
}

// dropCauseFor returns why the first of the hosts task allows left the run, or
// nil when none did.
func (o *Orchestrator) dropCauseFor(task TaskInfo) error {
	o.unavailableMu.Lock()
	defer o.unavailableMu.Unlock()
	for _, hostName := range o.workerHosts {
		if cause := o.dropCauses[hostName]; cause != nil && task.AllowsHost(hostName) {
			return cause
		}
	}
	return nil
}

// notRunResult is the failure recorded for a task no host ran. stopped is the
// caller's context error when it stopped the run, else nil. The error is the
// lock error of a host the task was waiting for, when there is one.
func (o *Orchestrator) notRunResult(task TaskInfo, stopped error) TaskResult {
	result := o.noHostResult(task)
	if stopped != nil {
		result.Error = errors.WrapWithCode(stopped, errors.ErrInterrupted,
			fmt.Sprintf("Stopped before '%s' started", task.Name),
			"Run the command again when you want it to run.")
	}
	for _, hostName := range o.workerHosts {
		err := o.lockError(hostName)
		if err == nil || !task.AllowsHost(hostName) {
			continue
		}
		if stopped == nil || errors.IsCode(err, errors.ErrInterrupted) {
			result.Host = hostName
			result.Error = err
			break
		}
	}
	return result
}

// failUnstarted shows a task no host ran as failed and returns its result
// (see notRunResult).
func (o *Orchestrator) failUnstarted(task TaskInfo, stopped error) TaskResult {
	result := o.notRunResult(task, stopped)
	if o.outputMgr != nil {
		o.outputMgr.TaskCompleted(result)
	}
	return result
}

// tasksWithoutResult returns the tasks no result was collected for.
func (o *Orchestrator) tasksWithoutResult() []TaskInfo {
	done := make(map[int]bool, len(o.results))
	for i := range o.results {
		done[o.results[i].TaskIndex] = true
	}
	var missing []TaskInfo
	for i := range o.tasks {
		if !done[o.tasks[i].Index] {
			missing = append(missing, o.tasks[i])
		}
	}
	return missing
}

// recordFirstTaskTime records the duration of the first task completed by a host.
// This is used to identify slow hosts and optimize work distribution.
func (o *Orchestrator) recordFirstTaskTime(hostName string, duration time.Duration) {
	o.hostTimeMu.Lock()
	defer o.hostTimeMu.Unlock()

	// Only record if this is the first task for this host
	if _, exists := o.hostFirstTaskTime[hostName]; exists {
		return
	}

	o.hostFirstTaskTime[hostName] = duration

	// Track the fastest first-task completion
	if o.fastestFirstTask == 0 || duration < o.fastestFirstTask {
		o.fastestFirstTask = duration
	}
}

// getSlowHostDelay returns a delay that slow hosts should wait before grabbing
// additional tasks. This gives fast hosts a chance to grab tasks first.
//
// The delay is based on how much slower this host was compared to the fastest:
// - If host took 2x as long as fastest, delay is 100% of fastest task time
// - If host took 1.5x as long, delay is 50% of fastest task time
// - If host is within 10% of fastest, no delay
//
// This delay only applies after the first task (when we have performance data).
func (o *Orchestrator) getSlowHostDelay(hostName string) time.Duration {
	o.hostTimeMu.Lock()
	defer o.hostTimeMu.Unlock()

	hostTime, exists := o.hostFirstTaskTime[hostName]
	if !exists || o.fastestFirstTask == 0 {
		return 0 // No data yet, no delay
	}

	// Calculate slowdown ratio
	ratio := float64(hostTime) / float64(o.fastestFirstTask)

	// No delay if within 10% of fastest
	if ratio < 1.1 {
		return 0
	}

	// Delay proportional to how slow the host is.
	// The delay should be long enough that fast hosts can finish their
	// current task and grab from the queue before the slow host does.
	//
	// For a host that's 1.5x slower: delay = (1.5 - 1.0) * fastest = 50% of fastest
	// For a host that's 2x slower: delay = (2.0 - 1.0) * fastest = 100% of fastest
	//
	// This gives fast hosts time to complete their current task and grab more work.
	delayFactor := ratio - 1.0
	if delayFactor > 1.0 {
		delayFactor = 1.0 // Cap at 100% of fastest time
	}

	return time.Duration(float64(o.fastestFirstTask) * delayFactor)
}

// GetOutputManager returns the output manager for external access.
func (o *Orchestrator) GetOutputManager() *OutputManager {
	return o.outputMgr
}

// runLocal executes tasks locally (sequentially) when there are no hosts:
// bare local execution, with no lock. With a local host in the global
// config, a local target gets it as its one host instead (see the CLI's
// resolveTargetHosts), so it never comes here.
func (o *Orchestrator) runLocal(ctx context.Context) (*Result, error) {
	// Determine TTY status for output manager
	isTTY := isTerminal()

	// Initialize output manager
	o.outputMgr = NewOutputManager(o.config.OutputMode, isTTY)
	defer o.outputMgr.Close()

	// Show all tasks as pending upfront (pass full TaskInfo for Index tracking)
	o.outputMgr.InitTasks(o.tasks)

	startTime := time.Now()

	// Create a local worker
	worker := &localWorker{
		orchestrator: o,
	}

	// Execute tasks sequentially
	for i := range o.tasks {
		task := o.tasks[i]
		// Check for cancellation
		if ctx.Err() != nil {
			break
		}

		result := worker.executeTask(ctx, task)
		o.results = append(o.results, result)

		// Check fail-fast
		if !result.Success() && o.config.FailFast {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		unstarted := o.tasksWithoutResult()
		for i := range unstarted {
			o.results = append(o.results, o.failUnstarted(unstarted[i], err))
		}
	}

	// Build final result
	duration := time.Since(startTime)
	return o.buildResult(duration, map[string]bool{"local": true}), nil
}

package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/output/formatters"
	"github.com/rileyhilliard/rr/internal/parallel"
	"github.com/rileyhilliard/rr/internal/parallel/logs"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
	"github.com/rileyhilliard/rr/internal/util"
)

// ParallelTaskOptions configures parallel task execution.
type ParallelTaskOptions struct {
	TaskName    string        // Name of the parallel task
	Host        string        // If set, only use this host
	Tag         string        // Filter hosts by tag
	Exclude     []string      // Hosts to leave out
	Stream      bool          // Force stream output mode
	Verbose     bool          // Force verbose output mode
	Quiet       bool          // Force quiet output mode
	FailFast    bool          // Stop on first failure (overrides task config)
	MaxParallel int           // Limit concurrency (overrides task config)
	NoLogs      bool          // Don't save output to log files
	DryRun      bool          // Show plan only, don't execute
	Local       bool          // Force local execution
	Timeout     time.Duration // Per-task timeout
	Args        []string      // Extra args forwarded to subtasks when forward_args is true
	Exclusive   *bool         // --exclusive, nil when it wasn't passed

	// Shards runs TaskName, a task with 'shards:', split into this many
	// subtasks. 0 runs a parallel task.
	Shards       int
	ProbeTimeout time.Duration // SSH connection timeout, 0 for the configured one
}

// RunParallelTask executes a parallel task group.
// Returns the aggregate exit code and any error.
func RunParallelTask(opts ParallelTaskOptions) (int, error) {
	start := time.Now()
	// Load and validate config, and decide local vs remote
	resolved, target, err := loadRunConfig(opts.Local, opts.Host, opts.Tag, opts.Exclude)
	if err != nil {
		return 1, err
	}

	sharded := opts.Shards > 0
	if sharded && target.local {
		return runWholeLocally(resolved.Project, opts)
	}

	task, subtasks, plan, err := planSubtasks(resolved, target, &opts)
	if err != nil {
		return 1, err
	}

	tasks := plan.tasks
	hostOrder, hosts, err := parallelHosts(resolved, target, opts)
	if err != nil {
		return 1, err
	}

	if err := applySubtaskHosts(tasks, target, hostOrder); err != nil {
		return 1, err
	}

	recordDurations := estimateDurations(tasks, opts.Args)

	// If dry run, just show the plan
	if opts.DryRun {
		renderDryRunPlan(opts.TaskName, task.Parallel, subtasks, tasks, hostOrder, hosts, opts.Exclude, task.Setup, resolved.Project.Tasks)
		return 0, nil
	}

	// Build parallel config. Workers sync through the same callbacks as a
	// single run, so invalidation, provenance and prune notices show up.
	syncNotices := &parallelSyncNotices{idleAfter: config.PruneIdleAfter(resolved)}
	parallelCfg := parallel.Config{
		LocalReason: target.reason,
		StartTime:   start,
		MaxParallel: task.MaxParallel,
		FailFast:    task.FailFast,
		OutputMode:  determineOutputMode(opts, task),
		SaveLogs:    !opts.NoLogs,
		Setup:       task.Setup,
		SyncOptions: syncNotices.optionsFor,
	}
	setParallelEventHooks(&parallelCfg, resolved.Project.Lock.Timeout)
	if sharded {
		parallelCfg.ProbeTimeout = opts.ProbeTimeout
	}
	parallelCfg.CheckTask = checkTaskTools(resolved)
	// Pull every subtask's files, pass or fail: a failed shard's junit and
	// coverage files are what you need to debug it. Skipped on Ctrl+C.
	puller := &subtaskPuller{hosts: hosts, localDir: resolved.ProjectRoot, pull: rrsync.Pull, notices: syncNotices}
	parallelCfg.AfterTask = puller.pullFiles

	// Apply CLI overrides
	if opts.FailFast {
		parallelCfg.FailFast = true
	}
	if opts.MaxParallel > 0 {
		parallelCfg.MaxParallel = opts.MaxParallel
	}
	if opts.Timeout > 0 {
		parallelCfg.Timeout = opts.Timeout
	}

	if opts.Timeout == 0 {
		parallelCfg.Timeout = taskTimeout(task)
	}

	// Set up log writer if enabled
	var logWriter *logs.LogWriter
	if parallelCfg.SaveLogs {
		logDir := resolved.Global.Logs.Dir
		if logDir == "" {
			logDir = "~/.rr/logs"
		}
		logWriter, err = logs.NewLogWriter(logDir, opts.TaskName)
		if err != nil {
			// Log creation failure is non-fatal, just disable logging
			logWriter = nil
		} else {
			parallelCfg.LogDir = logWriter.Dir()
		}
	}

	reportUnstarted := plan.reports.reportTasks(&parallelCfg, logWriter, resolved.ProjectRoot)

	// Run cleanup on old logs before execution
	if parallelCfg.SaveLogs {
		// Cleanup is best-effort, don't fail if it doesn't work
		_ = logs.Cleanup(resolved.Global.Logs)
	}

	if target.local && !PrettyMode() {
		emitLocalConnect(target)
	}

	// Create orchestrator with host priority order preserved
	orchestrator := parallel.NewOrchestrator(tasks, hosts, hostOrder, resolved, parallelCfg)

	result, stopped, err := executeParallel(orchestrator, syncNotices, logWriter, opts.TaskName)
	if err != nil {
		return errorExitCode(err), err
	}
	recordDurations(result.TaskResults)

	if sharded && !stopped && noHostReached(result) {
		if logWriter != nil {
			writeTaskLogs(logWriter, result, opts.TaskName)
		}
		return singleRunInstead(opts)
	}
	reportUnstarted()

	// Every subtask passed but the files aren't all here, so this is neither a
	// success nor a failed subtask. A single run ends the same way.
	if puller.interrupted.Load() && result.Success() {
		if logWriter != nil {
			writeTaskLogs(logWriter, result, opts.TaskName)
		}
		return 130, nil
	}

	return plan.reports.renderParallelResult(result, logWriter, opts.TaskName, target.reason, sharded), nil
}

// estimateDurations sets how long each subtask should take, from the project's
// earlier runs, so the long ones start first, each on a host that's quick at
// it. The func it returns records how
// long they took this time. A run with forwarded args does neither: it's
// usually a filtered one, and says nothing about the whole subtask.
func estimateDurations(tasks []parallel.TaskInfo, forwardedArgs []string) (record func([]parallel.TaskResult)) {
	if len(forwardedArgs) > 0 {
		return func([]parallel.TaskResult) {}
	}
	history := parallel.LoadHistory(config.ProjectBaseName())
	for i := range tasks {
		tasks[i].Estimate = history.Estimate(tasks[i].Name)
		tasks[i].HostEstimates = history.HostEstimates(tasks[i].Name)
	}
	return history.Record
}

// executeParallel runs the orchestrator until it finishes or Ctrl+C or SIGTERM
// stops it, which stopped reports. When it was stopped before any subtask
// started, it saves the logs and returns the INTERRUPTED error.
func executeParallel(orchestrator *parallel.Orchestrator, syncNotices *parallelSyncNotices, logWriter *logs.LogWriter, taskName string) (result *parallel.Result, stopped bool, err error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	defer func() {
		signal.Stop(sigChan)
		close(sigChan)
		<-done
	}()
	go func() {
		defer close(done)
		if _, ok := <-sigChan; !ok {
			return
		}
		cancel()
		forceQuitOnNextStop(sigChan)
	}()

	result, err = orchestrator.Run(ctx)
	syncNotices.flush()
	if err != nil {
		return nil, false, err
	}
	stopped = ctx.Err() != nil
	if stopErr := interruptedBeforeRunning(ctx, result); stopErr != nil {
		if logWriter != nil {
			writeTaskLogs(logWriter, result, taskName)
		}
		return result, stopped, stopErr
	}
	return result, stopped, nil
}

// parallelHosts returns the hosts the run may use, in config priority order
// (none for a bare local target), narrowed by --host and --tag.
func parallelHosts(resolved *config.ResolvedConfig, target execTarget, opts ParallelTaskOptions) ([]string, map[string]config.Host, error) {
	hostOrder, hosts, err := resolveTargetHosts(resolved, target, opts.Host)
	if err != nil || opts.Tag == "" {
		return hostOrder, hosts, err
	}
	hosts, hostOrder = filterHostsByTag(hosts, hostOrder, opts.Tag)
	if len(hosts) == 0 {
		return nil, nil, errors.New(errors.ErrConfig,
			fmt.Sprintf("No hosts found with tag '%s'", opts.Tag),
			"Check your host tags in ~/.rr/config.yaml.")
	}
	return hostOrder, hosts, nil
}

// planSubtasks works out what the run consists of: the parallel task (for a
// sharded task, the group its shards form), the tasks it names once nested
// groups are flattened, and one TaskInfo per command. It rewrites forwarded
// path args in opts to project-relative form.
func planSubtasks(resolved *config.ResolvedConfig, target execTarget, opts *ParallelTaskOptions) (*config.TaskConfig, []config.Subtask, *subtaskPlan, error) {
	task, err := config.GetTask(resolved.Project, opts.TaskName)
	if err != nil {
		return nil, nil, nil, err
	}

	var subtasks []config.Subtask
	switch {
	case opts.Shards > 0:
		subtasks = []config.Subtask{config.SplitSubtask(opts.TaskName, task)}
		task = shardGroup(opts.TaskName, task)
	case !config.IsParallelTask(task):
		return nil, nil, nil, errors.New(errors.ErrConfig,
			fmt.Sprintf("Task '%s' is not a parallel task", opts.TaskName),
			"Parallel tasks must have a 'parallel' field with subtask names.")
	default:
		subtasks, err = config.FlattenSubtasks(opts.TaskName, resolved.Project.Tasks)
		if err != nil {
			return nil, nil, nil, errors.WrapWithCode(err, errors.ErrConfig,
				"Failed to flatten parallel tasks",
				"Check for circular references or missing tasks.")
		}
	}

	rewriteForwardArgs(resolved, task, opts)
	infos, err := buildSubtaskPlan(resolved.Project, task, subtasks, opts.Args, shardPolicy{override: opts.Shards, whole: target.local})
	if err != nil {
		return nil, nil, nil, err
	}
	for i := range infos.tasks {
		infos.tasks[i].Exclusive = exclusiveOr(opts.Exclusive, infos.tasks[i].Exclusive)
	}
	return task, subtasks, infos, nil
}

// setParallelEventHooks makes structured mode report re-queues, lock waits and
// lock warnings as events, the way a single run does, and turns off human
// progress: stdout then carries only the subtasks' output. An explicit stream
// or verbose mode still prints task output. Pretty mode needs no hooks, since
// the output manager prints these as warning lines above its live display.
// lockTimeout is how long a worker waits for a host's lock.
func setParallelEventHooks(cfg *parallel.Config, lockTimeout time.Duration) {
	if PrettyMode() {
		return
	}
	if cfg.OutputMode == parallel.OutputProgress || cfg.OutputMode == parallel.OutputQuiet {
		cfg.OutputMode = parallel.OutputNone
	}
	cfg.OnRequeue = requeuedEvent
	cfg.OnLockWait = func(hostName string, wait lock.Wait, whySharedDir string) {
		lockWaitNotice{host: hostName, wait: wait, timeout: lockTimeout, whySharedDir: whySharedDir}.emit()
	}
	cfg.OnLockWarn = func(hostName, msg string) { lockWarn(hostName)(msg) }
	cfg.OnYield = lockYieldedEvent
	cfg.OnHostSlow = func(hostName string) { hostSlowEvent("lock", hostName) }
	cfg.OnPullsOverlap = pullsOverlapEvent
}

// Workers finish in any order. Each writes its own slot, indexed by
// TaskIndex, and the final report reads them after all workers have joined.
type taskReports []taskReport

type taskReport struct {
	name    string // configured task name, empty for rr run
	task    *config.TaskConfig
	sharded bool
	outcome formatters.Outcome
	rerun   string
}

func (r *taskReport) parse(result parallel.TaskResult, projectRoot string) {
	r.outcome = formatters.ParseRunOutcome(result.Command, projectRoot, result.Output)
	if !result.Success() || r.outcome.HidesFailure(result.ExitCode) {
		r.rerun = rerunCommand(r.name, r.task, result.Command, projectRoot, r.outcome.Failures)
	}
}

// reportTasks makes a run report each subtask while the others still run:
// its log fills as it writes, and in structured mode an event says when it
// ended. Agents follow long runs with these. logWriter is nil without logs.
// Subtasks that never started are held back for reportUnstarted, since a
// sharded run that reached no host runs the suite another way.
func (reports taskReports) reportTasks(cfg *parallel.Config, logWriter *logs.LogWriter, projectRoot string) (reportUnstarted func()) {
	var firstStart sync.Once
	cfg.OpenLog = func(task parallel.TaskInfo) io.WriteCloser {
		firstStart.Do(func() { subtasksStartedEvent(logWriter, len(reports)) })
		if logWriter == nil {
			return nil
		}
		f, err := logWriter.OpenTask(task.Name, task.Index)
		if err != nil {
			return nil // writeTaskLogs warns when the log can't be saved
		}
		return f
	}

	report := func(result parallel.TaskResult) {
		logPath := ""
		if logWriter != nil {
			// The log filled while it ran, but a failed write there goes
			// unnoticed. This writes the whole output again and says if it can't.
			if logWriter.WriteTask(result.TaskName, result.TaskIndex, result.Output) == nil {
				logPath = logs.TaskLogPath(logWriter.Dir(), result.TaskName, result.TaskIndex)
			}
		}
		slot := &reports[result.TaskIndex]
		slot.parse(result, projectRoot)
		subtaskDoneEvent(result, logPath, slot)
	}
	var mu sync.Mutex
	var unstarted []parallel.TaskResult
	cfg.OnTaskDone = func(result parallel.TaskResult) {
		if result.Ran {
			report(result)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		unstarted = append(unstarted, result)
	}
	return func() {
		mu.Lock()
		defer mu.Unlock()
		for i := range unstarted {
			report(unstarted[i])
		}
		unstarted = nil
	}
}

// subtasksStartedEvent emits the exec/started event of a parallel run, once
// its first subtask starts.
func subtasksStartedEvent(logWriter *logs.LogWriter, total int) {
	if PrettyMode() {
		return
	}
	details := map[string]interface{}{"total": total}
	if logWriter != nil {
		details["log_dir"] = logWriter.Dir()
	}
	WritePhaseEvent(PhaseEvent{Type: "phase", Phase: "exec", Status: "started", Details: details})
}

// subtaskDoneEvent emits the exec/complete or exec/failed event of a subtask.
func subtaskDoneEvent(result parallel.TaskResult, logPath string, report *taskReport) {
	if PrettyMode() {
		return
	}
	event := PhaseEvent{
		Type:     "phase",
		Phase:    "exec",
		Status:   "complete",
		Host:     result.Host,
		Duration: result.Duration.Seconds(),
		ExitCode: &result.ExitCode,
		Details:  map[string]interface{}{"task": result.TaskName},
	}
	hidden := result.Success() && report.outcome.HidesFailure(result.ExitCode)
	if !result.Success() || hidden {
		event.Status = "failed"
		event.Details = failureDetails(&result, report, maxEventFailures)
		if result.Error != nil {
			event.Error = ErrorToJSON(result.Error).Message
		}
		if logPath != "" {
			event.Details["log_file"] = logPath
		}
	}
	addSubtaskSlot(event.Details, &result)
	WritePhaseEvent(event)
}

// addSubtaskSlot adds the slot a subtask had to details, on a host that has
// several.
func addSubtaskSlot(details map[string]interface{}, result *parallel.TaskResult) {
	if slot, ok := result.SlotToReport(); ok {
		details["slot"], details["slots"] = slot.Index, slot.Count
	}
}

// interruptedBeforeRunning returns the INTERRUPTED error when the user stopped
// the run (ctx cancelled) before any subtask started, usually while every host
// was locked: the run then fails the way a single run's interrupted lock wait
// does, exit 130, rather than as failed subtasks an agent would retry. It
// returns nil when any subtask ended another way (ran, failed to connect), and
// the result is reported as usual.
func interruptedBeforeRunning(ctx context.Context, result *parallel.Result) error {
	if ctx.Err() == nil || len(result.TaskResults) == 0 {
		return nil
	}
	for i := range result.TaskResults {
		if result.TaskResults[i].Ran || !errors.IsCode(result.TaskResults[i].Error, errors.ErrInterrupted) {
			return nil
		}
	}
	return result.TaskResults[0].Error
}

// renderParallelResult writes the logs and reports the run's result.
// localReason is the target's reason when it was local (see execTarget),
// recorded as details.local_reason; empty for a remote target. repeated is for
// the runs of --repeat and for shards.
func (reports taskReports) renderParallelResult(result *parallel.Result, logWriter *logs.LogWriter, taskName, localReason string, repeated bool) int {
	if logWriter != nil {
		writeTaskLogs(logWriter, result, taskName)
	}

	logDir := ""
	if logWriter != nil {
		logDir = logWriter.Dir()
	}

	outcomes := make([]formatters.Outcome, len(result.TaskResults))
	for i := range result.TaskResults {
		outcomes[i] = reports[result.TaskResults[i].TaskIndex].outcome
	}
	noTests := reports.tasksWithoutTests(result)
	details := map[string]interface{}{}
	if len(noTests) > 0 {
		details["no_tests"] = true
		details["no_tests_tasks"] = noTests
		addNoTestsMessage(details, "")
	}
	hidden := tasksHidingFailure(result, outcomes)
	exitCode := 0
	switch {
	case result.Stopped:
		exitCode = 130 // as when Ctrl+C stops a single run
	case !result.Success():
		exitCode = 1
	}

	if PrettyMode() {
		parallel.RenderSummary(result, outcomes, logDir, repeated)
		warnNoTests(details)
		if len(hidden) > 0 {
			warnHiddenFailure(map[string]interface{}{
				"piped_exit_code":       true,
				"piped_exit_code_tasks": hidden,
			})
		}
	} else {
		details["total"] = result.Passed + result.Failed + result.Skipped
		details["passed"] = result.Passed
		details["failed"] = result.Failed
		details["hosts"] = subtasksPerHost(result)
		details["timing"] = result.Timing
		if result.Skipped > 0 {
			details["skipped"] = result.Skipped
		}
		if summary, ok := formatters.TotalSummary(outcomes); ok {
			details["summary"] = summary
		}
		if logDir != "" {
			details["log_dir"] = logDir
		}
		if result.Stopped {
			details["error"] = ErrorToJSON(errors.New(errors.ErrInterrupted,
				"rr was stopped (Ctrl+C or SIGTERM) before the run was done",
				"Run the command again when you want it to finish."))
		}
		if localReason != "" {
			details["local_reason"] = localReason
		}
		if result.Failed > 0 || len(hidden) > 0 {
			details["failures"] = reports.extractTaskFailures(result, logDir)
		}
		if lost := tasksThatLostTheirLock(result); len(lost) > 0 {
			details[lostLockDetail] = true
			details["lock_lost_tasks"] = lost
		}
		if len(hidden) > 0 {
			details["piped_exit_code"] = true
			details["piped_exit_code_tasks"] = hidden
		}
		WritePhaseEvent(PhaseEvent{
			Type:     "result",
			Duration: result.Duration.Seconds(),
			Status:   map[bool]string{true: "success", false: "failed"}[result.Success() && len(hidden) == 0],
			ExitCode: &exitCode,
			Details:  details,
		})
	}

	return exitCode
}

// subtasksPerHost counts the subtasks that ran on each host, so a caller can
// see whether the run spread out. Ones that never started aren't counted.
func subtasksPerHost(result *parallel.Result) map[string]int {
	counts := make(map[string]int)
	for i := range result.TaskResults {
		if result.TaskResults[i].Ran {
			counts[result.TaskResults[i].Host]++
		}
	}
	return counts
}

const maxOutputTailLines = 20
const maxFailureMessageLen = 500
const maxEventFailures = 5

// A filter can legitimately leave some shards empty. A match on any
// sibling settles the question for that suite, even inside a larger group.
func (reports taskReports) tasksWithoutTests(result *parallel.Result) []string {
	matched := make(map[string]bool)
	for _, report := range reports {
		if s := report.outcome.Summary; report.sharded && s != nil && s.Passed+s.Failed+s.Errors > 0 {
			matched[report.name] = true
		}
	}
	var names []string
	for i := range result.TaskResults {
		tr := &result.TaskResults[i]
		report := &reports[tr.TaskIndex]
		if report.outcome.NoTests && !matched[report.name] {
			names = append(names, tr.TaskName)
		}
	}
	return names
}

// tasksThatLostTheirLock names the subtasks whose host went to another run while
// they were on it, whatever came of them.
func tasksThatLostTheirLock(result *parallel.Result) []string {
	var names []string
	for i := range result.TaskResults {
		if result.TaskResults[i].LockLost {
			names = append(names, result.TaskResults[i].TaskName)
		}
	}
	return names
}

// tasksHidingFailure names the subtasks that count as passed because of their
// exit code, but had failed tests behind a pipe.
func tasksHidingFailure(result *parallel.Result, outcomes []formatters.Outcome) []string {
	var names []string
	for i := range result.TaskResults {
		tr := &result.TaskResults[i]
		if tr.Success() && outcomes[i].HidesFailure(tr.ExitCode) {
			names = append(names, tr.TaskName)
		}
	}
	return names
}

// extractTaskFailures builds structured failure info for machine-mode output.
// When logDir is non-empty, each failure carries the path of its saved log.
func (reports taskReports) extractTaskFailures(result *parallel.Result, logDir string) []map[string]interface{} {
	var failures []map[string]interface{}
	for i := range result.TaskResults {
		tr := &result.TaskResults[i]
		report := &reports[tr.TaskIndex]
		if tr.Success() && !report.outcome.HidesFailure(tr.ExitCode) {
			continue
		}
		entry := failureDetails(tr, report, 0)
		entry["host"] = tr.Host
		entry["exit_code"] = tr.ExitCode
		addSubtaskSlot(entry, tr)
		if tr.Error != nil {
			entry["error"] = ErrorToJSON(tr.Error)
		}
		if logDir != "" {
			entry["log_file"] = logs.TaskLogPath(logDir, tr.TaskName, tr.TaskIndex)
		}

		failures = append(failures, entry)
	}
	return failures
}

// failureDetails supplies both the live event and its final failure entry.
// Only the event limits the number of tests.
func failureDetails(tr *parallel.TaskResult, report *taskReport, limit int) map[string]interface{} {
	entry := map[string]interface{}{"task": tr.TaskName}
	if tr.Success() && report.outcome.HidesFailure(tr.ExitCode) {
		entry["piped_exit_code"] = true
	}
	if report.rerun != "" {
		entry["rerun"] = report.rerun
	}
	if parsed := report.outcome.Failures; len(parsed) > 0 {
		if limit > 0 && len(parsed) > limit {
			entry["more_failures"] = len(parsed) - limit
			parsed = parsed[:limit]
		}
		entry["tests"] = failureEntries(parsed)
	} else if len(tr.Output) > 0 {
		lines := strings.Split(strings.TrimSpace(string(formatters.StripANSI(tr.Output))), "\n")
		entry["output_tail"] = strings.Join(lines[max(0, len(lines)-maxOutputTailLines):], "\n")
	}
	return entry
}

// rewriteForwardArgs rewrites local absolute path args to project-relative
// form so they resolve after each worker cds into its host's project dir.
// Skipped for --local runs, where local paths are already correct.
func rewriteForwardArgs(resolved *config.ResolvedConfig, task *config.TaskConfig, opts *ParallelTaskOptions) {
	if task.ForwardArgs && !opts.Local {
		opts.Args = rewriteArgsForHosts(resolved, opts.Args)
	}
}

// rewriteArgsForHosts returns args with local absolute paths in the project
// made relative to it, and says so when there were any.
func rewriteArgsForHosts(resolved *config.ResolvedConfig, args []string) []string {
	if len(args) == 0 || resolved.ProjectRoot == "" || !config.ResolveRewritePaths(resolved) {
		return args
	}
	rewritten, n := RewriteArgsToRelative(args, resolved.ProjectRoot)
	if n == 0 {
		return args
	}
	announcePathRewrites(n, resolved.ProjectRoot, ".")
	return rewritten
}

// applySubtaskHosts settles subtask host restrictions for the run. A local
// target (--local, local mode) runs every subtask here by explicit choice,
// so it drops their restrictions, as it overrides the project's hosts: list
// (a shared config can't name each person's local host). Otherwise every
// restricted subtask needs one of its hosts in the run: without this check
// the scheduler would have nowhere to send it, and the run would end with a
// "no available host" failure after the other subtasks finished.
func applySubtaskHosts(tasks []parallel.TaskInfo, target execTarget, hostOrder []string) error {
	if target.local {
		for i := range tasks {
			tasks[i].AllowedHosts = nil
		}
		return nil
	}
	return checkSubtaskHosts(tasks, hostOrder)
}

// checkSubtaskHosts fails when a restricted subtask has none of its allowed
// hosts among the hosts selected for this run.
func checkSubtaskHosts(tasks []parallel.TaskInfo, hostOrder []string) error {
	for i := range tasks {
		t := &tasks[i]
		if len(t.AllowedHosts) == 0 {
			continue
		}
		ok := false
		for _, h := range hostOrder {
			if t.AllowsHost(h) {
				ok = true
				break
			}
		}
		if !ok {
			return errors.New(errors.ErrConfig,
				fmt.Sprintf("Subtask '%s' can't run on the selected host(s): %s", t.Name, util.JoinOrNone(hostOrder)),
				fmt.Sprintf("This subtask is restricted to: %s. Drop --host/--tag/--exclude-host or include one of those hosts.", util.JoinOrNone(t.AllowedHosts)))
		}
	}
	return nil
}

type subtaskPlan struct {
	tasks   []parallel.TaskInfo
	reports taskReports
}

// buildSubtaskPlan constructs the TaskInfo list for the flattened subtasks.
// When forwardTask.ForwardArgs is true, args are substituted into each
// subtask's {args} placeholder or appended (shell-quoted) to simple commands.
// {args:-default} defaults apply even when no args are forwarded.
// Multi-step subtasks cannot accept forwarded args.
//
// A subtask with 'shards:' expands to one TaskInfo per shard, as policy says.
func buildSubtaskPlan(proj *config.Config, forwardTask *config.TaskConfig, subtasks []config.Subtask, args []string, policy shardPolicy) (*subtaskPlan, error) {
	plan := &subtaskPlan{}
	for _, entry := range subtasks {
		subtaskName := entry.Name
		subtask, err := config.GetTask(proj, subtaskName)
		if err != nil {
			return nil, err
		}

		forwarded := args
		if !forwardTask.ForwardArgs {
			forwarded = nil // still expands {args:-default} placeholders
		}
		exclusive := entry.Exclusive
		if subtask.ArgsPickTests(forwarded, policy.override) {
			exclusive = entry.ExclusiveWithArgs
		}
		if split := policy.shardsFor(subtask, forwarded); split > 0 {
			infos, err := shardInfos(subtaskName, subtask, split, forwarded, len(plan.tasks))
			if err != nil {
				return nil, err
			}
			for i := range infos {
				infos[i].Exclusive = exclusive
				plan.tasks = append(plan.tasks, infos[i])
				plan.reports = append(plan.reports, taskReport{name: subtaskName, task: subtask, sharded: true})
			}
			continue
		}

		cmd := subtask.Run
		if cmd == "" && len(subtask.Steps) > 0 {
			cmd = buildStepsCommand(subtask.Steps)
		}

		if forwardTask.ForwardArgs && len(args) > 0 && len(subtask.Steps) > 0 {
			return nil, errors.New(errors.ErrConfig,
				fmt.Sprintf("subtask '%s' uses steps and cannot accept forwarded args", subtaskName),
				"remove forward_args from the parent task or convert the subtask to a single run command")
		}

		if subtask.Run != "" {
			cmd, err = exec.ApplyTaskArgs(subtask.SingleRun(), forwarded)
			if err != nil {
				return nil, errors.New(errors.ErrConfig,
					fmt.Sprintf("subtask '%s' is a compound command and has no {args} placeholder for forwarded args", subtaskName),
					"Add an {args} placeholder to the subtask's run command where the arguments belong.")
			}
		}

		plan.reports = append(plan.reports, taskReport{name: subtaskName, task: subtask})
		plan.tasks = append(plan.tasks, parallel.TaskInfo{
			Name:         subtaskName,
			Index:        len(plan.tasks),
			Command:      cmd,
			Env:          subtask.Env,
			Setup:        subtask.Setup,
			AllowedHosts: subtask.Hosts,
			Pull:         subtask.SinglePull(),
			Require:      subtask.Require,
			Timeout:      taskTimeout(subtask),
			Exclusive:    exclusive,
		})
	}
	return plan, nil
}

// requeuedEvent reports a subtask that has to go to another host, and why.
// taskName is empty when that host left no subtask to move.
func requeuedEvent(taskName, hostName string, reason parallel.RequeueReason, cause error) {
	details := map[string]interface{}{"reason": reason}
	if taskName != "" {
		details["task"] = taskName
	}
	if cause != nil {
		details["error"] = ErrorToJSON(cause)
	}
	WritePhaseEvent(PhaseEvent{
		Type:    "phase",
		Phase:   "connect",
		Status:  "warn",
		Host:    hostName,
		Details: details,
	})
}

// pullsOverlapEvent says that subtasks wait for each other on a host with room
// for both, because they pull the same files.
func pullsOverlapEvent(taskName, msg string) {
	WritePhaseEvent(PhaseEvent{
		Type:    "phase",
		Phase:   "pull",
		Status:  "warn",
		Details: map[string]interface{}{"task": taskName, "message": msg},
	})
}

// parallelSyncNotices hands parallel workers the same sync callbacks a single
// run uses. Workers sync concurrently, so callbacks are serialized. Structured
// mode emits the sync phase events right away, with the host set since a sync
// is for all the host's subtasks. Pretty mode holds the lines, and those of
// pulls (see subtaskPuller), until flush, because printing under the live
// progress display garbles it.
type parallelSyncNotices struct {
	idleAfter time.Duration // SyncOptions.PruneIdleAfter for every host

	mu      sync.Mutex
	pending []func()
}

// optionsFor returns the sync options for one host's sync.
func (n *parallelSyncNotices) optionsFor(hostName string) *rrsync.SyncOptions {
	if !PrettyMode() {
		base := structuredSyncOptions(hostName, n.idleAfter)
		return &rrsync.SyncOptions{
			Invalidated: func(dir, lockfile string) { n.now(func() { base.Invalidated(dir, lockfile) }) },
			Warn:        func(w rrsync.SyncWarning) { n.now(func() { base.Warn(w) }) },
			Pruned:      func(p rrsync.PrunedDir) { n.now(func() { base.Pruned(p) }) },

			PruneIdleAfter: base.PruneIdleAfter,
		}
	}
	base := prettySyncOptions(n.idleAfter)
	return &rrsync.SyncOptions{
		Invalidated: func(dir, lockfile string) { n.later(func() { base.Invalidated(dir, lockfile) }) },
		Warn:        func(w rrsync.SyncWarning) { n.later(func() { base.Warn(w) }) },
		Pruned:      func(p rrsync.PrunedDir) { n.later(func() { base.Pruned(p) }) },

		PruneIdleAfter: base.PruneIdleAfter,
	}
}

func (n *parallelSyncNotices) now(fn func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	fn()
}

func (n *parallelSyncNotices) later(fn func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.pending = append(n.pending, fn)
}

// flush prints any held pretty-mode notices. Call it after the run's live
// display has closed.
func (n *parallelSyncNotices) flush() {
	n.mu.Lock()
	pending := n.pending
	n.pending = nil
	n.mu.Unlock()
	for _, fn := range pending {
		fn()
	}
}

// writeTaskLogs writes task outputs to log files, warning on errors.
// Errors are non-fatal since tasks already completed successfully.
func writeTaskLogs(logWriter *logs.LogWriter, result *parallel.Result, taskName string) {
	var logErrors []error
	for i := range result.TaskResults {
		tr := &result.TaskResults[i]
		if err := logWriter.WriteTask(tr.TaskName, tr.TaskIndex, tr.Output); err != nil {
			logErrors = append(logErrors, err)
		}
	}
	if err := logWriter.WriteSummary(result, taskName); err != nil {
		logErrors = append(logErrors, err)
	}
	if err := logWriter.Close(); err != nil {
		logErrors = append(logErrors, err)
	}
	// Warn if log writing failed
	if len(logErrors) > 0 {
		fmt.Fprintf(os.Stderr, "Warning: couldn't save some log files (%d errors)\n", len(logErrors))
	}
}

// determineOutputMode determines the output mode based on options and task config.
func determineOutputMode(opts ParallelTaskOptions, task *config.TaskConfig) parallel.OutputMode {
	// CLI flags take precedence
	if opts.Stream {
		return parallel.OutputStream
	}
	if opts.Verbose {
		return parallel.OutputVerbose
	}
	if opts.Quiet {
		return parallel.OutputQuiet
	}

	// Task-level output config
	if task.Output != "" {
		switch task.Output {
		case config.TaskOutputStream:
			return parallel.OutputStream
		case config.TaskOutputVerbose:
			return parallel.OutputVerbose
		case config.TaskOutputQuiet:
			return parallel.OutputQuiet
		case config.TaskOutputProgress:
			return parallel.OutputProgress
		}
	}

	// Default to progress
	return parallel.OutputProgress
}

// buildStepsCommand builds a command that runs all steps in sequence.
func buildStepsCommand(steps []config.TaskStep) string {
	if len(steps) == 0 {
		return ""
	}
	if len(steps) == 1 {
		return steps[0].Run
	}

	// Wrap each step in a subshell to isolate failures and prevent
	// shell metacharacters from breaking the command chain
	parts := make([]string, len(steps))
	for i, step := range steps {
		parts[i] = fmt.Sprintf("(%s)", step.Run)
	}
	return strings.Join(parts, " && ")
}

// filterHostsByTag filters hosts to only those with the specified tag.
// Preserves the priority order from hostOrder.
func filterHostsByTag(hosts map[string]config.Host, hostOrder []string, tag string) (map[string]config.Host, []string) {
	filtered := make(map[string]config.Host)
	filteredOrder := make([]string, 0, len(hostOrder))

	for _, name := range hostOrder {
		host, ok := hosts[name]
		if !ok {
			continue
		}
		for _, t := range host.Tags {
			if t == tag {
				filtered[name] = host
				filteredOrder = append(filteredOrder, name)
				break
			}
		}
	}
	return filtered, filteredOrder
}

// printEstimates shows how long each host that may run the task should take,
// and how many runs there say so.
func printEstimates(task *parallel.TaskInfo, hostOrder []string) {
	var estimates []string
	for _, name := range hostOrder {
		estimate := task.EstimateOn(name)
		if !task.AllowsHost(name) || estimate.Duration <= 0 {
			continue
		}
		basis := "no runs there, task average"
		switch {
		case estimate.Samples == 1:
			basis = "1 run"
		case estimate.Samples > 1:
			basis = fmt.Sprintf("%d runs", estimate.Samples)
		}
		estimates = append(estimates, fmt.Sprintf("%s %s (%s)", name, estimate.Duration.Round(100*time.Millisecond), basis))
	}
	if len(estimates) > 0 {
		fmt.Printf("     expected: %s\n", strings.Join(estimates, ", "))
	}
}

// renderDryRunPlan shows what would be executed without actually running.
func renderDryRunPlan(taskName string, originalRefs []string, subtasks []config.Subtask, tasks []parallel.TaskInfo, hostOrder []string, hosts map[string]config.Host, excluded []string, setup string, allTasks map[string]config.TaskConfig) {
	fmt.Printf("Dry run for task: %s\n\n", taskName)

	setups := []string{setup}
	for i := range tasks {
		if !slices.Contains(setups, tasks[i].Setup) {
			setups = append(setups, tasks[i].Setup)
		}
	}
	if setups = slices.DeleteFunc(setups, func(s string) bool { return s == "" }); len(setups) > 0 {
		fmt.Println("Setup (runs once per host):")
		for _, s := range setups {
			fmt.Printf("  $ %s\n", s)
		}
		fmt.Println()
	}

	// Check if any expansion happened
	wasExpanded := len(originalRefs) != len(subtasks)
	if wasExpanded {
		fmt.Println("Task expansion:")
		for _, ref := range originalRefs {
			if refTask, ok := allTasks[ref]; ok && len(refTask.Parallel) > 0 {
				// This was a nested parallel task - show its direct subtasks
				fmt.Printf("  %s -> [%s]\n", ref, strings.Join(refTask.Parallel, ", "))
			} else {
				fmt.Printf("  %s\n", ref)
			}
		}
		fmt.Println()
	}

	fmt.Printf("Tasks to execute (%d total):\n", len(tasks))
	for i := range tasks {
		task := &tasks[i]
		fmt.Printf("  %d. %s", i+1, task.Name)
		if task.Exclusive {
			fmt.Print(" (exclusive)")
		}
		if len(task.AllowedHosts) > 0 {
			fmt.Printf(" (only on: %s)", strings.Join(task.AllowedHosts, ", "))
		}
		fmt.Println()
		if task.Command != "" {
			fmt.Printf("     $ %s\n", task.Command)
		}
		printEstimates(task, hostOrder)
	}

	fmt.Println()
	fmt.Println("Available hosts:")
	if len(hostOrder) == 0 {
		fmt.Println("  (local execution)")
	} else {
		for _, name := range hostOrder {
			fmt.Printf("  - %s", name)
			if len(hosts[name].Tags) > 0 {
				fmt.Printf(" [%s]", hosts[name].Tags)
			}
			fmt.Println()
		}
	}
	printExcludedHosts(excluded)

	fmt.Println()
	fmt.Println("No changes made (dry run).")
}

// GetGlobalLogsConfig returns the logs config from global config for CLI commands.
func GetGlobalLogsConfig() config.LogsConfig {
	global, err := config.LoadGlobal()
	if err != nil {
		return config.LogsConfig{Dir: "~/.rr/logs", KeepRuns: 10}
	}
	return global.Logs
}

// ExpandLogsDir expands ~ in a logs directory path.
func ExpandLogsDir(dir string) string {
	if len(dir) > 0 && dir[0] == '~' {
		home, err := os.UserHomeDir()
		if err != nil {
			return dir
		}
		return home + dir[1:]
	}
	return dir
}

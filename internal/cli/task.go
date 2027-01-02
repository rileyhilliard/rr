package cli

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/deps"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/output"
	"github.com/rileyhilliard/rr/internal/parallel"
	"github.com/rileyhilliard/rr/internal/parallel/logs"
	"github.com/rileyhilliard/rr/internal/ui"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/spf13/cobra"
)

// tasksJSON flag for JSON output
var tasksJSON bool

// TasksOutput represents the JSON output for tasks command.
type TasksOutput struct {
	Tasks []TaskInfo `json:"tasks"`
}

// TaskInfo represents a single task in JSON output.
type TaskInfo struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Type        string   `json:"type"` // "single", "multi-step", "parallel"
	Command     string   `json:"command,omitempty"`
	Steps       []string `json:"steps,omitempty"`
	Subtasks    []string `json:"subtasks,omitempty"`
	Hosts       []string `json:"hosts,omitempty"`
	Shards      int      `json:"shards,omitempty"` // runs with no args split this many ways
	// ShardWithArgs says that runs with args split too.
	ShardWithArgs bool `json:"shard_with_args,omitempty"`
	// Exclusive says that a run of the task needs its host to itself, because of
	// its own exclusive or a dependency's.
	Exclusive bool `json:"exclusive,omitempty"`
	// ExclusiveWithArgs is false when a run with args shares the host instead, and
	// else left out.
	ExclusiveWithArgs *bool `json:"exclusive_with_args,omitempty"`
}

// TaskOptions holds options for task execution.
type TaskOptions struct {
	TaskName     string
	Args         []string      // Extra arguments to append to task command
	Host         string        // Preferred host name
	Tag          string        // Filter hosts by tag
	Exclude      []string      // Hosts to leave out
	ProbeTimeout time.Duration // Override SSH probe timeout
	SkipSync     bool          // If true, skip sync phase
	SkipLock     bool          // If true, skip locking
	DryRun       bool          // If true, show what would be done without doing it
	WorkingDir   string        // Override local working directory
	Quiet        bool          // If true, minimize output
	Local        bool          // If true, force local execution (skip remote hosts)
	SkipDeps     bool          // If true, skip dependencies and run only this task
	From         string        // If set, start from this task in the dependency chain
	Tail         int           // Print the last N lines of the run log after completion
	TTY          bool          // Give each command a terminal (--tty)
	Exclusive    *bool         // --exclusive, nil when it wasn't passed
}

// taskHostError refuses a task pinned to hosts other than hostName, and says
// how to run it: on a host it allows, or here with --local, which overrides
// the pin.
func taskHostError(taskName string, task *config.TaskConfig, hostName string) error {
	suggestion := fmt.Sprintf("This task is restricted to: %s. Run it with --host %s, or with --local to run it on this machine anyway.",
		util.JoinOrNone(task.Hosts), task.Hosts[0])
	return errors.New(errors.ErrConfig,
		fmt.Sprintf("Task '%s' can't run on host '%s'", taskName, hostName),
		suggestion)
}

// RunTask executes a named task from the configuration.
// This handles the full workflow: connect, sync, lock, execute.
func RunTask(opts TaskOptions) (int, error) {
	// Setup common workflow phases (config, connect, sync, lock)
	wf, err := SetupWorkflow(WorkflowOptions{
		Host:         opts.Host,
		Tag:          opts.Tag,
		Exclude:      opts.Exclude,
		ProbeTimeout: opts.ProbeTimeout,
		SkipSync:     opts.SkipSync,
		SkipLock:     opts.SkipLock,
		WorkingDir:   opts.WorkingDir,
		Quiet:        opts.Quiet,
		Local:        opts.Local,
		Command:      opts.TaskName,
		TaskName:     opts.TaskName, // For task-specific requirements
		TTY:          opts.TTY,
		Exclusive:    opts.Exclusive,
		SkipDeps:     opts.SkipDeps,
		From:         opts.From,
	})
	if err != nil {
		return 1, err
	}
	defer wf.Close()

	// Get the task from loaded config
	// Get host config from global hosts if connected to a remote host
	var hostCfg *config.Host
	if !wf.Conn.IsLocal {
		if h, ok := wf.Resolved.Global.Hosts[wf.Conn.Name]; ok {
			hostCfg = &h
		}
	}
	task, mergedEnv, err := config.GetTaskWithMergedEnv(wf.Resolved.Project, opts.TaskName, hostCfg)
	if err != nil {
		return 1, err
	}

	// Verify task is allowed on the connected host
	if err := checkTaskHost(wf, opts.TaskName); err != nil {
		return 1, err
	}

	// Validate args are only used with single-command tasks
	if len(opts.Args) > 0 && len(task.Steps) > 0 {
		return 1, stepsTakeNoArgsError()
	}

	// If task has dependencies and we're not skipping them, use dependency executor
	if config.HasDependencies(task) && !opts.SkipDeps {
		return runTaskWithDeps(wf, task, opts)
	}

	// Get remote directory for task execution
	remoteDir := ""
	if !wf.Conn.IsLocal {
		remoteDir = config.ExpandRemote(wf.Conn.Host.Dir)
	}

	// Rewrite local absolute paths in args to project-relative form; task
	// execution cds into the remote project dir, so relative paths resolve
	// there. Remaining local-only paths get a warning.
	taskArgs := opts.Args
	if !wf.Conn.InPlace() && len(taskArgs) > 0 && config.ResolveRewritePaths(wf.Resolved) {
		rewritten, n := RewriteArgsToRelative(taskArgs, wf.WorkDir)
		if n > 0 {
			taskArgs = rewritten
			reportPathRewrites(wf, n, wf.WorkDir, ".")
		}
		if err := checkForeignPaths(wf, strings.Join(taskArgs, " "), remoteDir); err != nil {
			return 1, err
		}
	}

	// The command that actually runs, args applied. The exec event, the
	// outcome parser, and the failure hint all describe this, not the
	// template in the config. Empty for multi-step tasks.
	command, err := effectiveTaskCommand(task, taskArgs)
	if err != nil {
		return 1, err
	}

	// Phase 4: Execute task
	wf.Reporter.Divider()

	if PrettyMode() {
		renderTaskHeader(wf.PhaseDisplay, opts.TaskName, task, command)
		fmt.Println()
	} else {
		wf.Reporter.CommandPrompt(command)
	}

	// Set up output streaming - in structured mode, pass raw output
	streamHandler := output.NewStreamHandler(os.Stdout, os.Stderr)
	if PrettyMode() {
		streamHandler.SetFormatter(output.NewGenericFormatter())
	}

	// Tee raw output into a per-run log file (best-effort).
	logPath, ttyOutput, closeLog := runOutput(wf, opts.TTY, opts.TaskName, opts.Tail, streamHandler)
	defer closeLog()

	execStart := time.Now()

	// Get merged setup commands (host + project defaults)
	setupCommands := config.GetMergedSetupCommands(wf.Resolved.Project, hostCfg)

	// Create exec options with setup commands and step handler for multi-step tasks
	execOpts := &exec.TaskExecOptions{
		SetupCommands: setupCommands,
		Slot:          wf.slot(),
		StepHandler:   stepHandlerFor(task, wf.PhaseDisplay, opts.Quiet),
		TTY:           opts.TTY,
	}

	// Execute the task. Under --tty a PTY merges stdout and stderr into
	// ttyOutput, so the stream handler's writers go unused.
	stdout, stderr := streamHandler.Stdout(), streamHandler.Stderr()
	if opts.TTY {
		stdout = ttyOutput
	}
	execCtx, stopTimer := withTaskTimeout(wf.Context(), task)
	defer stopTimer()
	stopLoad := wf.sampleLoad(execCtx)
	result, err := exec.ExecuteTask(execCtx, wf.Conn, task, taskArgs, mergedEnv, remoteDir, stdout, stderr, execOpts)
	execDuration := time.Since(execStart)
	stopLoad()
	streamHandler.Flush()

	// Before any return below: a cancelled run drops err, and a failed one
	// reports only its first structured error, so the stty advice would be
	// lost either way.
	warnTerminalRestore(err, wf.Context().Err() != nil)

	// If cancelled by signal, return standard Ctrl+C exit code
	if wf.Context().Err() != nil {
		return 130, nil
	}

	if err := wf.reportUnfinishedTask(opts.TaskName, task, result, err); err != nil {
		return 1, err
	}
	wf.durations.Setup = result.SetupDuration
	wf.durations.Exec = execDuration - result.SetupDuration

	// Pull files if task has pull config, and release the lock early
	if wf.pullThenRelease(task.SinglePull(), "", result.ExitCode) {
		return 130, nil
	}

	// Post-failure hint: detect local-machine assumptions (paths that only
	// exist here, git commands against the synced snapshot). Not for --tty,
	// which has no separate stderr for the hints to read.
	failureHint := ""
	if result.ExitCode != 0 && !opts.TTY {
		failureHint = taskFailureHint(wf, command, streamHandler.GetStderrCapture(), remoteDir, setupCommands)
	}

	// Record test summary/failures from the run log and note broken pipes.
	outcome := attachRunOutcome(wf, command, logPath, result.ExitCode)
	if result.ExitCode != 0 {
		if rerun := rerunCommand(opts.TaskName, task, command, wf.WorkDir, outcome.Failures); rerun != "" {
			wf.AddResultDetail("rerun", rerun)
		}
	}
	if streamHandler.BrokenPipe() {
		wf.AddResultDetail("broken_pipe", true)
	}

	if PrettyMode() {
		renderOutcomeFailures(outcome, result.ExitCode)
		wf.PhaseDisplay.ThinDivider()
		renderTaskSummary(wf.PhaseDisplay, result, opts.TaskName, time.Since(wf.StartTime), execDuration, wf.Conn.Name)
		repeatFallbackWarning(wf.ResultDetails)
		warnNoTests(wf.ResultDetails)
		warnHiddenFailure(wf.ResultDetails)
		if failureHint != "" {
			fmt.Printf("\n%s\n", lipgloss.NewStyle().Foreground(ui.ColorMuted).Render(failureHint))
		}
	} else {
		wf.commandComplete(result.ExitCode, execDuration)
	}

	printLogTail(logPath, opts.Tail)

	return result.ExitCode, nil
}

// taskTimeout is the task's timeout, or 0, no limit, when there isn't one or
// it doesn't parse, which it warns about.
func taskTimeout(task *config.TaskConfig) time.Duration {
	d, err := task.TimeoutDuration()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: %v\n", err)
	}
	return d
}

// withTaskTimeout bounds ctx by the task's timeout, counted from now.
func withTaskTimeout(ctx context.Context, task *config.TaskConfig) (context.Context, context.CancelFunc) {
	d := taskTimeout(task)
	if d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

// reportUnfinishedTask puts the reason in the result when a task's command
// didn't run to its end: a timeout, a lost connection or a failed setup. It
// returns the error of a task that has no result to report.
func (w *WorkflowContext) reportUnfinishedTask(taskName string, task *config.TaskConfig, result *exec.TaskResult, err error) error {
	switch {
	case stderrors.Is(err, context.DeadlineExceeded):
		result.ExitCode = config.TimeoutExitCode
		w.reportTaskTimeout(taskName, task.Timeout)
	case err != nil:
		return w.lostConnectionAsResult(err)
	case result.SetupFailed:
		w.reportSetupFailure(taskName, task.Setup, result.ExitCode)
	}
	return nil
}

// reportTaskTimeout records under details.error that the task's timeout
// stopped it, and prints it in pretty mode. The run still ends in a result,
// with its log file and partial output.
func (w *WorkflowContext) reportTaskTimeout(taskName, timeout string) {
	w.reportTaskError(errors.New(errors.ErrExec,
		fmt.Sprintf("Task '%s' was stopped after its %s timeout", taskName, timeout),
		"Check the log for where it hung, or raise the task's timeout in .rr.yaml."))
}

// reportSetupFailure records that the task's setup failed, so its command
// never ran. The run ends in a result with setup's exit code.
func (w *WorkflowContext) reportSetupFailure(taskName, setup string, exitCode int) {
	w.reportTaskError(errors.New(errors.ErrExec,
		fmt.Sprintf("The setup of task '%s' failed with exit code %d, so its command didn't run: %s", taskName, exitCode, setup),
		"See its output above, or change the task's setup in .rr.yaml."))
}

func (w *WorkflowContext) reportTaskError(err error) {
	w.AddResultDetail("error", ErrorToJSON(err))
	if PrettyMode() {
		fmt.Fprintf(os.Stderr, "\n%s\n", err.Error())
	}
}

// taskFailureHint picks the hint for a failed task from its stderr, records
// it in the result details, and returns it ("" when none applies).
func taskFailureHint(wf *WorkflowContext, command, stderr, remoteDir string, setupCommands []string) string {
	hint := ""
	if !wf.Conn.InPlace() {
		hint = buildFailureHint(command, stderr, wf.WorkDir, remoteDir, wf.Conn.Name)
	}
	if hint == "" {
		hint = buildSetupFileHint(stderr, setupCommands, wf.Conn.Name)
	}
	if hint != "" {
		wf.AddResultDetail("hint", hint)
	}
	return hint
}

// effectiveTaskCommand returns a single-command task's run command with
// args applied, exactly as exec.ExecuteTask will run it. Returns "" for
// multi-step tasks.
func effectiveTaskCommand(task *config.TaskConfig, args []string) (string, error) {
	if task.Run == "" {
		return "", nil
	}
	return exec.ApplyTaskArgs(task.SingleRun(), args)
}

// runTaskWithDeps executes a task and its dependencies using the dependency executor.
func runTaskWithDeps(wf *WorkflowContext, task *config.TaskConfig, opts TaskOptions) (int, error) {
	// Create resolver and build execution plan
	// Note: SkipDeps is not passed here because this function is only called when !opts.SkipDeps
	resolver := deps.NewResolver(wf.Resolved.Project.Tasks)
	plan, err := resolver.Resolve(opts.TaskName, deps.ResolveOptions{
		From: opts.From,
	})
	if err != nil {
		return 1, err
	}

	// If plan is empty (e.g., task is just an orchestrator with no command)
	if plan.TaskCount() == 0 {
		fmt.Println("Nothing to run (task has no command)")
		return 0, nil
	}

	// Get host config for setup commands
	var hostCfg *config.Host
	if !wf.Conn.IsLocal {
		if h, ok := wf.Resolved.Global.Hosts[wf.Conn.Name]; ok {
			hostCfg = &h
		}
	}

	// Get remote directory
	remoteDir := ""
	if !wf.Conn.IsLocal {
		remoteDir = config.ExpandRemote(wf.Conn.Host.Dir)
	}

	// Get merged setup commands
	setupCommands := config.GetMergedSetupCommands(wf.Resolved.Project, hostCfg)

	// Phase 4: Execute with dependencies
	wf.Reporter.Divider()

	// Show execution plan (pretty mode only)
	if PrettyMode() {
		renderExecutionPlan(plan, task, opts.Quiet)
	}

	// Set up output streaming - in structured mode, pass raw output
	streamHandler := output.NewStreamHandler(os.Stdout, os.Stderr)
	if PrettyMode() {
		streamHandler.SetFormatter(output.NewGenericFormatter())
	}

	execStart := time.Now()

	// Create execution context from workflow (inherits signal cancellation)
	ctx, stopTimer := withTaskTimeout(wf.Context(), task)
	defer stopTimer()

	// Create and run executor
	executor := deps.NewExecutor(wf.Resolved, wf.Conn, deps.ExecutorOptions{
		FailFast:      task.FailFast,
		Quiet:         opts.Quiet,
		Stdout:        streamHandler.Stdout(),
		Stderr:        streamHandler.Stderr(),
		SetupCommands: setupCommands,
		Slot:          wf.slot(),
		WorkDir:       remoteDir,
		// The stage display is human output; structured stdout carries only
		// the tasks' own output.
		StageHandler: &depStageHandler{quiet: opts.Quiet || !PrettyMode()},
	})

	stopLoad := wf.sampleLoad(ctx)
	result, err := executor.Execute(ctx, plan)
	execDuration := time.Since(execStart)
	stopLoad()
	for _, stage := range result.StageResults {
		for _, command := range stage.TaskResults {
			wf.durations.Setup += command.SetupDuration
			wf.durations.Exec += command.Duration - command.SetupDuration
		}
	}
	streamHandler.Flush()

	if wf.Context().Err() != nil {
		return 130, nil
	}

	exitCode := result.ExitCode()
	if stderrors.Is(err, context.DeadlineExceeded) {
		exitCode = config.TimeoutExitCode
		name, timeout := opts.TaskName, task.Timeout
		if dep := result.TimedOutTask(); dep != "" { // its own timeout, not the whole run's
			name, timeout = dep, wf.Resolved.Project.Tasks[dep].Timeout
		}
		wf.reportTaskTimeout(name, timeout)
	} else if err != nil {
		if err := wf.lostConnectionAsResult(err); err != nil {
			return 1, err
		}
	}

	// Pull files if task has pull config, and release the lock early
	if wf.pullThenRelease(task.SinglePull(), "", exitCode) {
		return 130, nil
	}

	if PrettyMode() {
		wf.PhaseDisplay.ThinDivider()
		renderDependencySummary(result, exitCode, opts.TaskName, time.Since(wf.StartTime), execDuration, wf.Conn.Name)
		repeatFallbackWarning(wf.ResultDetails)
		// No warnNoTests here: deps.TaskExecutionResult carries only a name,
		// exit code, and duration - no command or output for a formatter to
		// read - so nothing ever sets no_tests on this path. Calling it would
		// be dead code that reads as coverage. Surfacing zero-test subtasks in
		// dependency chains needs output capture plumbed through the executor.
	} else {
		wf.commandComplete(exitCode, execDuration)
	}

	return exitCode, nil
}

// renderExecutionPlan displays the execution plan.
func renderExecutionPlan(plan *deps.ExecutionPlan, task *config.TaskConfig, quiet bool) {
	if quiet {
		return
	}

	mutedStyle := lipgloss.NewStyle().Foreground(ui.ColorMuted)
	boldStyle := lipgloss.NewStyle().Bold(true)

	fmt.Printf("Task: %s", boldStyle.Render(plan.TargetTask))
	if task.Description != "" {
		fmt.Printf(" %s", mutedStyle.Render("- "+task.Description))
	}
	fmt.Println()

	// Show the execution plan
	fmt.Printf("Execution plan: %s\n\n", mutedStyle.Render(plan.String()))
}

// renderDependencySummary displays the result of dependency execution.
func renderDependencySummary(result *deps.ExecutionResult, exitCode int, taskName string, totalTime, execTime time.Duration, host string) {
	var symbol string
	var symbolColor lipgloss.Color

	if exitCode == 0 {
		symbol = ui.SymbolSuccess
		symbolColor = ui.ColorSuccess
	} else {
		symbol = ui.SymbolFail
		symbolColor = ui.ColorError
	}

	symbolStyle := lipgloss.NewStyle().Foreground(symbolColor)
	mutedStyle := lipgloss.NewStyle().Foreground(ui.ColorMuted)

	// Count passed/failed tasks
	passed := 0
	failed := 0
	for _, sr := range result.StageResults {
		for _, tr := range sr.TaskResults {
			if tr.ExitCode == 0 {
				passed++
			} else {
				failed++
			}
		}
	}

	if exitCode == 0 {
		fmt.Printf("%s Task '%s' completed on %s %s\n",
			symbolStyle.Render(symbol),
			taskName,
			host,
			mutedStyle.Render(fmt.Sprintf("(%d tasks, %.1fs total, %.1fs exec)",
				passed, totalTime.Seconds(), execTime.Seconds())),
		)
	} else {
		failInfo := ""
		if result.FailFast {
			failInfo = " (stopped on first failure)"
		}
		fmt.Printf("%s Task '%s' failed on %s%s %s\n",
			symbolStyle.Render(symbol),
			taskName,
			host,
			failInfo,
			mutedStyle.Render(fmt.Sprintf("(%d passed, %d failed, %.1fs)",
				passed, failed, totalTime.Seconds())),
		)
	}
}

// depStageHandler implements deps.StageHandler for CLI output.
type depStageHandler struct {
	quiet bool
}

func (h *depStageHandler) OnStageStart(stageNum, totalStages int, stage deps.Stage) {
	if h.quiet {
		return
	}

	boldStyle := lipgloss.NewStyle().Bold(true)
	mutedStyle := lipgloss.NewStyle().Foreground(ui.ColorMuted)

	stageType := ""
	if stage.Parallel && len(stage.Tasks) > 1 {
		stageType = " (parallel)"
	}

	header := fmt.Sprintf("Stage %d/%d: %s%s", stageNum, totalStages, strings.Join(stage.Tasks, ", "), stageType)
	headerLine := fmt.Sprintf("━━━ %s ━━━", header)
	fmt.Printf("\n%s\n", boldStyle.Render(headerLine))

	// Show the tasks being run
	for _, task := range stage.Tasks {
		fmt.Printf("%s %s\n", mutedStyle.Render("$"), task)
	}
	fmt.Println()
}

func (h *depStageHandler) OnStageComplete(stageNum, totalStages int, stage deps.Stage, result *deps.StageResult, duration time.Duration) {
	if h.quiet {
		return
	}

	var symbol string
	var symbolColor lipgloss.Color

	if result.Success() {
		symbol = ui.SymbolSuccess
		symbolColor = ui.ColorSuccess
	} else {
		symbol = ui.SymbolFail
		symbolColor = ui.ColorError
	}

	symbolStyle := lipgloss.NewStyle().Foreground(symbolColor)
	mutedStyle := lipgloss.NewStyle().Foreground(ui.ColorMuted)

	fmt.Printf("%s Stage %d/%d complete %s\n",
		symbolStyle.Render(symbol),
		stageNum,
		totalStages,
		mutedStyle.Render(fmt.Sprintf("(%.1fs)", duration.Seconds())),
	)
}

func (h *depStageHandler) OnTaskStart(taskName string, parallel bool) {
	// Output handled by OnStageStart
}

func (h *depStageHandler) OnTaskComplete(taskName string, exitCode int, duration time.Duration) {
	// Output handled by OnStageComplete
}

// renderTaskHeader displays the task being executed. command is the task's
// run command with args applied (see effectiveTaskCommand).
func renderTaskHeader(pd *ui.PhaseDisplay, taskName string, task *config.TaskConfig, command string) {
	mutedStyle := lipgloss.NewStyle().Foreground(ui.ColorMuted)
	boldStyle := lipgloss.NewStyle().Bold(true)

	taskInfo := boldStyle.Render(taskName)
	if task.Description != "" {
		taskInfo += " " + mutedStyle.Render("- "+task.Description)
	}

	if task.Run != "" {
		fmt.Printf("Task: %s\n", taskInfo)
		pd.CommandPrompt(command)
	} else if len(task.Steps) > 0 {
		fmt.Printf("Task: %s %s\n", taskInfo, mutedStyle.Render(fmt.Sprintf("(%d steps)", len(task.Steps))))
	}
}

// renderTaskSummary displays the task execution result.
func renderTaskSummary(_ *ui.PhaseDisplay, result *exec.TaskResult, taskName string, totalTime, execTime time.Duration, host string) {
	var symbol string
	var symbolColor lipgloss.Color

	if result.ExitCode == 0 {
		symbol = ui.SymbolSuccess
		symbolColor = ui.ColorSuccess
	} else {
		symbol = ui.SymbolFail
		symbolColor = ui.ColorError
	}

	symbolStyle := lipgloss.NewStyle().Foreground(symbolColor)
	mutedStyle := lipgloss.NewStyle().Foreground(ui.ColorMuted)

	if result.ExitCode == 0 {
		fmt.Printf("%s Task '%s' completed on %s %s\n",
			symbolStyle.Render(symbol),
			taskName,
			host,
			mutedStyle.Render(fmt.Sprintf("(%.1fs total, %.1fs exec)",
				totalTime.Seconds(), execTime.Seconds())),
		)
	} else {
		// Show which step failed if it's a multi-step task
		failInfo := ""
		if result.FailedStep >= 0 && len(result.StepResults) > 0 {
			failedStepResult := result.StepResults[result.FailedStep]
			failInfo = fmt.Sprintf(" at step '%s'", failedStepResult.Name)
		}
		fmt.Printf("%s Task '%s' failed%s on %s with exit code %d %s\n",
			symbolStyle.Render(symbol),
			taskName,
			failInfo,
			host,
			result.ExitCode,
			mutedStyle.Render(fmt.Sprintf("(%.1fs)", totalTime.Seconds())),
		)
	}
}

// ListTasks displays all available tasks from the configuration.
func ListTasks() error {
	// Find and load config, honoring an explicit --config flag: a bad
	// explicit path must error rather than silently falling back to a
	// discovered .rr.yaml.
	cfgPath, err := config.Find(Config())
	if err != nil {
		return tasksError(err)
	}
	if cfgPath == "" {
		return tasksError(errors.New(errors.ErrConfigNotFound,
			"No .rr.yaml found in this directory or parent directories",
			"Run 'rr init' to create one, or check you're in the right directory."))
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		return tasksError(err)
	}

	// Validate the project config only (not hosts), so a fresh clone with no
	// hosts configured can still list its tasks.
	if err := config.Validate(cfg); err != nil {
		return tasksError(err)
	}

	// JSON/machine mode output
	if tasksJSON || MachineMode() {
		return outputTasksJSON(cfg)
	}

	// Human-readable output
	return outputTasksText(cfg)
}

// tasksError reports an `rr tasks` failure. In JSON or structured mode the
// error envelope goes to stderr (stdout carries only the task list); in
// pretty mode the error is returned for the normal error printer.
func tasksError(err error) error {
	if tasksJSON || MachineMode() {
		return WriteJSONFromError(os.Stderr, err)
	}
	return err
}

// outputTasksJSON outputs tasks in JSON format with envelope.
func outputTasksJSON(cfg *config.Config) error {
	output := TasksOutput{
		Tasks: make([]TaskInfo, 0, len(cfg.Tasks)),
	}

	// Sort task names for consistent output
	var names []string
	for name := range cfg.Tasks {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		task := cfg.Tasks[name]
		info := TaskInfo{
			Name:        name,
			Description: task.Description,
			Hosts:       task.Hosts,
			Shards:      task.Shards,

			ShardWithArgs: task.ShardWithArgs,
			Exclusive:     takesWholeHost(cfg.Tasks, name),
		}

		if sharesWithArgs(cfg.Tasks, name) {
			info.ExclusiveWithArgs = new(bool)
		}

		if config.IsParallelTask(&task) {
			info.Type = "parallel"
			info.Subtasks = task.Parallel
		} else if len(task.Steps) > 0 {
			info.Type = "multi-step"
			steps := make([]string, len(task.Steps))
			for i, step := range task.Steps {
				steps[i] = step.Run
			}
			info.Steps = steps
		} else {
			info.Type = "single"
			info.Command = task.Run
		}

		output.Tasks = append(output.Tasks, info)
	}

	// Use envelope wrapper in structured mode, plain JSON for --json
	if MachineMode() {
		return WriteJSONSuccess(os.Stdout, output)
	}

	// Legacy --json behavior (no envelope)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(output)
}

// outputTasksText outputs tasks in human-readable format.
func outputTasksText(cfg *config.Config) error {
	if len(cfg.Tasks) == 0 {
		fmt.Println("No tasks defined.")
		fmt.Println()
		fmt.Println("Add tasks to your .rr.yaml:")
		fmt.Println("  tasks:")
		fmt.Println("    test:")
		fmt.Println("      run: pytest")
		fmt.Println("      description: Run the test suite")
		return nil
	}

	// Sort task names for consistent output
	var names []string
	for name := range cfg.Tasks {
		names = append(names, name)
	}
	sort.Strings(names)

	mutedStyle := lipgloss.NewStyle().Foreground(ui.ColorMuted)
	boldStyle := lipgloss.NewStyle().Bold(true)

	fmt.Printf("Available tasks (%d):\n\n", len(names))

	for _, name := range names {
		task := cfg.Tasks[name]

		// Task name (bold)
		fmt.Printf("  %s", boldStyle.Render(name))

		// Description if present
		if task.Description != "" {
			fmt.Printf("  %s", mutedStyle.Render(task.Description))
		}
		fmt.Println()

		// Command, steps, or parallel
		if config.IsParallelTask(&task) {
			fmt.Printf("    %s\n", mutedStyle.Render(fmt.Sprintf("parallel: %d tasks", len(task.Parallel))))
		} else if task.Run != "" {
			fmt.Printf("    %s\n", mutedStyle.Render(task.Run))
		} else if len(task.Steps) > 0 {
			fmt.Printf("    %s\n", mutedStyle.Render(fmt.Sprintf("(%d steps)", len(task.Steps))))
		}

		if config.IsShardedTask(&task) {
			shards := fmt.Sprintf("shards: %d over the hosts, or one run with args", task.Shards)
			if task.ShardWithArgs {
				shards = fmt.Sprintf("shards: %d over the hosts, also with args", task.Shards)
			}
			fmt.Printf("    %s\n", mutedStyle.Render(shards))
		}

		if takesWholeHost(cfg.Tasks, name) {
			exclusive := "exclusive: takes the whole host"
			if sharesWithArgs(cfg.Tasks, name) {
				exclusive += ", or shares it with args"
				if config.IsParallelTask(&task) {
					exclusive = "exclusive: takes the whole host; with args, some or all subtasks share it"
				}
			}
			fmt.Printf("    %s\n", mutedStyle.Render(exclusive))
		}

		// Host restrictions if any
		if len(task.Hosts) > 0 {
			fmt.Printf("    %s\n", mutedStyle.Render("hosts: "+util.JoinOrNone(task.Hosts)))
		}
	}

	fmt.Println()
	fmt.Println("Run a task:")
	fmt.Printf("  rr %s\n", names[0])

	return nil
}

// taskCommandAnnotation marks cobra commands generated from .rr.yaml tasks,
// so built-in commands can be told apart from them.
const taskCommandAnnotation = "rr.task"

// RegisterTaskCommands dynamically registers task commands from config.
// This should be called after config is loaded.
func RegisterTaskCommands(cfg *config.Config) {
	if cfg == nil || cfg.Tasks == nil {
		return
	}

	for name := range cfg.Tasks {
		// Skip reserved names (validation should have caught these already)
		if config.IsReservedTaskName(name) {
			continue
		}

		// Create a command for this task
		task := cfg.Tasks[name]
		taskCmd := createTaskCommand(name, task)
		taskCmd.Long += exclusiveHelp(cfg.Tasks, name)
		taskCmd.Annotations = map[string]string{taskCommandAnnotation: name}
		rootCmd.AddCommand(taskCmd)
	}
}

// createTaskCommand creates a cobra command for a task.
// taskFlagErrorFunc turns cobra's unknown-flag errors on generated task
// commands into a hint about the '--' separator: flag-looking task args
// (pytest's -k, -x, ...) hit rr's own flag parser first and die with
// "unknown shorthand flag" unless they come after '--'.
func taskFlagErrorFunc(name string) func(*cobra.Command, error) error {
	return func(_ *cobra.Command, err error) error {
		if err == nil || !strings.Contains(err.Error(), "unknown") {
			return err
		}
		if flag := unknownFanOutFlag(err); flag != "" {
			return errors.WrapWithCode(err, errors.ErrConfig,
				fmt.Sprintf("'%s' isn't split into shards, so it has no --%s", name, flag),
				fmt.Sprintf("Set 'shards: N' (2 or more) on a task with a 'run' in .rr.yaml to split it over your hosts. "+
					"If --%s is for the task's own command, put it after '--': rr %s -- --%s", flag, name, flag))
		}
		return errors.WrapWithCode(err, errors.ErrConfig,
			"rr parses flags before the task sees them",
			fmt.Sprintf("Put task flags after '--' so they pass through: rr %s -- <args>", name))
	}
}

// unknownFanOutFlag returns the flag of sharded tasks that err says the task
// doesn't have, or "" when err is about another flag.
func unknownFanOutFlag(err error) string {
	flag, _ := strings.CutPrefix(err.Error(), "unknown flag: --")
	if flag == "shards" || flag == "dry-run" || slices.Contains(fanOutOnlyFlags, flag) {
		return flag
	}
	return ""
}

func createTaskCommand(name string, task config.TaskConfig) *cobra.Command {
	// Check if this is a parallel task
	if config.IsParallelTask(&task) {
		return createParallelTaskCommand(name, task)
	}

	var hostFlag string
	var tagFlag string
	var excluded []string
	var probeTimeoutFlag string
	var localFlag bool
	var skipDepsFlag bool
	var fromFlag string
	var repeatFlag int
	var tailFlag int
	var ttyFlag bool
	var exclusiveFlag *bool
	var fanOut fanOutFlags

	cmd := &cobra.Command{
		Use:   name + " [args...]",
		Short: task.Description,
		Long:  buildTaskLongDescription(name, task),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ttyFlag {
				req := currentTTYRequest()
				req.repeat = repeatFlag
				req.hasDeps = config.HasDependencies(&task)
				req.skipDeps = skipDepsFlag
				if err := checkTTYRequest(req); err != nil {
					return err
				}
			}
			exclusive := exclusiveFor(exclusiveFlag, &task, args, fanOut.shards, skipDepsFlag)
			if config.IsShardedTask(&task) {
				run := shardedRun{
					name: name, task: &task, args: args, host: hostFlag, tag: tagFlag, exclude: excluded,
					probeTimeout: probeTimeoutFlag, local: localFlag, repeat: repeatFlag, exclusive: exclusive, flags: fanOut,
				}
				shards, err := run.fanOutShards(cmd.Flags().Changed)
				if err != nil {
					return err
				}
				if shards > 0 {
					return exitCodeError(run.fanOut(shards))
				}
				if fanOut.dryRun {
					return run.printWholeRun()
				}
			}
			return runTaskCommand(name, args, hostFlag, tagFlag, excluded, probeTimeoutFlag, localFlag, skipDepsFlag, fromFlag, repeatFlag, tailFlag, ttyFlag, exclusive)
		},
	}

	// Set description if empty
	if cmd.Short == "" {
		cmd.Short = fmt.Sprintf("Run the '%s' task", name)
	}

	// Add common flags
	cmd.Flags().StringVar(&hostFlag, "host", "", "target host name")
	cmd.Flags().StringVar(&tagFlag, "tag", "", "select host by tag")
	addExcludeHostFlag(cmd, &excluded)
	cmd.Flags().StringVar(&probeTimeoutFlag, "probe-timeout", "", "SSH probe timeout (e.g., 5s, 2m)")
	cmd.Flags().BoolVar(&localFlag, "local", false, "force local execution (skip remote hosts)")
	cmd.Flags().IntVar(&repeatFlag, "repeat", 0, "run task N times in parallel across available hosts (for flake detection)")
	cmd.Flags().IntVar(&tailFlag, "tail", 0, "print the last N lines of the run log after completion")
	// Long form only: task args pass through to the user's tool, and a -t
	// shorthand would take jest's -t.
	cmd.Flags().BoolVar(&ttyFlag, "tty", false, ttyFlagUsage)
	addExclusiveFlag(cmd, &exclusiveFlag)

	// Add dependency flags if task has dependencies
	if config.HasDependencies(&task) {
		cmd.Flags().BoolVar(&skipDepsFlag, "skip-deps", false, "skip dependencies, run only this task")
		cmd.Flags().StringVar(&fromFlag, "from", "", "start from this task in the dependency chain")
	}

	if config.IsShardedTask(&task) {
		fanOut.register(cmd, task.Shards)
	}

	cmd.SetFlagErrorFunc(taskFlagErrorFunc(name))

	return cmd
}

// createParallelTaskCommand creates a cobra command for a parallel task with special flags.
func createParallelTaskCommand(name string, task config.TaskConfig) *cobra.Command {
	var hostFlag string
	var tagFlag string
	var excluded []string
	var localFlag bool
	var streamFlag bool
	var verboseFlag bool
	var quietFlag bool
	var failFastFlag bool
	var maxParallelFlag int
	var noLogsFlag bool
	var dryRunFlag bool
	var exclusiveFlag *bool

	useStr := name
	if task.ForwardArgs {
		useStr = name + " [args...]"
	}

	cmd := &cobra.Command{
		Use:   useStr,
		Short: task.Description,
		Long:  buildParallelTaskLongDescription(name, task),
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && !task.ForwardArgs {
				return errors.New(errors.ErrConfig,
					fmt.Sprintf("parallel task '%s' doesn't accept extra arguments (got: %s)", name, strings.Join(args, " ")),
					fmt.Sprintf("Set 'forward_args: true' on the task and add {args} placeholders to subtask commands where the arguments belong. "+
						"Note: forwarded test filters may leave some subtasks with zero matching tests (pytest exits 4/5). "+
						"For a one-off, use 'rr run \"<command> %s\"'.", strings.Join(args, " ")))
			}
			return runParallelTaskCommand(name, ParallelTaskOptions{
				TaskName:    name,
				Host:        hostFlag,
				Tag:         tagFlag,
				Exclude:     excluded,
				Stream:      streamFlag,
				Verbose:     verboseFlag,
				Quiet:       quietFlag,
				FailFast:    failFastFlag,
				MaxParallel: maxParallelFlag,
				NoLogs:      noLogsFlag,
				DryRun:      dryRunFlag,
				Local:       localFlag,
				Args:        args,
				Exclusive:   exclusiveFlag,
			})
		},
	}

	// Set description if empty
	if cmd.Short == "" {
		cmd.Short = fmt.Sprintf("Run '%s' parallel tasks", name)
	}

	// Add common flags
	cmd.Flags().StringVar(&hostFlag, "host", "", "target host name")
	cmd.Flags().StringVar(&tagFlag, "tag", "", "filter hosts by tag")
	addExcludeHostFlag(cmd, &excluded)
	cmd.Flags().BoolVar(&localFlag, "local", false, "force local execution (skip remote hosts)")
	addExclusiveFlag(cmd, &exclusiveFlag)

	// Add parallel-specific flags
	cmd.Flags().BoolVar(&streamFlag, "stream", false, "show real-time interleaved output")
	cmd.Flags().BoolVar(&verboseFlag, "verbose", false, "show full output per task on completion")
	cmd.Flags().BoolVar(&quietFlag, "quiet", false, "show summary only")
	cmd.Flags().BoolVar(&failFastFlag, "fail-fast", false, "stop on first task failure")
	cmd.Flags().IntVar(&maxParallelFlag, "max-parallel", 0, "limit concurrent task execution (0 = unlimited)")
	cmd.Flags().BoolVar(&noLogsFlag, "no-logs", false, "don't save output to log files")
	cmd.Flags().BoolVar(&dryRunFlag, "dry-run", false, "show execution plan without running")

	flagErr := parallelNoArgsFlagErrorFunc(name)
	if task.ForwardArgs {
		flagErr = taskFlagErrorFunc(name)
	}
	cmd.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		if err != nil {
			if ttyErr := parallelTaskTTYError(name, err); ttyErr != nil {
				return ttyErr
			}
			if unknownFanOutFlag(err) == "shards" {
				return errors.WrapWithCode(err, errors.ErrConfig,
					fmt.Sprintf("'%s' is a parallel task, so it has no --shards", name),
					"Set 'shards: N' in .rr.yaml on each subtask to split over your hosts. Its shards then run next to the other subtasks.")
			}
		}
		return flagErr(c, err)
	})

	return cmd
}

// parallelNoArgsFlagErrorFunc is taskFlagErrorFunc for a parallel task
// without forward_args: the '--' alone wouldn't help, since the task rejects
// extra args, so the hint says to turn forward_args on first.
func parallelNoArgsFlagErrorFunc(name string) func(*cobra.Command, error) error {
	return func(_ *cobra.Command, err error) error {
		if err == nil || !strings.Contains(err.Error(), "unknown") {
			return err
		}
		return errors.WrapWithCode(err, errors.ErrConfig,
			fmt.Sprintf("parallel task '%s' doesn't accept extra arguments", name),
			fmt.Sprintf("Set 'forward_args: true' on the task and add {args} placeholders to subtask commands, then put task flags after '--': rr %s -- <args>", name))
	}
}

// runParallelTaskCommand is the implementation for parallel task commands.
func runParallelTaskCommand(_ string, opts ParallelTaskOptions) error {
	return exitCodeError(RunParallelTask(opts))
}

// exitCodeError turns a run's exit code and error into a command's error.
func exitCodeError(exitCode int, err error) error {
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return errors.NewExitError(exitCode)
	}
	return nil
}

// buildTaskLongDescription creates a detailed description for a task command.
func buildTaskLongDescription(name string, task config.TaskConfig) string {
	desc := fmt.Sprintf("Run the '%s' task defined in .rr.yaml.\n\n", name)

	if task.Description != "" {
		desc += task.Description + "\n\n"
	}

	// Show dependencies if present
	if config.HasDependencies(&task) {
		desc += "Dependencies:\n"
		for i, dep := range task.Depends {
			if dep.IsParallel() {
				desc += fmt.Sprintf("  %d. [%s] (parallel)\n", i+1, strings.Join(dep.Parallel, ", "))
			} else {
				desc += fmt.Sprintf("  %d. %s\n", i+1, dep.Task)
			}
		}
		desc += "\n"
	}

	if config.IsShardedTask(&task) {
		desc += shardedHelp(name, &task)
	} else if task.Run != "" {
		if task.Setup != "" {
			desc += fmt.Sprintf("Setup: %s\n", task.Setup)
		}
		desc += fmt.Sprintf("Command: %s\n", task.Run)
		desc += taskArgsHelp(name, &task)
	} else if len(task.Steps) > 0 {
		desc += "Steps:\n"
		for i, step := range task.Steps {
			stepName := step.Name
			if stepName == "" {
				stepName = fmt.Sprintf("step %d", i+1)
			}
			desc += fmt.Sprintf("  %d. %s: %s\n", i+1, stepName, step.Run)
		}
		desc += "\nNote: Extra arguments are not supported for multi-step tasks.\n"
	} else if config.HasDependencies(&task) {
		desc += "This task orchestrates its dependencies without running its own command.\n"
	}

	if len(task.Hosts) > 0 {
		desc += fmt.Sprintf("\nRestricted to hosts: %s\n", util.JoinOrNone(task.Hosts))
	}

	// Show dependency flags if present
	if config.HasDependencies(&task) {
		desc += "\nDependency flags:\n"
		desc += "  --skip-deps    Skip dependencies, run only this task\n"
		desc += "  --from <task>  Start from a specific task in the chain\n"
	}

	return desc
}

// taskArgsHelp says what a task with a command does with extra arguments.
func taskArgsHelp(name string, task *config.TaskConfig) string {
	withArgs, err := exec.ApplyTaskArgs(task.Run, []string{"-v"})
	if err != nil {
		return "\nNote: The command has pipes, && or redirections, so it only takes extra arguments with an {args} placeholder.\n"
	}
	withArgs = strings.Replace(withArgs, "'-v'", "-v", 1) // the same to the shell
	if config.HasDependencies(task) {
		return fmt.Sprintf("\nExtra arguments go to the command with --skip-deps. A run with the dependencies ignores them.\nExample: rr %s --skip-deps -- -v  =>  %s\n", name, withArgs)
	}
	return fmt.Sprintf("\nExtra arguments go to the command.\nExample: rr %s -- -v  =>  %s\n", name, withArgs)
}

// buildParallelTaskLongDescription creates a detailed description for a parallel task command.
func buildParallelTaskLongDescription(name string, task config.TaskConfig) string {
	desc := fmt.Sprintf("Run the '%s' parallel task defined in .rr.yaml.\n\n", name)

	if task.Description != "" {
		desc += task.Description + "\n\n"
	}

	desc += fmt.Sprintf("Runs %d tasks concurrently:\n", len(task.Parallel))
	for i, subtask := range task.Parallel {
		desc += fmt.Sprintf("  %d. %s\n", i+1, subtask)
	}

	if task.FailFast {
		desc += "\nStops on first failure (fail_fast: true)\n"
	}
	if task.MaxParallel > 0 {
		desc += fmt.Sprintf("\nMax concurrent tasks: %d\n", task.MaxParallel)
	}

	desc += "\nParallel-specific flags:\n"
	desc += "  --stream       Show real-time interleaved output\n"
	desc += "  --verbose      Show full output per task on completion\n"
	desc += "  --quiet        Show summary only\n"
	desc += "  --fail-fast    Stop on first task failure\n"
	desc += "  --max-parallel Limit concurrent execution\n"
	desc += "  --no-logs      Don't save output to log files\n"
	desc += "  --dry-run      Show plan without executing\n"

	return desc
}

// runTaskCommand is the implementation for task commands.
func runTaskCommand(taskName string, args []string, hostFlag, tagFlag string, excluded []string, probeTimeoutFlag string, localFlag, skipDepsFlag bool, fromFlag string, repeatCount, tailCount int, ttyFlag bool, exclusive *bool) error {
	probeTimeout, err := ParseProbeTimeout(probeTimeoutFlag)
	if err != nil {
		return err
	}

	if err := checkRepeatFlags(runCmdFlags{Repeat: repeatCount, Tail: tailCount, ProbeTimeout: probeTimeoutFlag}); err != nil {
		return err
	}

	// If --repeat is specified, use parallel execution
	if repeatCount > 1 {
		exitCode, err := runTaskRepeated(taskName, args, repeatCount, hostFlag, tagFlag, excluded, localFlag, exclusive)
		if err != nil {
			return err
		}
		if exitCode != 0 {
			return errors.NewExitError(exitCode)
		}
		return nil
	}

	exitCode, err := RunTask(TaskOptions{
		TaskName:     taskName,
		Args:         args,
		Host:         hostFlag,
		Tag:          tagFlag,
		Exclude:      excluded,
		ProbeTimeout: probeTimeout,
		Quiet:        Quiet(),
		Local:        localFlag,
		SkipDeps:     skipDepsFlag,
		From:         fromFlag,
		Tail:         tailCount,
		TTY:          ttyFlag,
		Exclusive:    exclusive,
	})

	if err != nil {
		return err
	}

	if exitCode != 0 {
		return errors.NewExitError(exitCode)
	}

	return nil
}

// runTaskRepeated runs a task N times in parallel across available hosts.
// Used for flake detection - run the same task multiple times to surface intermittent failures.
func runTaskRepeated(taskName string, args []string, repeatCount int, hostFlag, tagFlag string, excluded []string, localFlag bool, exclusive *bool) (int, error) {
	start := time.Now()
	// Load and validate config, and decide local vs remote
	resolved, target, err := loadRunConfig(localFlag, hostFlag, tagFlag, excluded)
	if err != nil {
		return 1, err
	}

	// Get the task to extract its command
	task, err := config.GetTask(resolved.Project, taskName)
	if err != nil {
		return 1, err
	}

	cmd, err := repeatedCommand(resolved, target, task, args)
	if err != nil {
		return 1, err
	}
	if cmd == "" {
		return 1, errors.New(errors.ErrConfig,
			fmt.Sprintf("Task '%s' has no command to run", taskName),
			"Task must have a 'run' field or 'steps' defined.")
	}

	// Check for dependencies - not supported with --repeat
	if config.HasDependencies(task) {
		return 1, errors.New(errors.ErrConfig,
			"Can't use --repeat with tasks that have dependencies",
			"Run its dependencies first, then repeat a task that has no 'depends'.")
	}

	// Create N synthetic tasks with the same command
	tasks := make([]parallel.TaskInfo, repeatCount)
	for i := 0; i < repeatCount; i++ {
		tasks[i] = parallel.TaskInfo{
			Name:         fmt.Sprintf("%s-%d", taskName, i+1),
			Index:        i,
			Command:      cmd,
			Env:          task.Env,
			Setup:        task.Setup,
			AllowedHosts: task.Hosts,
			Require:      task.Require,
			Exclusive:    exclusiveOr(exclusive, task.Exclusive),
			// Nothing is pulled after a repeat. This only keeps two of them
			// from writing the task's files at once on a host.
			Pull: task.Pull,
		}
	}

	// Resolve hosts (none for a local target)
	hostOrder, hosts, err := resolveTargetHosts(resolved, target, hostFlag)
	if err != nil {
		return 1, err
	}

	// Filter by tag if specified
	if tagFlag != "" {
		hosts, hostOrder = filterHostsByTag(hosts, hostOrder, tagFlag)
		if len(hosts) == 0 {
			return 1, errors.New(errors.ErrConfig,
				fmt.Sprintf("No hosts found with tag '%s'", tagFlag),
				"Check your host tags in ~/.rr/config.yaml.")
		}
	}

	if err := applySubtaskHosts(tasks, target, hostOrder); err != nil {
		return 1, err
	}

	// Build parallel config. Workers sync through the same callbacks as a
	// single run, so invalidation, provenance and prune notices show up.
	syncNotices := &parallelSyncNotices{idleAfter: config.PruneIdleAfter(resolved)}
	parallelCfg := parallel.Config{
		LocalReason: target.reason,
		StartTime:   start,
		MaxParallel: task.MaxParallel,
		OutputMode:  parallel.OutputProgress,
		SaveLogs:    true,
		SyncOptions: syncNotices.optionsFor,
		Timeout:     taskTimeout(task),
		CheckTask:   checkTaskTools(resolved),
	}
	setParallelEventHooks(&parallelCfg, resolved.Project.Lock.Timeout)

	// Set up log writer
	var logWriter *logs.LogWriter
	logDir := resolved.Global.Logs.Dir
	if logDir == "" {
		logDir = "~/.rr/logs"
	}
	logWriter, err = logs.NewLogWriter(logDir, taskName+"-repeat")
	if err != nil {
		logWriter = nil
	} else {
		parallelCfg.LogDir = logWriter.Dir()
	}

	reports := make(taskReports, len(tasks))
	for i := range reports {
		reports[i] = taskReport{name: taskName, task: task}
	}
	reportUnstarted := reports.reportTasks(&parallelCfg, logWriter, resolved.ProjectRoot)

	// Cleanup old logs
	_ = logs.Cleanup(resolved.Global.Logs)

	if target.local && !PrettyMode() {
		emitLocalConnect(target)
	}

	// Create orchestrator
	orchestrator := parallel.NewOrchestrator(tasks, hosts, hostOrder, resolved, parallelCfg)

	result, _, err := executeParallel(orchestrator, syncNotices, logWriter, taskName+"-repeat")
	if err != nil {
		return errorExitCode(err), err
	}
	reportUnstarted()

	return reports.renderParallelResult(result, logWriter, taskName+"-repeat", target.reason, true), nil
}

// repeatedCommand is the command each run of 'rr <task> --repeat' executes,
// with args applied as for a single run.
func repeatedCommand(resolved *config.ResolvedConfig, target execTarget, task *config.TaskConfig, args []string) (string, error) {
	if len(task.Steps) > 0 {
		if len(args) > 0 {
			return "", stepsTakeNoArgsError()
		}
		return buildStepsCommand(task.Steps), nil
	}
	if !target.local {
		args = rewriteArgsForHosts(resolved, args)
	}
	return effectiveTaskCommand(task, args)
}

func stepsTakeNoArgsError() error {
	return errors.New(errors.ErrConfig,
		"Can't pass arguments to multi-step tasks",
		"Arguments (and {args} placeholders) are only supported for tasks with a single 'run' command.")
}

// stepHandlerFor returns the step progress display for a multi-step task, or
// nil for a single-command task. The display is for --pretty; in structured
// mode stdout carries only the steps' own output.
func stepHandlerFor(task *config.TaskConfig, phaseDisplay *ui.PhaseDisplay, quiet bool) exec.StepHandler {
	if len(task.Steps) == 0 {
		return nil
	}
	return &taskStepHandler{phaseDisplay: phaseDisplay, quiet: quiet || !PrettyMode()}
}

// taskStepHandler implements exec.StepHandler to show step progress during multi-step tasks.
type taskStepHandler struct {
	phaseDisplay *ui.PhaseDisplay
	quiet        bool
}

// OnStepStart is called before a step begins execution.
func (h *taskStepHandler) OnStepStart(stepNum, totalSteps int, step config.TaskStep) {
	if h.quiet {
		return
	}

	mutedStyle := lipgloss.NewStyle().Foreground(ui.ColorMuted)
	boldStyle := lipgloss.NewStyle().Bold(true)

	stepName := step.Name
	if stepName == "" {
		stepName = fmt.Sprintf("step %d", stepNum)
	}

	// Show step header: ━━━ Step 1/3: Sync dependencies ━━━
	header := fmt.Sprintf("Step %d/%d: %s", stepNum, totalSteps, stepName)
	headerLine := fmt.Sprintf("━━━ %s ━━━", header)
	fmt.Printf("\n%s\n", boldStyle.Render(headerLine))

	// Show the command being run
	fmt.Printf("%s %s\n\n", mutedStyle.Render("$"), step.Run)
}

// OnStepComplete is called after a step finishes execution.
func (h *taskStepHandler) OnStepComplete(stepNum, totalSteps int, step config.TaskStep, duration time.Duration, exitCode int) {
	if h.quiet {
		return
	}

	var symbol string
	var symbolColor lipgloss.Color

	if exitCode == 0 {
		symbol = ui.SymbolSuccess
		symbolColor = ui.ColorSuccess
	} else {
		symbol = ui.SymbolFail
		symbolColor = ui.ColorError
	}

	symbolStyle := lipgloss.NewStyle().Foreground(symbolColor)
	mutedStyle := lipgloss.NewStyle().Foreground(ui.ColorMuted)

	stepName := step.Name
	if stepName == "" {
		stepName = fmt.Sprintf("step %d", stepNum)
	}

	// Show step completion: ● Step 1/3 complete (2.3s)
	fmt.Printf("\n%s Step %d/%d: %s %s\n",
		symbolStyle.Render(symbol),
		stepNum,
		totalSteps,
		stepName,
		mutedStyle.Render(fmt.Sprintf("(%.1fs)", duration.Seconds())),
	)
}

package parallel

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	rrexec "github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/load"
	"github.com/rileyhilliard/rr/internal/lock"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
)

// OutputMode controls how parallel task output is displayed.
type OutputMode string

const (
	// OutputProgress shows live status updates (default).
	OutputProgress OutputMode = "progress"
	// OutputStream shows real-time interleaved output with prefixes.
	OutputStream OutputMode = "stream"
	// OutputVerbose shows full output per task on completion.
	OutputVerbose OutputMode = "verbose"
	// OutputQuiet shows summary only.
	OutputQuiet OutputMode = "quiet"
	// OutputNone prints nothing. Structured mode uses it: stdout carries only
	// the commands' output, and the caller reports progress as events.
	OutputNone OutputMode = "none"
)

// RequeueReason is why a task has to go to another host. The values are part
// of the structured output.
type RequeueReason string

const (
	ConnectFailed       RequeueReason = "connect_failed"       // the host was never reached
	ConnectionLost      RequeueReason = "connection_lost"      // its connection died
	LockFailed          RequeueReason = "lock_failed"          // it can't be locked at all
	LockLost            RequeueReason = "lock_lost"            // another run took its lock over
	SyncFailed          RequeueReason = "sync_failed"          // the project couldn't be synced to it
	NotAnswering        RequeueReason = "not_answering"        // it's connected, but commands don't come back
	MissingRequirements RequeueReason = "missing_requirements" // it can't run this one task
)

// Config holds configuration for parallel execution.
type Config struct {
	LocalReason string        // Why rr chose this machine, even when a configured local host supplies the lock.
	StartTime   time.Time     // Invocation start, or zero to start at Run.
	MaxParallel int           // Max concurrent tasks over all hosts (0 = one per slot)
	FailFast    bool          // Stop on first failure
	Timeout     time.Duration // Per-task timeout (0 = no timeout)
	OutputMode  OutputMode    // How to display output
	SaveLogs    bool          // Write output to log files
	LogDir      string        // Directory for log files
	Setup       string        // Command to run once per host before subtasks (each task can have its own too)

	// Subdir is where under its working directory every task's command runs,
	// once setup has run. The caller has Checked it against every host's dir.
	Subdir rrexec.Subdir

	// SyncOptions returns the sync options for a host's sync (nil callback or
	// nil result: sync's defaults). It's asked again if the host syncs again,
	// because another run synced to the directory meanwhile. The CLI supplies it so parallel
	// syncs get the same notices as single runs without this package
	// importing cli.
	SyncOptions func(hostName string) *rrsync.SyncOptions

	// ProbeTimeout bounds each connection attempt to a host (0 = the
	// configured probe_timeout).
	ProbeTimeout time.Duration

	// CheckTask, if set, reports whether a connected host can run a task (its
	// required tools are there). On an error that task stays off that host for
	// the rest of the run and goes to another; the host still gets others. ctx
	// ends when the user stops the run.
	CheckTask func(ctx context.Context, conn *host.Connection, task TaskInfo) error

	// AfterTask, if set, is called after each task that ran on a host, while
	// the task still has its slot there. The CLI pulls the task's files here,
	// before another run or subtask can overwrite them. It's called
	// concurrently, also for one host, which goes on with other tasks. It
	// isn't called once the user stopped the run, which also ends ctx.
	// Fail-fast doesn't end it: a failed task's files are worth having.
	AfterTask func(ctx context.Context, task TaskInfo, result TaskResult)

	// OpenLog, if set, returns where a task's output goes line by line while
	// its command runs, so a long task can be followed. It's called once per
	// task that starts. The writer gets stdout and stderr mixed, from several
	// goroutines, and nil turns it off.
	OpenLog func(task TaskInfo) io.WriteCloser

	// OnTaskDone, if set, is called with each result as soon as there is one,
	// also for a task that never ran. Workers call it concurrently.
	OnTaskDone func(result TaskResult)

	// OnRequeue, if set, is called when a task has to go to another host, so
	// the CLI can report it as a structured event. With MissingRequirements
	// that's the one task CheckTask kept off the host. With any other reason
	// the host left the run. For a host that had no task yet, taskName is the
	// one it would have run next, empty for none.
	OnRequeue func(taskName, hostName string, reason RequeueReason, cause error)

	// OnLockWarn, if set, receives a host's lock warnings (a stale or
	// dead-holder lock was stolen, or the worker couldn't take or release
	// the lock) so the CLI can report them as events. The output manager
	// shows them in every mode but OutputNone.
	OnLockWarn func(hostName, msg string)

	// OnLockWait, if set, is called once per wait when a worker can't have its
	// host yet and starts waiting, so the CLI can say who the run is waiting
	// on. wait says why, and has every run on the host. whySharedDir is rrsync.WhySharedDir for the host. Workers call it
	// concurrently.
	OnLockWait func(hostName string, wait lock.Wait, whySharedDir string)

	// OnHostSlow, if set, is called when a host has left a lock command
	// unanswered for host.SlowAnswer, so the CLI can say which one the run is
	// waiting on. Workers call it concurrently.
	OnHostSlow func(hostName string)

	// OnYield, if set, is called when a host with subtasks left goes to runs
	// that were waiting for it. The host carries on with this run after them.
	// wait says what it waits for meanwhile. Its Holder is nil when it isn't
	// known yet who has the host. Workers call it concurrently.
	OnYield func(hostName string, wait lock.Wait)

	// OnPullsOverlap, if set, is called once per run when a subtask can't run
	// beside another one on a host with several slots, because both pull the
	// same files. msg says so and what to do about it.
	OnPullsOverlap func(taskName, msg string)
}

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() Config {
	return Config{
		MaxParallel: 0, // No limit (one per slot)
		FailFast:    false,
		Timeout:     0, // No timeout
		OutputMode:  OutputProgress,
		SaveLogs:    false,
		LogDir:      "",
	}
}

// Result holds the aggregate result of parallel execution.
type Result struct {
	Timing      Timing
	TaskResults []TaskResult  // Results for passed and failed tasks
	Duration    time.Duration // Total wall-clock time
	HostsUsed   []string      // Hosts that executed tasks
	Passed      int           // Count of passed tasks
	Failed      int           // Count of failed tasks
	Skipped     int           // Tasks omitted from TaskResults because of fail-fast

	// HostReached is whether rr connected to any host, even if nothing ran
	// there. It's false for a run with no hosts.
	HostReached bool

	// Stopped is whether the caller stopped the run (Ctrl+C) and tasks were
	// cut off or left out because of it. Fail-fast doesn't count.
	Stopped bool
}

// Success returns true if all tasks passed.
func (r *Result) Success() bool {
	return r.Failed == 0 && r.Skipped == 0
}

// TaskResult holds the result of a single task execution.
type TaskResult struct {
	Load      *load.Summary
	TaskName  string
	TaskIndex int    // Position in task list (for duplicate name handling)
	Command   string // Original command (for formatter detection)
	Host      string
	Alias     string      // SSH alias the host was reached through (empty if never connected)
	Slot      rrexec.Slot // The slot it had on its host, zero when it never got a host
	HostSlots int         // How many slots its host has by config, 0 when it never got a host
	Ran       bool        // The command started: false when setup failed or no host took the task
	LockLost  bool        // Another run got the host while the command ran, or someone removed the lock
	ExitCode  int
	Duration  time.Duration // How long the command ran, without sync and setup
	Error     error
	Output    []byte // Captured stdout+stderr for summary
	StartTime time.Time
	EndTime   time.Time
}

// ID returns a unique identifier for this task result.
func (r *TaskResult) ID() string {
	return taskID(r.TaskName, r.TaskIndex)
}

// SlotToReport is the slot to tell people about. ok is false for a task that
// never got a host, and on a host with one slot, where it says nothing.
func (r *TaskResult) SlotToReport() (slot rrexec.Slot, ok bool) {
	return r.Slot, r.HostSlots > 1
}

// NoHost is TaskResult.Host for a task that never got a host to run on.
const NoHost = "none"

// Success returns true if the task passed (exit code 0).
func (r *TaskResult) Success() bool {
	return r.ExitCode == 0 && r.Error == nil
}

// TaskStatus represents the current state of a task.
type TaskStatus int

const (
	TaskPending TaskStatus = iota
	TaskSyncing            // Assigned to host, syncing or running setup
	TaskRunning            // Actually executing the command
	TaskPassed
	TaskFailed
)

// String returns the string representation of the task status.
func (s TaskStatus) String() string {
	switch s {
	case TaskPending:
		return "pending"
	case TaskSyncing:
		return "syncing"
	case TaskRunning:
		return "running"
	case TaskPassed:
		return "passed"
	case TaskFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// TaskInfo represents a task to be executed with its resolved configuration.
type TaskInfo struct {
	Name    string            // Task name from config
	Index   int               // Position in task list (for duplicate name handling)
	Command string            // Command to execute
	Env     map[string]string // Environment variables
	WorkDir string            // Working directory on remote

	// Setup is the task's own setup command. It runs with the task's Env, once
	// per host however many tasks share both, after Config.Setup.
	Setup string

	// AllowedHosts restricts which hosts may run this task (from the
	// subtask's `hosts:` list). Empty means any host.
	AllowedHosts []string

	// Require lists the tools the subtask itself needs, from its `require:`.
	// The orchestrator doesn't read it; Config.CheckTask does.
	Require []string

	// Timeout is the subtask's own `timeout:`, 0 for none. Config.Timeout
	// applies as well, so the shorter one stops it.
	Timeout time.Duration

	// Pull is the subtask's `pull:` config. The caller pulls in
	// Config.AfterTask, if at all. The scheduler only keeps subtasks that name
	// the same files here from running together on a host.
	Pull []config.PullItem

	// Exclusive is whether the task needs its host to itself.
	Exclusive bool

	// Estimate is how long the task took in earlier runs, 0 when unknown.
	// The scheduler starts long tasks first.
	Estimate time.Duration

	// HostEstimates is the same for each host that has run the task. The
	// scheduler leaves a task to the host that would be done with it first.
	HostEstimates map[string]HostEstimate
}

// HostEstimate is how long a task took on one host.
type HostEstimate struct {
	Duration time.Duration
	Samples  int // runs it's based on, 0 when the host hasn't run the task
}

// EstimateOn is how long the task should take on a host: what it took there
// before, or else its overall estimate, with no samples.
func (t TaskInfo) EstimateOn(hostName string) HostEstimate {
	if onHost, ok := t.HostEstimates[hostName]; ok {
		return onHost
	}
	return HostEstimate{Duration: t.Estimate}
}

// timeoutFor is the shorter of the run's per-task timeout and the task's own,
// 0 for none.
func (c Config) timeoutFor(task TaskInfo) time.Duration {
	if task.Timeout > 0 && (c.Timeout <= 0 || task.Timeout < c.Timeout) {
		return task.Timeout
	}
	return max(c.Timeout, 0)
}

// withTimeout bounds ctx by the task's timeout.
func (c Config) withTimeout(ctx context.Context, task TaskInfo) (context.Context, context.CancelFunc) {
	limit := c.timeoutFor(task)
	if limit == 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, limit)
}

// timeoutError says that the task's timeout stopped it. cause is the ended
// context's error.
func (c Config) timeoutError(task TaskInfo, cause error) error {
	limit := c.timeoutFor(task).String()
	if strings.HasSuffix(limit, "m0s") {
		limit = strings.TrimSuffix(limit, "0s") // 5m, not 5m0s
	}
	return errors.WrapWithCode(cause, errors.ErrExec,
		fmt.Sprintf("Task '%s' was stopped after its %s timeout", task.Name, limit),
		"Check the log for where it hung, or raise the timeout in .rr.yaml.")
}

// AllowsHost reports whether this task may run on the named host.
func (t TaskInfo) AllowsHost(hostName string) bool {
	if len(t.AllowedHosts) == 0 {
		return true
	}
	for _, h := range t.AllowedHosts {
		if h == hostName {
			return true
		}
	}
	return false
}

// ID returns a unique identifier for this task.
func (t TaskInfo) ID() string {
	return taskID(t.Name, t.Index)
}

// taskID creates a unique task identifier from name and index.
func taskID(name string, index int) string {
	return fmt.Sprintf("%s#%d", name, index)
}

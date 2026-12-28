package parallel

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	rrexec "github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// hostWorker executes tasks on a specific host.
type hostWorker struct {
	orchestrator *Orchestrator
	hostName     string
	host         config.Host
	conn         *host.Connection
	connMu       sync.Mutex
	hostLock     *lock.Lock
	syncErr      error // the first task's lock-and-sync outcome (see ensureSync)
	cannotLock   bool  // syncErr is a lock this host couldn't take, not one another run holds
	resultChan   chan<- TaskResult
	failed       *bool
	failedMu     *sync.Mutex
}

// executeTaskWithRequeue runs a single task on the host, returning whether the task
// should be re-queued (e.g., if the host is unavailable).
// Returns (result, shouldRequeue). If shouldRequeue is true, the result should be ignored
// and the task should be sent to another host.
func (w *hostWorker) executeTaskWithRequeue(ctx context.Context, task TaskInfo) (TaskResult, bool) {
	result := TaskResult{
		TaskName:  task.Name,
		TaskIndex: task.Index,
		Command:   task.Command,
		Host:      w.hostName,
		StartTime: time.Now(),
	}

	// Notify output manager: task is syncing (connecting, syncing files, waiting for lock)
	if w.orchestrator.outputMgr != nil {
		w.orchestrator.outputMgr.TaskSyncing(task.Name, task.Index, w.hostName)
	}

	// Ensure we have a connection - if this fails due to host unavailability,
	// re-queue the task. But if the context was cancelled or timed out,
	// don't re-queue since that's an intentional stop.
	if err := w.ensureConnection(ctx); err != nil {
		// Check if context was cancelled or timed out - don't re-queue in that case
		if ctx.Err() != nil ||
			stderrors.Is(err, context.Canceled) ||
			stderrors.Is(err, context.DeadlineExceeded) {
			result.Error = err
			result.ExitCode = 1
			result.EndTime = time.Now()
			result.Duration = result.EndTime.Sub(result.StartTime)
			w.notifyComplete(result)
			return result, false
		}
		// The host is unavailable: re-queue the task. result.Error carries
		// the cause for the re-queue notice.
		result.Error = err
		return result, true
	}

	// From here, we have a connection. Execute normally. Record the alias
	// that connected so a later pull goes through the same one.
	result.Alias = w.conn.Alias

	// Ensure host is synced (once per host)
	if err := w.ensureSync(ctx); err != nil {
		result.Error = err
		if w.cannotLock {
			// Nothing can run here, so another host takes the task, as when
			// this one can't be reached. Failing it here would take no time,
			// and this worker would fail the whole queue while others sync.
			// Once the run is cancelled no host takes it.
			if ctx.Err() == nil {
				return result, true
			}
			result.Error = lock.InterruptedError(w.hostName, ctx.Err())
		}
		result.ExitCode = 1
		result.EndTime = time.Now()
		result.Duration = result.EndTime.Sub(result.StartTime)
		w.notifyComplete(result)
		return result, false
	}

	return w.executeTaskInternal(ctx, task, result), false
}

// executeTaskInternal executes a task on a host that is connected, locked and
// synced.
func (w *hostWorker) executeTaskInternal(ctx context.Context, task TaskInfo, result TaskResult) TaskResult {
	// Run setup command if configured (once per host, after sync)
	if err := w.ensureSetup(ctx); err != nil {
		result.Error = err
		result.ExitCode = 1
		result.EndTime = time.Now()
		result.Duration = result.EndTime.Sub(result.StartTime)
		w.notifyComplete(result)
		return result
	}

	// Update lock command to show current task in monitor.
	// We hold connMu briefly to safely read hostLock (Close() may nil it concurrently).
	// Error is intentionally ignored: UpdateCommand is best-effort for monitoring visibility
	// and failure doesn't affect task execution. The lock itself remains valid.
	w.connMu.Lock()
	hostLock := w.hostLock
	w.connMu.Unlock()
	if hostLock != nil {
		_ = hostLock.UpdateCommand(task.Name)
	}

	// Notify output manager: task is now actually executing
	if w.orchestrator.outputMgr != nil {
		w.orchestrator.outputMgr.TaskExecuting(task.Name, task.Index)
	}

	// Execute the task with timeout if configured
	execCtx, cancel := w.orchestrator.config.withTimeout(ctx, task)
	defer cancel()

	// Capture output
	var outputBuf bytes.Buffer
	var stderrBuf bytes.Buffer

	// Build the command
	workDir := task.WorkDir
	if workDir == "" && w.host.Dir != "" {
		workDir = config.ExpandRemote(w.host.Dir)
	}
	cmd := w.orchestrator.config.Subdir.Enter(workDir, task.Command)

	// Execute the command
	exitCode, err := w.execCommand(execCtx, cmd, task.Env, workDir, &outputBuf, &stderrBuf)

	result.ExitCode = exitCode
	if stderrors.Is(err, context.DeadlineExceeded) {
		result.ExitCode = config.TimeoutExitCode
	}
	result.Error = err
	result.Output = append(outputBuf.Bytes(), stderrBuf.Bytes()...)
	result.EndTime = time.Now()
	result.Duration = result.EndTime.Sub(result.StartTime)

	// Stream output if in stream mode
	if w.orchestrator.outputMgr != nil {
		// Output line by line for stream mode
		for _, line := range bytes.Split(outputBuf.Bytes(), []byte("\n")) {
			if len(line) > 0 {
				w.orchestrator.outputMgr.TaskOutput(task.Name, task.Index, line, false)
			}
		}
		for _, line := range bytes.Split(stderrBuf.Bytes(), []byte("\n")) {
			if len(line) > 0 {
				w.orchestrator.outputMgr.TaskOutput(task.Name, task.Index, line, true)
			}
		}
	}

	w.notifyComplete(result)
	return result
}

// ensureConnection establishes an SSH connection to the host if needed, and
// fails when the connection it already has has died. It doesn't reconnect:
// the heartbeat couldn't touch the lock while the connection was down, so
// another rr may have taken it as stale; the caller re-queues the task
// instead of running it here unlocked.
func (w *hostWorker) ensureConnection(_ context.Context) error {
	w.connMu.Lock()
	defer w.connMu.Unlock()

	if w.conn != nil {
		if w.conn.Alive() {
			return nil
		}
		return errors.WrapWithCode(sshutil.ErrConnectionLost, errors.ErrSSH,
			fmt.Sprintf("Lost the connection to '%s'", w.hostName),
			"The network dropped or the machine running rr slept. Run 'rr doctor' to check the host.")
	}

	// Create a selector for this specific host
	hosts := map[string]config.Host{w.hostName: w.host}
	selector := host.NewSelector(hosts)
	if resolved := w.orchestrator.resolved; resolved != nil && resolved.Global != nil && resolved.Global.Defaults.ProbeTimeout > 0 {
		selector.SetTimeout(resolved.Global.Defaults.ProbeTimeout)
	}

	// Try to connect
	conn, err := selector.Select(w.hostName)
	if err != nil {
		return err
	}

	w.conn = conn
	return nil
}

// ensureSync syncs files to the host and acquires a lock if not already done.
// The lock is held for the lifetime of the worker to prevent conflicts with
// other rr processes while parallel tasks are running on this host. Only the
// first task tries; later ones get its outcome, so a task never runs on a
// host whose lock the first one failed to take.
func (w *hostWorker) ensureSync(ctx context.Context) error {
	// Check if already synced (and locked)
	if w.orchestrator.markHostSynced(w.hostName) {
		return w.syncErr
	}
	w.syncErr = w.lockAndSync(ctx)
	return w.syncErr
}

// lockAndSync takes the host's lock and syncs files to it.
func (w *hostWorker) lockAndSync(ctx context.Context) error {

	// Skip sync for local connections
	if w.conn != nil && w.conn.IsLocal {
		return nil
	}

	// Use project root if available, otherwise fall back to cwd.
	// This ensures parallel tasks sync from the correct directory when
	// run from a subdirectory (matching the single-task workflow behavior).
	workDir := resolveWorkDir(w.orchestrator.resolved)
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			return errors.Wrap(err, "resolve working directory for sync")
		}
	}

	// Acquire lock before syncing
	lockCfg := config.DefaultConfig().Lock
	if w.orchestrator.resolved != nil && w.orchestrator.resolved.Project != nil {
		lockCfg = w.orchestrator.resolved.Project.Lock
	}

	if lockCfg.Enabled && w.conn != nil {
		// Acquire lock with placeholder - UpdateCommand is called per-task with actual task name
		lockOpts := []lock.AcquireOption{lock.WithContext(ctx)}
		if onWarn := w.orchestrator.config.OnLockWarn; onWarn != nil {
			lockOpts = append(lockOpts, lock.WithWarnFunc(func(msg string) { onWarn(w.hostName, msg) }))
		}
		if onWait := w.orchestrator.config.OnLockWait; onWait != nil {
			lockOpts = append(lockOpts, lock.WithWaitFunc(func(holder *lock.LockInfo) { onWait(w.hostName, holder) }))
		}
		hostLock, err := lock.Acquire(w.conn, lockCfg, "starting...", lockOpts...)
		if err != nil {
			w.cannotLock = errors.IsCode(err, errors.ErrLockFailed) || errors.IsCode(err, errors.ErrSSH)
			return err
		}
		hostLock.StartHeartbeat()
		w.hostLock = hostLock
		w.recordLocalJobs(hostLock)
	}

	// Get sync config
	syncCfg := config.DefaultConfig().Sync
	if w.orchestrator.resolved != nil && w.orchestrator.resolved.Project != nil {
		syncCfg = w.orchestrator.resolved.Project.Sync
	}

	// Perform sync. The caller's options carry the invalidation, provenance
	// and prune callbacks, so a parallel sync reports the same notices as a
	// single run.
	return rrsync.SyncWithOptions(w.conn, workDir, syncCfg, nil, w.syncOptions())
}

// recordLocalJobs makes a local host record the process group of each task it
// starts in hostLock, so a task left running by a killed rr keeps the host
// locked until it stops (see lock.LockInfo.IsDeadLocalHolder).
func (w *hostWorker) recordLocalJobs(hostLock *lock.Lock) {
	client, ok := w.conn.Client.(*host.LocalClient)
	if !ok {
		return
	}
	onWarn := w.orchestrator.config.OnLockWarn
	client.SetOnStart(func(pgid int) {
		if err := hostLock.SetJobPGID(pgid); err != nil && onWarn != nil {
			onWarn(w.hostName, fmt.Sprintf("Warning: couldn't record the task in the lock on %s (%v); if rr is killed, another run may start before the task stops", w.hostName, err))
		}
	})
}

// syncOptions returns the caller-supplied sync options for this host, or nil
// when the caller didn't set Config.SyncOptions.
func (w *hostWorker) syncOptions() *rrsync.SyncOptions {
	if w.orchestrator.config.SyncOptions == nil {
		return nil
	}
	return w.orchestrator.config.SyncOptions(w.hostName)
}

// ensureSetup runs the setup command once per host after sync.
// Setup failures abort all subsequent tasks on this host.
func (w *hostWorker) ensureSetup(ctx context.Context) error {
	// No setup configured
	if w.orchestrator.config.Setup == "" {
		return nil
	}

	// Check if setup already attempted for this host
	alreadyAttempted, previousErr := w.orchestrator.checkHostSetup(w.hostName)
	if alreadyAttempted {
		// Return the same error (or nil) as the first attempt
		return previousErr
	}

	// Get working directory for setup command
	workDir := ""
	if w.host.Dir != "" {
		workDir = config.ExpandRemote(w.host.Dir)
	}

	// Execute setup command
	var stdout, stderr bytes.Buffer
	exitCode, err := w.execCommand(ctx, w.orchestrator.config.Setup, nil, workDir, &stdout, &stderr)

	var setupErr error
	if err != nil {
		setupErr = fmt.Errorf("setup command failed: %w", err)
	} else if exitCode != 0 {
		output := stdout.String() + stderr.String()
		setupErr = fmt.Errorf("setup command failed with exit code %d: %s", exitCode, output)
	}

	// Record result so subsequent tasks on this host get the same outcome
	w.orchestrator.recordHostSetup(w.hostName, setupErr)

	return setupErr
}

// execCommand executes a command on the host with output capture.
func (w *hostWorker) execCommand(
	ctx context.Context,
	cmd string,
	env map[string]string,
	workDir string,
	stdout, stderr *bytes.Buffer,
) (int, error) {
	fullCmd := w.fullCommand(cmd, env, workDir)

	// Check for context cancellation
	select {
	case <-ctx.Done():
		return 1, ctx.Err()
	default:
	}

	// Execute via SSH
	if w.conn == nil || w.conn.Client == nil {
		return 1, fmt.Errorf("no SSH connection available for host %s", w.hostName)
	}

	return w.conn.Client.ExecStreamContext(ctx, fullCmd, stdout, stderr)
}

// fullCommand builds the remote command for this host: taskEnv merged with
// host and project defaults env, and host plus project setup commands, the
// same merge single tasks use.
func (w *hostWorker) fullCommand(cmd string, taskEnv map[string]string, workDir string) string {
	project := w.orchestrator.project()
	env := config.MergedTaskEnv(project, &w.host, taskEnv)
	setup := config.GetMergedSetupCommands(project, &w.host)
	return rrexec.BuildCommand(cmd, env, workDir, setup)
}

// notifyComplete notifies the output manager that a task completed.
func (w *hostWorker) notifyComplete(result TaskResult) {
	if w.orchestrator.outputMgr != nil {
		w.orchestrator.outputMgr.TaskCompleted(result)
	}
}

// Close releases the lock and closes the worker's connection.
// Holds connMu to synchronize with executeTask's access to hostLock.
func (w *hostWorker) Close() error {
	w.connMu.Lock()
	defer w.connMu.Unlock()

	// Release the lock first (error ignored - best effort cleanup)
	if w.hostLock != nil {
		_ = w.hostLock.Release()
		w.hostLock = nil
	}

	if w.conn != nil {
		err := w.conn.Close()
		w.conn = nil
		return err
	}
	return nil
}

// localWorker executes tasks locally without SSH.
type localWorker struct {
	orchestrator *Orchestrator
}

// executeTask runs a single task locally.
func (w *localWorker) executeTask(ctx context.Context, task TaskInfo) TaskResult {
	result := TaskResult{
		TaskName:  task.Name,
		TaskIndex: task.Index,
		Command:   task.Command,
		Host:      "local",
		StartTime: time.Now(),
	}

	// Notify output manager: local tasks go straight to executing (no sync needed)
	if w.orchestrator.outputMgr != nil {
		w.orchestrator.outputMgr.TaskSyncing(task.Name, task.Index, "local")
	}

	// Run setup command if configured (once for local execution)
	if err := w.ensureSetup(ctx); err != nil {
		result.Error = err
		result.ExitCode = 1
		result.EndTime = time.Now()
		result.Duration = result.EndTime.Sub(result.StartTime)
		if w.orchestrator.outputMgr != nil {
			w.orchestrator.outputMgr.TaskCompleted(result)
		}
		return result
	}

	// Now executing
	if w.orchestrator.outputMgr != nil {
		w.orchestrator.outputMgr.TaskExecuting(task.Name, task.Index)
	}

	// Execute with timeout if configured
	execCtx, cancel := w.orchestrator.config.withTimeout(ctx, task)
	defer cancel()

	// Capture output
	var outputBuf bytes.Buffer

	// Run the command locally
	cmd := w.command(w.orchestrator.config.Subdir.Enter(task.WorkDir, task.Command), task.Env)
	cmd.Stdout = &outputBuf
	cmd.Stderr = &outputBuf

	// Set working directory if specified
	if task.WorkDir != "" {
		cmd.Dir = task.WorkDir
	}

	exitCode, err := rrexec.RunLocalCommand(execCtx, cmd)
	result.Output = outputBuf.Bytes()
	result.EndTime = time.Now()
	result.Duration = result.EndTime.Sub(result.StartTime)
	result.ExitCode = exitCode
	if err != nil {
		// Couldn't run, timed out, or cancelled (exit code from the stop).
		result.Error = err
		if stderrors.Is(err, context.DeadlineExceeded) {
			result.ExitCode = config.TimeoutExitCode
		} else if result.ExitCode <= 0 {
			result.ExitCode = 1
		}
	}

	// Stream output if in stream mode
	if w.orchestrator.outputMgr != nil {
		for _, line := range bytes.Split(outputBuf.Bytes(), []byte("\n")) {
			if len(line) > 0 {
				w.orchestrator.outputMgr.TaskOutput(task.Name, task.Index, line, false)
			}
		}
		w.orchestrator.outputMgr.TaskCompleted(result)
	}

	return result
}

// ensureSetup runs the setup command once for local execution.
func (w *localWorker) ensureSetup(ctx context.Context) error {
	// No setup configured
	if w.orchestrator.config.Setup == "" {
		return nil
	}

	// Check if setup already attempted (use "local" as the host name)
	alreadyAttempted, previousErr := w.orchestrator.checkHostSetup("local")
	if alreadyAttempted {
		// Return the same error (or nil) as the first attempt
		return previousErr
	}

	// Execute setup command locally
	cmd := w.command(w.orchestrator.config.Setup, nil)
	var outputBuf bytes.Buffer
	cmd.Stdout = &outputBuf
	cmd.Stderr = &outputBuf

	var setupErr error
	exitCode, err := rrexec.RunLocalCommand(ctx, cmd)
	switch {
	case err != nil:
		setupErr = fmt.Errorf("setup command failed: %w", err)
	case exitCode != 0:
		setupErr = fmt.Errorf("setup command failed with exit code %d: %s", exitCode, outputBuf.String())
	}

	// Record result so subsequent tasks get the same outcome
	w.orchestrator.recordHostSetup("local", setupErr)

	return setupErr
}

// command builds a local shell command with project defaults setup chained
// in front and taskEnv merged over defaults env, built the same way as a
// local single task (there is no host layer locally). Run it with
// rrexec.RunLocalCommand, which stops it on cancel.
func (w *localWorker) command(script string, taskEnv map[string]string) *exec.Cmd {
	project := w.orchestrator.project()
	env := config.MergedTaskEnv(project, nil, taskEnv)
	setup := config.GetMergedSetupCommands(project, nil)
	return exec.Command("sh", "-c", rrexec.BuildCommand(script, env, "", setup))
}

// resolveWorkDir returns the project root from the resolved config if available,
// or an empty string if not set. Callers should fall back to os.Getwd() when empty.
func resolveWorkDir(resolved *config.ResolvedConfig) string {
	if resolved != nil && resolved.ProjectRoot != "" {
		return resolved.ProjectRoot
	}
	return ""
}

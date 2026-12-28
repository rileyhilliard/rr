package parallel

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	rrexec "github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// This file is what a worker does to its machine: connect, lock, sync, set up
// and run commands. When it does which is in host_loop.go.

// hostWorker executes tasks on a specific host. Only its own goroutine uses
// it, so its state needs no lock.
type hostWorker struct {
	orchestrator *Orchestrator
	hostName     string
	host         config.Host
	conn         *host.Connection
	hostLock     *lock.Lock // nil while the host isn't locked, or locking is off

	// What's done on the host under the lock it holds now (see release).
	synced   bool
	setUp    bool
	setupErr error
}

// ensureConnection establishes an SSH connection to the host if needed, and
// fails when the connection it already has has died. It doesn't reconnect:
// the heartbeat couldn't touch the lock while the connection was down, so
// another rr may have taken it as stale; the host leaves the run instead of
// running tasks unlocked.
func (w *hostWorker) ensureConnection() error {
	if w.conn != nil {
		if w.conn.Alive() {
			return nil
		}
		return errors.WrapWithCode(sshutil.ErrConnectionLost, errors.ErrSSH,
			fmt.Sprintf("Lost the connection to '%s'", w.hostName),
			"The network dropped or the machine running rr slept. Run 'rr doctor' to check the host.")
	}

	conn, err := w.orchestrator.connect(w.hostName, w.host)
	if err != nil {
		return err
	}
	w.conn = conn
	w.orchestrator.markReached()
	return nil
}

// connectTimeout is how long each connection attempt to a host may take: the
// run's own limit, else the configured probe_timeout, else 0 for the default.
func connectTimeout(cfg Config, resolved *config.ResolvedConfig) time.Duration {
	if cfg.ProbeTimeout > 0 || resolved == nil || resolved.Global == nil {
		return cfg.ProbeTimeout
	}
	return resolved.Global.Defaults.ProbeTimeout
}

// connectWithin returns the function that opens a host's connection, giving
// each SSH alias timeout to answer, or the default when it's 0.
func connectWithin(timeout time.Duration) func(string, config.Host) (*host.Connection, error) {
	return func(hostName string, h config.Host) (*host.Connection, error) {
		selector := host.NewSelector(map[string]config.Host{hostName: h})
		if timeout > 0 {
			selector.SetTimeout(timeout)
		}
		return selector.Select(hostName)
	}
}

// acquireLock takes the host's lock, waiting for it until ctx ends if another
// run holds it, so other rr processes can't use the host while its tasks run.
// onWait is called once if it has to wait.
func (w *hostWorker) acquireLock(ctx context.Context, onWait func()) error {
	lockCfg := config.DefaultConfig().Lock
	if project := w.orchestrator.project(); project != nil {
		lockCfg = project.Lock
	}
	if !lockCfg.Enabled || w.conn.IsLocal {
		return nil
	}

	// Acquire lock with placeholder - UpdateCommand is called per-task with actual task name
	hostLock, err := lock.Acquire(w.conn, lockCfg, "starting...",
		lock.WithContext(ctx),
		lock.WithWaitFunc(func(holder *lock.LockInfo) {
			w.reportLockWait(holder)
			onWait()
		}),
		lock.WithWarnFunc(w.reportLockWarning),
	)
	if err != nil {
		return err
	}
	hostLock.StartHeartbeat()
	w.hostLock = hostLock
	w.recordLocalJobs(hostLock)
	return nil
}

// claimHost makes sure the host is still ours to use and names task in its
// lock, where 'rr monitor' and waiting runs see it. It fails when the
// connection died or another run took the lock over (ErrLock).
func (w *hostWorker) claimHost(task string) error {
	if err := w.ensureConnection(); err != nil {
		return err
	}
	if w.hostLock == nil {
		return nil
	}
	err := w.hostLock.UpdateCommand(task)
	if errors.IsCode(err, errors.ErrLock) || errors.IsCode(err, errors.ErrSSH) {
		return err
	}
	return nil // failing to write the name leaves the lock ours
}

// release gives up the host's lock. Another run may use the directory from
// here on, so whatever runs next has to lock, sync and set up again.
func (w *hostWorker) release() {
	w.synced, w.setUp, w.setupErr = false, false, nil
	if w.hostLock == nil {
		return
	}
	// On a dead connection this always fails, and the host is already
	// reported as lost.
	if err := w.hostLock.Release(); err != nil && w.conn.Alive() {
		w.reportLockWarning(fmt.Sprintf("Warning: couldn't release the lock on %s: %s", w.hostName, errorMessage(err)))
	}
	w.hostLock = nil
}

// close releases the lock and closes the connection.
func (w *hostWorker) close() {
	w.release()
	if w.conn != nil {
		_ = w.conn.Close() // nothing is left to do on it
		w.conn = nil
	}
}

// reportLockWait says the host is locked by another run and takes no
// subtasks until it's free. No task shows it, since the worker has none.
func (w *hostWorker) reportLockWait(holder *lock.LockInfo) {
	desc := "holder unknown"
	if holder != nil {
		desc = holder.Describe()
	}
	w.orchestrator.outputMgr.Warn(fmt.Sprintf("%s is locked, waiting: %s", w.hostName, desc))
	if onWait := w.orchestrator.config.OnLockWait; onWait != nil {
		onWait(w.hostName, holder)
	}
}

// reportLockWarning passes on a warning about the host's lock.
func (w *hostWorker) reportLockWarning(msg string) {
	w.orchestrator.outputMgr.Warn(msg)
	if onWarn := w.orchestrator.config.OnLockWarn; onWarn != nil {
		onWarn(w.hostName, msg)
	}
}

// recordLocalJobs makes a local host record the process group of each task it
// starts in hostLock, so a task left running by a killed rr keeps the host
// locked until it stops (see lock.LockInfo.IsDeadLocalHolder).
func (w *hostWorker) recordLocalJobs(hostLock *lock.Lock) {
	client, ok := w.conn.Client.(*host.LocalClient)
	if !ok {
		return
	}
	client.SetOnStart(func(pgid int) {
		if err := hostLock.SetJobPGID(pgid); err != nil {
			w.reportLockWarning(fmt.Sprintf("Warning: couldn't record the task in the lock on %s (%v); if rr is killed, another run may start before the task stops", w.hostName, err))
		}
	})
}

// ensureSync syncs the project to the host, once for as long as it stays
// locked.
func (w *hostWorker) ensureSync() error {
	if w.synced || w.conn.IsLocal {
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
			return errors.WrapWithCode(err, errors.ErrSync,
				"Couldn't find the directory to sync",
				"Run rr from inside the project.")
		}
	}

	syncCfg := config.DefaultConfig().Sync
	if project := w.orchestrator.project(); project != nil {
		syncCfg = project.Sync
	}

	// Perform sync. The caller's options carry the invalidation, provenance
	// and prune callbacks, so a parallel sync reports the same notices as a
	// single run.
	if err := rrsync.SyncWithOptions(w.conn, workDir, syncCfg, nil, w.syncOptions()); err != nil {
		return err
	}
	w.synced = true
	return nil
}

// syncOptions returns the caller-supplied sync options for this host, or nil
// when the caller didn't set Config.SyncOptions.
func (w *hostWorker) syncOptions() *rrsync.SyncOptions {
	if w.orchestrator.config.SyncOptions == nil {
		return nil
	}
	return w.orchestrator.config.SyncOptions(w.hostName)
}

// ensureSetup runs the setup command once for as long as the host stays
// locked. Later tasks get the first one's outcome, so none runs on a host
// whose setup failed.
func (w *hostWorker) ensureSetup(ctx context.Context) error {
	setup := w.orchestrator.config.Setup
	if setup == "" || w.setUp {
		return w.setupErr
	}

	var stdout, stderr bytes.Buffer
	exitCode, err := w.execCommand(ctx, setup, nil, w.remoteDir(), &stdout, &stderr)
	w.setUp = true
	w.setupErr = setupError(exitCode, err, stdout.String()+stderr.String())
	return w.setupErr
}

// setupError describes how a setup command failed, nil when it passed.
func setupError(exitCode int, err error, output string) error {
	switch {
	case err != nil:
		return fmt.Errorf("setup command failed: %w", err)
	case exitCode != 0:
		return fmt.Errorf("setup command failed with exit code %d: %s", exitCode, output)
	default:
		return nil
	}
}

// remoteDir is the project's directory on the host, empty for none.
func (w *hostWorker) remoteDir() string {
	if w.host.Dir == "" {
		return ""
	}
	return config.ExpandRemote(w.host.Dir)
}

// newResult returns the result of a task this host has in hand, to be filled
// in. The alias that connected is kept so a later pull goes through it too.
func (w *hostWorker) newResult(task TaskInfo) TaskResult {
	return TaskResult{
		TaskName:  task.Name,
		TaskIndex: task.Index,
		Command:   task.Command,
		Host:      w.hostName,
		Alias:     w.conn.Alias,
		StartTime: time.Now(),
	}
}

// runCommand runs a task's command on the host, which is synced and set up.
func (w *hostWorker) runCommand(ctx context.Context, task TaskInfo) TaskResult {
	w.orchestrator.outputMgr.TaskExecuting(task.Name, task.Index)

	execCtx, cancel := w.orchestrator.config.withTimeout(ctx, task)
	defer cancel()

	workDir := task.WorkDir
	if workDir == "" {
		workDir = w.remoteDir()
	}

	result := w.newResult(task)
	stdout := newStreamWriter(w.orchestrator.outputMgr, task, false)
	stderr := newStreamWriter(w.orchestrator.outputMgr, task, true)
	exitCode, err := w.execCommand(execCtx, task.Command, task.Env, workDir, stdout, stderr)
	if stderrors.Is(err, context.DeadlineExceeded) {
		exitCode = config.TimeoutExitCode
	}
	result.Ran = true
	result.ExitCode = exitCode
	result.Error = err
	result.Output = append(stdout.finish(), stderr.finish()...)
	result.EndTime = time.Now()
	result.Duration = result.EndTime.Sub(result.StartTime)
	return result
}

// execCommand executes a command on the host with output capture.
func (w *hostWorker) execCommand(
	ctx context.Context,
	cmd string,
	env map[string]string,
	workDir string,
	stdout, stderr io.Writer,
) (int, error) {
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	if w.conn.Client == nil {
		return 1, fmt.Errorf("no SSH connection available for host %s", w.hostName)
	}
	return w.conn.Client.ExecStreamContext(ctx, w.fullCommand(cmd, env, workDir), stdout, stderr)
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

// localWorker executes tasks locally without SSH.
type localWorker struct {
	orchestrator *Orchestrator
	setUp        bool
	setupErr     error
}

// executeTask runs a single task locally.
func (w *localWorker) executeTask(ctx context.Context, task TaskInfo) TaskResult {
	result := TaskResult{
		TaskName:  task.Name,
		TaskIndex: task.Index,
		Command:   task.Command,
		Host:      host.LocalAlias,
		StartTime: time.Now(),
	}
	// Local tasks need no sync, only the setup command.
	w.orchestrator.outputMgr.TaskSyncing(task.Name, task.Index, host.LocalAlias)
	if err := w.ensureSetup(ctx); err != nil {
		result.Error = err
		result.ExitCode = 1
		result.EndTime = time.Now()
		return result
	}
	w.orchestrator.outputMgr.TaskExecuting(task.Name, task.Index)

	execCtx, cancel := w.orchestrator.config.withTimeout(ctx, task)
	defer cancel()

	// One writer for both, so the command gets one pipe and its output keeps
	// its order.
	output := newStreamWriter(w.orchestrator.outputMgr, task, false)
	cmd := w.command(task.Command, task.Env)
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.Dir = task.WorkDir // empty runs it in the current directory

	result.Ran = true
	result.StartTime = time.Now()
	exitCode, err := rrexec.RunLocalCommand(execCtx, cmd)
	result.Output = output.finish()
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
	return result
}

// ensureSetup runs the setup command once. Later tasks get its outcome.
func (w *localWorker) ensureSetup(ctx context.Context) error {
	setup := w.orchestrator.config.Setup
	if setup == "" || w.setUp {
		return w.setupErr
	}

	cmd := w.command(setup, nil)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	exitCode, err := rrexec.RunLocalCommand(ctx, cmd)
	w.setUp = true
	w.setupErr = setupError(exitCode, err, output.String())
	return w.setupErr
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

package parallel

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	rrexec "github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/load"
	"github.com/rileyhilliard/rr/internal/lock"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// This file is what a worker does to its machine: connect, lock, sync and set up.
// When it does which is in host_loop.go and shift.go, and how a task's command
// runs is in lane.go.

// hostWorker is one host's session: its connection, its lock and what's done
// there. Only its own goroutine changes it, and not the connection or the lock
// while a lane is at work, so lanes can read those without a lock.
type hostWorker struct {
	orchestrator *Orchestrator
	durations    PhaseDurations
	sampler      load.Sampler // all lanes share it, so the host is asked once at a time
	stops        stopTurns
	hostName     string
	host         config.Host
	conn         *host.Connection
	// hostLock is nil while the host isn't locked, or locking is off. After a
	// release that can be retried it's still set for the next attempt.
	hostLock    *lock.Lock
	hold        hold // how the lock is held, or asked for
	hadLock     bool // whether it ever got the host's lock in this run
	unavailable bool // the worker already reported the host leaving the run

	// What's done on the host under the lock it holds now (see release).
	synced bool
	marker string // the sync marker our sync left, "" when it couldn't be read
	setups setupResults
}

// ensureConnection establishes an SSH connection to the host if needed, and
// fails when the connection it already has has died (see checkConnection).
func (w *hostWorker) ensureConnection(ctx context.Context) error {
	if w.conn != nil {
		return w.checkConnection()
	}

	start := time.Now()
	conn, err := w.orchestrator.connect(ctx, w.hostName, w.host)
	w.durations.Connect += time.Since(start)
	if err != nil {
		return err
	}
	conn.LocalReason = w.orchestrator.config.LocalReason
	w.conn = conn
	w.orchestrator.markReached()
	return nil
}

// checkConnection fails when the worker's connection has died. It doesn't
// reconnect: the heartbeat couldn't touch the lock while the connection was
// down, so another rr may have taken it as stale; the host leaves the run
// instead of running tasks unlocked.
func (w *hostWorker) checkConnection() error {
	if w.conn.Alive() {
		return nil
	}
	return errors.WrapWithCode(sshutil.ErrConnectionLost, errors.ErrSSH,
		fmt.Sprintf("Lost the connection to '%s'", w.hostName),
		"The network dropped or the machine running rr slept. Run 'rr doctor' to check the host.")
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
func connectWithin(timeout time.Duration) func(context.Context, string, config.Host) (*host.Connection, error) {
	return func(ctx context.Context, hostName string, h config.Host) (*host.Connection, error) {
		selector := host.NewSelector(map[string]config.Host{hostName: h})
		if timeout > 0 {
			selector.SetTimeout(timeout)
		}
		selector.SetContext(ctx)
		return selector.Select(hostName)
	}
}

// acquireLock takes the host's lock, so other rr processes can't use the host
// while its tasks run. If another run holds it, it waits until ctx ends or
// lock.timeout is over. The timeout doesn't count while other hosts of this
// run are at work. onWait is called once if it has to wait.
func (w *hostWorker) acquireLock(ctx context.Context, onWait func()) error {
	lockCfg := w.orchestrator.lockConfig()
	if !lockCfg.Enabled || w.conn.IsLocal {
		return nil
	}
	if err := w.hostLock.Release(); err != nil { // else we'd wait for ourselves
		return err
	}
	w.hostLock = nil

	var waiting time.Time
	opts := []lock.AcquireOption{
		lock.WithContext(ctx),
		lock.WithWaitFunc(func(wait lock.Wait) {
			waiting = time.Now()
			w.reportLockWait(wait)
			onWait()
		}),
		lock.WithWarnFunc(w.reportLockWarning),
		lock.WithSlowFunc(w.reportHostSlow),
		// While other hosts work, waiting on costs the run nothing, and this
		// host can still take over what's left.
		lock.WithPatience(func() bool { return w.orchestrator.othersAtWork(w.hostName) }),
		lock.WithExclusive(w.hold == holdWhole),
	}
	if w.hadLock {
		opts = append(opts, lock.WithReturn())
	}
	// Acquire lock with placeholder - UpdateCommand is called per-task with actual task name
	start := time.Now()
	hostLock, err := lock.Acquire(w.conn, lockCfg, "starting...", opts...)
	w.durations.AddLock(start, waiting)
	if err != nil {
		return err
	}
	hostLock.StartHeartbeat()
	w.hostLock, w.hadLock = hostLock, true
	w.orchestrator.setAtWork(w.hostName, true)
	w.recordLocalJobs(hostLock)
	return nil
}

// yieldLock lets runs of other directories that wait for the host have it,
// then takes it back, waiting until ctx ends. onWait is called once if any of
// them gets it. If the project's directory was synced meanwhile, the next task
// syncs and sets up again. yielded is false when it kept the lock as it was. Else
// it has one slot afterwards, which can be another one.
func (w *hostWorker) yieldLock(ctx context.Context, onWait func()) (yielded bool, err error) {
	lockCfg := w.orchestrator.lockConfig()
	start := time.Now()
	yielded, err = w.hostLock.Yield(ctx, lockCfg,
		lock.WithWaitFunc(func(wait lock.Wait) {
			w.reportYield(wait)
			onWait()
		}),
		lock.WithWarnFunc(w.reportLockWarning),
		lock.WithSlowFunc(w.reportHostSlow),
		lock.WithExclusive(w.hold == holdWhole),
	)
	if yielded {
		w.durations.Queue += time.Since(start)
	}
	if err != nil {
		return yielded, err
	}
	if !yielded || w.conn.InPlace() {
		return yielded, nil
	}
	marker, err := rrsync.MarkerStamp(w.conn)
	if stderrors.Is(err, sshutil.ErrNoAnswer) {
		return yielded, err
	}
	if err != nil || marker == "" || marker != w.marker {
		w.forgetSync()
	}
	return yielded, nil
}

// forgetSync makes the next task sync and set up again.
func (w *hostWorker) forgetSync() {
	w.synced, w.marker, w.setups = false, "", setupResults{}
}

// claimHost makes sure the host is still ours to use and puts names, the tasks
// that run there, in its lock, where 'rr monitor' and waiting runs see them. It
// fails when the connection died or another run took the lock over (ErrLock).
func (w *hostWorker) claimHost(names string) error {
	if err := w.checkConnection(); err != nil {
		return err
	}
	if w.hostLock == nil {
		return nil
	}
	err := w.hostLock.UpdateCommand(names)
	if errors.IsCode(err, errors.ErrLock) || errors.IsCode(err, errors.ErrSSH) {
		return err
	}
	return nil // failing to write the names leaves the lock ours
}

// release gives up the host's lock. Another run may use the directory from
// here on, so whatever runs next has to lock, sync and set up again. It
// reports failures and returns the cause if the host can't be used again.
func (w *hostWorker) release() error {
	w.forgetSync()
	w.orchestrator.setAtWork(w.hostName, false)
	err := w.hostLock.Release()
	if err == nil {
		w.hostLock = nil
		return nil
	}
	if stderrors.Is(err, sshutil.ErrNoAnswer) {
		w.hostLock = nil // the connection is closed, so there's no retry
		if !w.unavailable {
			w.reportLockWarning(fmt.Sprintf("Warning: couldn't release the lock on %s: %s. If it stays locked, run 'rr unlock %s' once it answers.",
				w.hostName, errorMessage(err), w.hostName))
		}
		return err
	}
	if w.conn.Alive() {
		w.reportLockWarning(fmt.Sprintf("Warning: couldn't release the lock on %s: %s", w.hostName, errorMessage(err)))
	}
	return nil
}

// close releases the lock and closes the connection.
func (w *hostWorker) close() {
	_ = w.release() // release reports the failure and this worker is done
	if w.conn != nil {
		_ = w.conn.Close() // nothing is left to do on it
		w.conn = nil
	}
}

// reportHostSlow names the host holding up a lock command.
func (w *hostWorker) reportHostSlow() {
	w.orchestrator.outputMgr.Warn(host.SlowMessage(w.hostName))
	if slow := w.orchestrator.config.OnHostSlow; slow != nil {
		slow(w.hostName)
	}
}

// reportLockWait says the host is locked by another run and takes no
// subtasks until it's free. No task shows it, since the worker has none.
func (w *hostWorker) reportLockWait(wait lock.Wait) {
	desc := "holder unknown"
	if holder := wait.Holder(); holder != nil {
		desc = holder.Describe()
	}
	w.orchestrator.outputMgr.Warn(fmt.Sprintf("%s is locked, waiting: %s", w.hostName, desc))
	if onWait := w.orchestrator.config.OnLockWait; onWait != nil {
		onWait(w.hostName, wait)
	}
}

// reportYield says other runs have the host now and this one goes on after
// them.
func (w *hostWorker) reportYield(wait lock.Wait) {
	msg := w.hostName + " goes to a waiting run first"
	if holder := wait.Holder(); holder != nil {
		msg += ": " + holder.Describe()
	}
	w.orchestrator.outputMgr.Warn(msg)
	if onYield := w.orchestrator.config.OnYield; onYield != nil {
		onYield(w.hostName, wait)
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
func (w *hostWorker) ensureSync(ctx context.Context) error {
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
	start := time.Now()
	err := rrsync.SyncWithOptions(ctx, w.conn, workDir, syncCfg, nil, w.syncOptions())
	w.durations.Sync += time.Since(start)
	if err != nil {
		return err
	}
	// An unreadable marker costs another sync after a yield. A host
	// that didn't answer can't run the task at all.
	marker, err := rrsync.MarkerStamp(w.conn)
	if stderrors.Is(err, sshutil.ErrNoAnswer) {
		return err
	}
	w.synced, w.marker = true, marker
	return nil
}

// syncOptions returns the caller's sync options for this host, with what the
// worker knows about its lock.
func (w *hostWorker) syncOptions() *rrsync.SyncOptions {
	var opts *rrsync.SyncOptions
	if w.orchestrator.config.SyncOptions != nil {
		opts = w.orchestrator.config.SyncOptions(w.hostName)
	}
	if opts == nil {
		opts = &rrsync.SyncOptions{}
	}
	opts.HoldsLock = w.hostLock != nil
	return opts
}

// ensureSetup runs the setup commands task needs, each once for as long as the
// host stays locked. They see slot, the one the task gets.
func (w *hostWorker) ensureSetup(ctx context.Context, task TaskInfo, slot rrexec.Slot) error {
	return w.setups.ensure(w.orchestrator.config.Setup, task, func(command string, env map[string]string) error {
		var stdout, stderr bytes.Buffer
		start := time.Now()
		exitCode, err := w.execCommand(ctx, w.fullCommand(command, env, w.remoteDir(), slot), &stdout, &stderr)
		w.durations.Setup += time.Since(start)
		return setupError(exitCode, err, stdout.String()+stderr.String())
	})
}

// remoteDir is the project's directory on the host, empty for none.
func (w *hostWorker) remoteDir() string {
	if w.host.Dir == "" {
		return ""
	}
	return config.ExpandRemote(w.host.Dir)
}

// fullCommand builds the remote command for this host: taskEnv merged with
// host and project defaults env, and host plus project setup commands, the
// same merge single tasks use, with the slot's variables set for all of it.
func (w *hostWorker) fullCommand(cmd string, taskEnv map[string]string, workDir string, slot rrexec.Slot) string {
	project := w.orchestrator.project()
	env := config.MergedTaskEnv(project, &w.host, taskEnv)
	setup := config.GetMergedSetupCommands(project, &w.host)
	return slot.Export(rrexec.BuildCommand(cmd, slot.Env(env), workDir, setup))
}

// resolveWorkDir returns the project root from the resolved config if available,
// or an empty string if not set. Callers should fall back to os.Getwd() when empty.
func resolveWorkDir(resolved *config.ResolvedConfig) string {
	if resolved != nil && resolved.ProjectRoot != "" {
		return resolved.ProjectRoot
	}
	return ""
}

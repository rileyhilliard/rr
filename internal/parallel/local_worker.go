package parallel

import (
	"bytes"
	"context"
	stderrors "errors"
	"os/exec"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	rrexec "github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/host"
)

// uncoordinated is the slot of a task that runs here without a lock. Nothing
// keeps other runs from having the same one.
var uncoordinated = rrexec.Slot{Index: 0, Count: 1}

// localWorker executes tasks locally without SSH.
type localWorker struct {
	orchestrator *Orchestrator
	setups       setupResults
	durations    PhaseDurations
}

// executeTask runs a single task locally.
func (w *localWorker) executeTask(ctx context.Context, task TaskInfo) TaskResult {
	result := TaskResult{
		TaskName:  task.Name,
		TaskIndex: task.Index,
		Command:   task.Command,
		Host:      host.LocalAlias,
		Slot:      uncoordinated,
		StartTime: time.Now(),
	}
	// Local tasks need no sync, only the setup command.
	w.orchestrator.outputMgr.TaskSyncing(task.Name, task.Index, host.LocalAlias)
	if err := w.ensureSetup(ctx, task); err != nil {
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
	log, closeLog := w.orchestrator.config.openLog(task)
	defer closeLog()
	output := newStreamWriter(w.orchestrator.outputMgr, task, false, log)
	cmd := w.command(w.orchestrator.config.Subdir.Enter(task.WorkDir, task.Command), task.Env)
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.Dir = task.WorkDir // empty runs it in the current directory

	result.Ran = true
	result.StartTime = time.Now()
	exitCode, err := rrexec.RunLocalCommand(execCtx, cmd)
	result.EndTime = time.Now()
	result.Output = output.finish()
	result.Duration = result.EndTime.Sub(result.StartTime)
	result.ExitCode = exitCode
	if err != nil {
		// Couldn't run, timed out, or cancelled (exit code from the stop).
		result.Error = stopError(ctx, task, err)
		if stderrors.Is(err, context.DeadlineExceeded) {
			result.ExitCode = config.TimeoutExitCode
			result.Error = w.orchestrator.config.timeoutError(task, err)
		} else if result.ExitCode <= 0 {
			result.ExitCode = 1
		}
	}
	return result
}

// ensureSetup runs the setup commands task needs, each once.
func (w *localWorker) ensureSetup(ctx context.Context, task TaskInfo) error {
	return w.setups.ensure(w.orchestrator.config.Setup, task, func(command string, env map[string]string) error {
		var output bytes.Buffer
		cmd := w.command(command, env)
		cmd.Stdout = &output
		cmd.Stderr = &output
		start := time.Now()
		exitCode, err := rrexec.RunLocalCommand(ctx, cmd)
		w.durations.Setup += time.Since(start)
		return setupError(exitCode, err, output.String())
	})
}

// command builds a local shell command with project defaults setup chained
// in front and taskEnv merged over defaults env, built the same way as a
// local single task (there is no host layer locally), and the slot's variables
// set for all of it. Run it with
// rrexec.RunLocalCommand, which stops it on cancel.
func (w *localWorker) command(script string, taskEnv map[string]string) *exec.Cmd {
	project := w.orchestrator.project()
	env := config.MergedTaskEnv(project, nil, taskEnv)
	setup := config.GetMergedSetupCommands(project, nil)
	return exec.Command("sh", "-c", uncoordinated.Export(rrexec.BuildCommand(script, uncoordinated.Env(env), "", setup)))
}

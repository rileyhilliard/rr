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
	cmd := w.command(w.orchestrator.config.Subdir.Enter(task.WorkDir, task.Command), task.Env)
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

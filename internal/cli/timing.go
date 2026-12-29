package cli

import (
	"context"
	"io"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/exec"
)

// commandComplete keeps exec_duration_s as the elapsed execution phase,
// including setup. The timing breakdown counts separate setup commands once.
func (w *WorkflowContext) commandComplete(exitCode int, execDuration time.Duration) {
	w.AddResultDetail("timing", w.durations.Seconds())
	w.Reporter.CommandComplete(exitCode, w.Conn.Name, time.Since(w.StartTime), execDuration, w.ResultDetails)
}

// executeTask runs setup under the same timeout and environment as the task.
// A step runs the setup text literally, without expanding argument placeholders.
func (w *WorkflowContext) executeTask(ctx context.Context, task config.TaskConfig, args []string, env map[string]string, dir string, stdout, stderr io.Writer, opts exec.TaskExecOptions) (*exec.TaskResult, error) {
	if task.Setup != "" {
		setup := config.TaskConfig{Steps: []config.TaskStep{{Run: task.Setup}}}
		setupOpts := opts
		setupOpts.StepHandler = nil
		start := time.Now()
		result, err := exec.ExecuteTask(ctx, w.Conn, &setup, nil, env, dir, stdout, stderr, &setupOpts)
		w.durations.Setup = time.Since(start)
		if err != nil || result.ExitCode != 0 {
			return &exec.TaskResult{ExitCode: result.ExitCode, FailedStep: -1, SetupFailed: true}, err
		}
		task.Setup = ""
	}

	start := time.Now()
	result, err := exec.ExecuteTask(ctx, w.Conn, &task, args, env, dir, stdout, stderr, &opts)
	w.durations.Exec = time.Since(start)
	return result, err
}

package exec

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
)

// TaskResult contains the result of a task execution.
type TaskResult struct {
	ExitCode    int          // Final exit code (0 if all steps passed)
	StepResults []StepResult // Results for each step (nil for single-command tasks)
	FailedStep  int          // Index of first failed step (-1 if none)
	SetupFailed bool         // The task's setup failed with ExitCode, so nothing else ran
}

// StepResult contains the result of a single step execution.
type StepResult struct {
	Name     string // Step name (or "run" for single-command tasks)
	ExitCode int    // Exit code from the step
	OnFail   string // The on_fail behavior for this step
}

// TaskExecOptions contains options for task execution.
type TaskExecOptions struct {
	// SetupCommands are prepended to each command (from host + project defaults).
	SetupCommands []string

	// StepHandler is called before and after each step in multi-step tasks.
	// If nil, steps run silently without progress output.
	StepHandler StepHandler

	// TTY runs each command with the terminal (--tty): a remote command on a
	// PTY with its own tty.Session, so the terminal is raw only while a step
	// runs; a bare local command with rr's stdin, stdout and stderr, which
	// leaves the stdout and stderr writers unused.
	TTY bool
}

// StepHandler receives callbacks during multi-step task execution.
type StepHandler interface {
	// OnStepStart is called before a step begins.
	// stepNum is 1-indexed, totalSteps is the total number of steps.
	OnStepStart(stepNum, totalSteps int, step config.TaskStep)

	// OnStepComplete is called after a step finishes.
	// duration is how long the step took, exitCode is the result.
	OnStepComplete(stepNum, totalSteps int, step config.TaskStep, duration time.Duration, exitCode int)
}

// ExecuteTask runs a task on the given connection.
// Handles both single-command tasks (Run field) and multi-step tasks (Steps field).
// When a command runs but can't finish normally, the error comes back with
// the result so far and whatever exit code the command reported (-1 when the
// connection dropped).
// The task's setup runs first, in the same directory and with the same env.
// Extra args replace {args} placeholders in single-command tasks, or are
// appended (shell-quoted) when the command is simple. Compound commands
// (pipes, &&, redirections) without a placeholder reject extra args, since a
// blind append would bind them to the wrong command.
func ExecuteTask(ctx context.Context, conn *host.Connection, task *config.TaskConfig, args []string, env map[string]string, workDir string, stdout, stderr io.Writer, opts *TaskExecOptions) (*TaskResult, error) {
	if task == nil {
		return nil, errors.New(errors.ErrExec,
			"No task provided",
			"This shouldn't happen - please report this bug!")
	}

	// Normalize options
	if opts == nil {
		opts = &TaskExecOptions{}
	}

	// Single-command task
	if task.Run != "" {
		cmd, err := ApplyTaskArgs(task.SingleRun(), args)
		if err != nil {
			return nil, err
		}
		if failed, err := runTaskSetup(ctx, conn, task, env, workDir, opts, stdout, stderr); failed != nil {
			return failed, err
		}
		exitCode, err := executeCommand(ctx, conn, cmd, env, workDir, opts, stdout, stderr)
		return &TaskResult{
			ExitCode:   exitCode,
			FailedStep: -1,
		}, err
	}

	// Multi-step task
	if len(task.Steps) == 0 {
		return nil, errors.New(errors.ErrExec,
			"This task doesn't have anything to run",
			"Add a 'run' command or 'steps' to your task config.")
	}

	if failed, err := runTaskSetup(ctx, conn, task, env, workDir, opts, stdout, stderr); failed != nil {
		return failed, err
	}
	return executeSteps(ctx, conn, task.Steps, env, workDir, opts, stdout, stderr)
}

// runTaskSetup runs the task's setup command, if it has one. It returns the
// task's result when the setup failed, and nil when the task can go on.
func runTaskSetup(ctx context.Context, conn *host.Connection, task *config.TaskConfig, env map[string]string, workDir string, opts *TaskExecOptions, stdout, stderr io.Writer) (*TaskResult, error) {
	if task.Setup == "" {
		return nil, nil
	}
	exitCode, err := executeCommand(ctx, conn, task.Setup, env, workDir, opts, stdout, stderr)
	if err == nil && exitCode == 0 {
		return nil, nil
	}
	return &TaskResult{ExitCode: exitCode, FailedStep: -1, SetupFailed: true}, err
}

// ApplyTaskArgs merges extra CLI args into a task's run command.
// Placeholders ({args} / {args:-default}) are substituted with shell-quoted
// args wherever they appear. Without a placeholder, args are appended
// (shell-quoted) only when the command is simple; compound commands error
// because appended args would bind to the last command in the pipeline.
func ApplyTaskArgs(run string, args []string) (string, error) {
	cmd, hadPlaceholder := config.ExpandArgs(run, args)
	if hadPlaceholder || len(args) == 0 {
		return cmd, nil
	}
	if util.IsCompoundCommand(run) {
		return "", errors.New(errors.ErrConfig,
			"This task is a compound command (pipes, &&, or redirections), so extra arguments would land on the last command in the pipeline instead of the one you mean",
			"Add an {args} placeholder where the arguments belong, e.g.: pytest {args:-.} -n 4 | grep ...")
	}
	return cmd + " " + util.ShellQuoteJoin(args), nil
}

// executeSteps runs multiple steps in sequence.
func executeSteps(ctx context.Context, conn *host.Connection, steps []config.TaskStep, env map[string]string, workDir string, opts *TaskExecOptions, stdout, stderr io.Writer) (*TaskResult, error) {
	result := &TaskResult{
		StepResults: make([]StepResult, 0, len(steps)),
		FailedStep:  -1,
	}

	totalSteps := len(steps)

	for i, step := range steps {
		// Check for cancellation between steps
		select {
		case <-ctx.Done():
			return result, errors.WrapWithCode(ctx.Err(), errors.ErrExec,
				"task execution canceled",
				"The task was interrupted (e.g. Ctrl+C).")
		default:
		}

		stepNum := i + 1
		stepResult := StepResult{
			Name:   step.Name,
			OnFail: config.GetStepOnFail(step),
		}

		if step.Name == "" {
			stepResult.Name = fmt.Sprintf("step %d", stepNum)
		}

		// Notify handler that step is starting
		if opts.StepHandler != nil {
			opts.StepHandler.OnStepStart(stepNum, totalSteps, step)
		}

		stepStart := time.Now()
		exitCode, err := executeCommand(ctx, conn, step.Run, env, workDir, opts, stdout, stderr)
		stepDuration := time.Since(stepStart)

		if err != nil {
			stepResult.ExitCode = exitCode
			result.StepResults = append(result.StepResults, stepResult)
			result.FailedStep = i
			result.ExitCode = exitCode
			if opts.StepHandler != nil {
				opts.StepHandler.OnStepComplete(stepNum, totalSteps, step, stepDuration, exitCode)
			}
			return result, err
		}

		stepResult.ExitCode = exitCode
		result.StepResults = append(result.StepResults, stepResult)

		// Notify handler that step completed
		if opts.StepHandler != nil {
			opts.StepHandler.OnStepComplete(stepNum, totalSteps, step, stepDuration, exitCode)
		}

		if exitCode != 0 {
			if result.FailedStep == -1 {
				result.FailedStep = i
			}
			result.ExitCode = exitCode

			// Check on_fail behavior
			if stepResult.OnFail == config.OnFailStop {
				// Stop execution
				return result, nil
			}
			// Continue to next step
		}
	}

	return result, nil
}

// executeCommand runs a single command on the connection. Remote commands cd
// into workDir first; local ones run in the current directory. With
// opts.TTY, stdout gets a remote PTY's merged output and stderr is unused.
func executeCommand(ctx context.Context, conn *host.Connection, cmd string, env map[string]string, workDir string, opts *TaskExecOptions, stdout, stderr io.Writer) (int, error) {
	if conn.IsLocal {
		localCmd := BuildCommand(cmd, env, "", opts.SetupCommands)
		if opts.TTY {
			return ExecuteLocalTTYContext(ctx, localCmd, "")
		}
		return ExecuteLocalContext(ctx, localCmd, "", stdout, stderr)
	}

	fullCmd := BuildCommand(cmd, env, config.ExpandRemote(workDir), opts.SetupCommands)
	if opts.TTY {
		return ExecuteTTY(ctx, conn.Client, fullCmd, stdout)
	}
	return conn.Client.ExecStreamContext(ctx, fullCmd, stdout, stderr)
}

// BuildCommand builds the shell command a task runs, local or remote, single
// or parallel. The parts run in order, each gated on the one before by &&:
// cd into workDir (skipped when empty), each setup command, one export per
// env key, then cmd. If any part fails, nothing after it runs and the
// command exits non-zero.
//
// Setup commands and cmd are user shell text, so each sits in its own brace
// group: operators inside it (||, ;, &) stay confined to that part instead
// of binding to the chain.
//
// Env keys are exported in sorted order, one export each, so a value can
// reference setup's variables or an earlier key. Values are double-quoted
// with util.ShellDoubleQuote, so the shell expands $VAR references in them
// (e.g. PATH: "$HOME/.local/bin:$PATH") while quotes and backticks stay
// literal, except inside a $(...), which runs as written.
//
// The chain follows zshInterruptTrap.
func BuildCommand(cmd string, env map[string]string, workDir string, setupCommands []string) string {
	var parts []string
	if workDir != "" {
		parts = append(parts, "cd "+util.ShellQuotePreserveTilde(workDir))
	}
	for _, setup := range setupCommands {
		parts = append(parts, ShellGroup(setup))
	}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		parts = append(parts, fmt.Sprintf("export %s=%s", k, util.ShellDoubleQuote(env[k])))
	}
	parts = append(parts, ShellGroup(cmd))

	return zshInterruptTrap + strings.Join(parts, " && ")
}

// zshInterruptTrap makes zsh wait for the whole command when it's interrupted.
// Without a trap, zsh exits as soon as the last process of a pipeline dies, so
// in `pytest 2>&1 | tee log` rr took the command to be done and killed pytest
// during its teardown. Other shells wait, and may run what follows the command,
// so they get no trap. Neither does a terminal (--tty), where a program can
// handle Ctrl+C and carry on.
//
// It has to be harmless in every login shell. emulate is a zsh builtin, and
// looking for it works where $ZSH_VERSION doesn't: that's an error in `bash -u`
// when unset, and fish can't parse the ${ZSH_VERSION-} that avoids it. || true
// is for `bash -e`.
const zshInterruptTrap = `command -v emulate >/dev/null 2>&1 && [ ! -t 0 ] && trap 'exit 130' INT || true; `

// ShellGroup wraps user shell text in a brace group so it acts as a single
// command in an && chain. The } goes on its own line because a closing
// brace after a comment, a trailing &, or text without a final ; would not
// be read as the end of the group.
func ShellGroup(s string) string {
	return "{ " + s + "\n}"
}

// ExecuteLocalTask is a convenience function for local task execution.
// Uses the current working directory and standard output.
func ExecuteLocalTask(task *config.TaskConfig, env map[string]string) (*TaskResult, error) {
	workDir, err := os.Getwd()
	if err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrExec,
			"Couldn't figure out the current directory",
			"Check that the directory still exists and you have access.")
	}

	// Create a local connection
	conn := &host.Connection{
		Name:    "local",
		Alias:   "local",
		IsLocal: true,
	}

	return ExecuteTask(context.Background(), conn, task, nil, env, workDir, os.Stdout, os.Stderr, nil)
}

// DefaultShell is used when no shell is configured.
// Falls back to /bin/bash if $SHELL is unset.
const DefaultShell = "${SHELL:-/bin/bash}"

// rcSourceCommand sources the appropriate shell rc file if it exists.
// SSH non-interactive sessions don't source .bashrc/.zshrc, so we explicitly source them.
// This ensures PATH modifications from tools like nvm, bun, pyenv, etc. are available.
// The trailing semicolon ensures this is always a successful command that can be followed by &&.
const rcSourceCommand = `[ -f ~/.bashrc ] && . ~/.bashrc || true; [ -f ~/.zshrc ] && . ~/.zshrc || true;`

// posixShell reports whether shell (a path, as in $SHELL) is unset or a shell
// that runs the sh syntax BuildRemoteCommand produces.
func posixShell(shell string) bool {
	switch filepath.Base(shell) {
	case ".", "sh", "bash", "zsh", "dash", "ksh":
		return true
	}
	return false
}

// BuildRemoteCommand builds the command `rr run` sends to a host: rc files
// sourced (except on a local host, which already runs in the user's session
// environment), then the host's setup commands, a cd into the host dir, and cmd,
// chained with && and wrapped in the host's shell. Setup commands and cmd are
// user shell text, so each sits in its own brace group, as in BuildCommand:
// a ; or || inside one can't run the rest of the command after a failed
// setup or cd.
func BuildRemoteCommand(cmd string, host *config.Host) string {
	var parts []string

	for _, setup := range host.SetupCommands {
		parts = append(parts, ShellGroup(setup))
	}

	// Add cd to working directory
	if host.Dir != "" {
		dir := config.ExpandRemote(host.Dir)
		parts = append(parts, fmt.Sprintf("cd %s", util.ShellQuotePreserveTilde(dir)))
	}

	parts = append(parts, ShellGroup(cmd))

	// Join all parts with &&
	cmdChain := strings.Join(parts, " && ")

	// Prepend rc sourcing to get PATH setup from tools like nvm, bun, pyenv, etc.
	// SSH non-interactive sessions skip .bashrc/.zshrc, so we do it explicitly.
	// The rc source command ends with semicolons and || true, so it's safe to concatenate.
	// A local host skips this: rr's environment already has the session's
	// setup, and re-sourcing would undo an activated venv or `nvm use`.
	fullCmd := zshInterruptTrap + cmdChain
	if !host.Local {
		fullCmd = zshInterruptTrap + rcSourceCommand + " " + cmdChain
	}

	// Wrap in shell (use default login shell if not configured)
	shell := host.Shell
	if shell == "" {
		shell = DefaultShell
		// A local host runs under the user's own $SHELL, which may be one
		// (fish, nu) that can't run this sh syntax.
		if host.Local && !posixShell(os.Getenv("SHELL")) {
			shell = "/bin/bash"
		}
	}

	// Escape special characters so they're evaluated inside the shell -c, not by the outer shell.
	// Without this, $PATH in setup_commands would be expanded before rc files are sourced,
	// resulting in the minimal PATH instead of the user's configured PATH.
	escapedCmd := fullCmd
	escapedCmd = strings.ReplaceAll(escapedCmd, "\\", "\\\\") // Escape backslashes first
	escapedCmd = strings.ReplaceAll(escapedCmd, "\"", "\\\"") // Escape double quotes
	escapedCmd = strings.ReplaceAll(escapedCmd, "$", "\\$")   // Escape $ to prevent variable expansion
	escapedCmd = strings.ReplaceAll(escapedCmd, "`", "\\`")   // Escape backticks to prevent command substitution

	// Shell format is "bash -c" or custom - we append the quoted command.
	// Using manual "%s" instead of %q because we've already escaped the string properly.
	return fmt.Sprintf("%s -c \"%s\"", shell, escapedCmd) //nolint:gocritic // Manual escaping required
}

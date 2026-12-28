package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/output"
	"github.com/rileyhilliard/rr/internal/output/formatters"
	"github.com/rileyhilliard/rr/internal/parallel"
	"github.com/rileyhilliard/rr/internal/parallel/logs"
	"github.com/rileyhilliard/rr/internal/ui"
	"github.com/rileyhilliard/rr/internal/util"
)

// RunOptions holds options for the run command.
type RunOptions struct {
	Command          string
	Host             string        // Preferred host name
	Tag              string        // Filter hosts by tag
	ProbeTimeout     time.Duration // Override SSH probe timeout (0 means use config default)
	SkipSync         bool          // If true, skip sync phase (used by exec)
	SkipLock         bool          // If true, skip locking
	SkipRequirements bool          // If true, skip requirement checks
	DryRun           bool          // If true, show what would be done without doing it
	WorkingDir       string        // Override local working directory
	RemoteCWD        string        // Subdirectory to cd into on remote before running (relative to host.Dir)
	Quiet            bool          // If true, minimize output (no individual connection attempts)
	Local            bool          // If true, force local execution (skip remote hosts)
	Pull             []string      // Patterns to pull from remote after command completes
	PullDest         string        // Destination directory for pulled files
	Tail             int           // Print the last N lines of the run log after completion
	LogName          string        // Run log directory prefix (defaults to "run")
	TTY              bool          // Give the command a terminal (--tty)
}

// Run syncs files and executes a command on the remote host.
// This is the main workflow that ties together all subsystems.
func Run(opts RunOptions) (int, error) {
	// Setup common workflow phases (config, connect, sync, lock)
	wf, err := SetupWorkflow(WorkflowOptions{
		Host:             opts.Host,
		Tag:              opts.Tag,
		ProbeTimeout:     opts.ProbeTimeout,
		SkipSync:         opts.SkipSync,
		SkipLock:         opts.SkipLock,
		SkipRequirements: opts.SkipRequirements,
		WorkingDir:       opts.WorkingDir,
		Quiet:            opts.Quiet,
		Local:            opts.Local,
		Command:          opts.Command,
		TTY:              opts.TTY,
	})
	if err != nil {
		return 1, err
	}
	defer wf.Close()

	// Phase 4: Execute command
	wf.Reporter.Divider()
	wf.Reporter.CommandPrompt(opts.Command)
	if PrettyMode() {
		fmt.Println()
	}

	// Set up output streaming - in structured mode, pass raw stdout/stderr
	streamHandler := output.NewStreamHandler(os.Stdout, os.Stderr)
	if PrettyMode() {
		streamHandler.SetFormatter(output.NewGenericFormatter())
	}

	// Tee raw output into a per-run log file (best-effort).
	logName := opts.LogName
	if logName == "" {
		logName = "run"
	}
	logPath, ttyOutput, closeLog := runOutput(wf, opts.TTY, logName, opts.Tail, streamHandler)
	defer closeLog()

	execStart := time.Now()
	var exitCode int
	remoteProjectDir := ""

	if wf.Conn.IsLocal {
		// Validate here rather than in localRunDir: an escaping --cwd must fail
		// the run the same way it does remotely, not quietly fall back.
		offset, offsetErr := validatedRunOffset(wf, opts)
		if offsetErr != nil {
			wf.Reporter.PhaseFailed("exec", offsetErr)
			return 1, offsetErr
		}
		// Report the offset here too: a local (or fallback) run applies the same
		// subdirectory, and a consumer can't tell which directory was used
		// otherwise. Only for an inferred offset, though - reportAutoCWD's
		// reason is "matched_invocation_dir", which would be a false claim for
		// a directory the user named with --cwd.
		if offset != "" && opts.RemoteCWD == "" {
			reportAutoCWD(wf, offset)
		}
		// Run in the directory just validated rather than recomputing it:
		// localRunDir re-stats and degrades to the project root, so a second
		// computation could silently discard an explicit --cwd that passed
		// validation a moment ago.
		exitCode, err = runLocal(wf.Context(), opts.TTY, opts.Command, offsetRunDir(wf, offset), streamHandler)
	} else {
		remoteProjectDir = config.ExpandRemote(wf.Conn.Host.Dir)
		fullCmd, cmdErr := buildRemoteRunCommand(wf, opts, remoteProjectDir)
		if cmdErr != nil {
			return 1, cmdErr
		}
		exitCode, err = runRemote(wf.Context(), wf.Conn.Client, opts.TTY, fullCmd, ttyOutput, streamHandler)
	}
	execDuration := time.Since(execStart)
	streamHandler.Flush()

	// Before any return below: a cancelled run drops err, and a failed one
	// reports only its first structured error, so the stty advice would be
	// lost either way.
	warnTerminalRestore(err, wf.Context().Err() != nil)

	if wf.Context().Err() != nil {
		return 130, nil
	}

	if err != nil {
		if err := wf.lostConnectionAsResult(err); err != nil {
			return 1, err
		}
	}

	// Phase 5: Pull files (if requested) and release the lock early
	pullItems := make([]config.PullItem, len(opts.Pull))
	for i, p := range opts.Pull {
		pullItems[i] = config.PullItem{Src: p}
	}
	if wf.pullThenRelease(pullItems, opts.PullDest) {
		return 130, nil
	}

	// Post-failure hint: detect local-machine assumptions (paths that only
	// exist here, git commands against the synced snapshot). The hints read
	// stderr, which a --tty run doesn't have: with it empty, a 127 would
	// blame the command's first word.
	failureHint := ""
	if exitCode != 0 && !opts.TTY {
		stderr := streamHandler.GetStderrCapture()
		if !wf.Conn.InPlace() {
			failureHint = buildFailureHint(opts.Command, stderr, wf.WorkDir, remoteProjectDir, wf.Conn.Name)
		}
		// A relative path that resolves from the caller's directory but not
		// from wherever the command ran is rr's own doing - it moved the cwd.
		// Both candidates are on this machine, so the check is local either
		// way, and it applies equally to an explicit --cwd.
		if failureHint == "" {
			failureHint = buildRelativePathHint(stderr, wf.WorkDir, wf.SubdirOffset, effectiveRunOffset(wf, opts))
		}
		// A bare local run ran the command alone, with no setup to blame.
		if failureHint == "" && !wf.Conn.IsLocal {
			failureHint = buildSetupFileHint(stderr, config.GetMergedSetupCommands(wf.Resolved.Project, &wf.Conn.Host), wf.Conn.Name)
		}
		if failureHint != "" {
			wf.AddResultDetail("hint", failureHint)
		}
	}

	// Record test summary/failures from the run log and note broken pipes.
	outcome := attachRunOutcome(wf, opts.Command, logPath, exitCode)
	if streamHandler.BrokenPipe() {
		wf.AddResultDetail("broken_pipe", true)
	}

	// In structured mode, emit result and return - no decorations
	if !PrettyMode() {
		wf.Reporter.CommandComplete(exitCode, wf.Conn.Name, time.Since(wf.StartTime), execDuration, wf.ResultDetails)
		printLogTail(logPath, opts.Tail)
		return exitCode, nil
	}

	// Pretty mode: check for failures, test summaries, etc. Not for --tty:
	// missing-tool detection reads stderr, which a PTY merges into stdout.
	failureExplained := false
	if !opts.TTY {
		var retry bool
		failureExplained, retry = explainRunFailure(wf, opts, streamHandler, outcome, exitCode, execDuration)
		if retry {
			wf.Close()
			return Run(opts)
		}
	}

	wf.PhaseDisplay.ThinDivider()
	renderFinalStatus(wf.PhaseDisplay, exitCode, time.Since(wf.StartTime), execDuration, wf.Conn.Name)
	repeatFallbackWarning(wf.ResultDetails)
	warnNoTests(wf.ResultDetails)

	if failureHint != "" {
		fmt.Printf("\n%s\n", lipgloss.NewStyle().Foreground(ui.ColorMuted).Render(failureHint))
	} else if exitCode != 0 && !failureExplained {
		renderFailureHelp(exitCode, opts.Command, wf.Conn.Name, wf.Conn.InPlace())
	}

	printLogTail(logPath, opts.Tail)

	return exitCode, nil
}

// explainRunFailure renders pretty-mode failure explanations: missing-tool
// detection (with optional auto-fix) and the parsed test failure block.
// Returns whether the failure was explained and whether the caller should
// retry the whole run after a successful tool fix.
func explainRunFailure(wf *WorkflowContext, opts RunOptions, streamHandler *output.StreamHandler, outcome formatters.Outcome, exitCode int, execDuration time.Duration) (explained, retry bool) {
	if exitCode == 0 {
		return false, false
	}

	var sshClient exec.SSHExecer
	if !wf.Conn.InPlace() && wf.Conn.Client != nil {
		sshClient = wf.Conn.Client
	}

	missingTool := exec.DetectMissingTool(opts.Command, streamHandler.GetStderrCapture(), exitCode, sshClient, wf.Conn.Name)
	if missingTool != nil {
		fmt.Println()
		fmt.Printf("%s %s\n\n", ui.SymbolFail, missingTool.Error())
		fmt.Println(missingTool.Suggestion)

		if !wf.Conn.InPlace() && wf.Conn.Client != nil {
			configPath, _ := config.Find(Config())
			if configPath != "" {
				fixResult, _ := HandleMissingTool(missingTool, wf.Conn.Client, configPath)
				if fixResult != nil && fixResult.ShouldRetry {
					wf.PhaseDisplay.ThinDivider()
					renderFinalStatus(wf.PhaseDisplay, exitCode, time.Since(wf.StartTime), execDuration, wf.Conn.Name)
					return true, true
				}
			}
		}
		return true, false
	}

	return renderOutcomeFailures(outcome, exitCode), false
}

// buildRemoteRunCommand prepares a command for remote execution: local path
// rewriting, foreign-path checks, project setup prepends, and --cwd handling.
func buildRemoteRunCommand(wf *WorkflowContext, opts RunOptions, remoteProjectDir string) (string, error) {
	cmd := opts.Command

	// Rewrite local absolute paths to their remote equivalents so commands
	// authored against the local checkout work on the mirror. A local host
	// runs in the checkout itself, so its paths are already right.
	if config.ResolveRewritePaths(wf.Resolved) && !wf.Conn.InPlace() {
		rewritten, n := RewriteLocalPaths(cmd, wf.WorkDir, remoteProjectDir)
		if n > 0 {
			cmd = rewritten
			reportPathRewrites(wf, n, wf.WorkDir, remoteProjectDir)
		}
		if err := checkForeignPaths(wf, cmd, remoteProjectDir); err != nil {
			return "", err
		}
	}

	// Group the command before anything is prefixed to it, so a ; or ||
	// inside it can't run part of it after a failed setup or cd.
	cmd = exec.ShellGroup(cmd)

	// --cwd prepends a cd into a subdirectory of the remote project root.
	// Reject paths that escape the project root via ../ traversal.
	if opts.RemoteCWD != "" {
		resolved := path.Join(remoteProjectDir, opts.RemoteCWD)
		if !strings.HasPrefix(resolved+"/", remoteProjectDir+"/") {
			return "", errors.New(errors.ErrConfig,
				fmt.Sprintf("--cwd '%s' escapes the remote project root", opts.RemoteCWD),
				"use a path relative to the project root without '..' components")
		}
		cmd = cdOrFail(resolved, cmd)
	} else if offset := autoSubdirOffset(wf); offset != "" {
		// No explicit --cwd: mirror the caller's subdirectory so relative paths
		// in the command mean what they meant locally. rr executes at the
		// project root, which silently changes every relative path otherwise.
		resolved := path.Join(remoteProjectDir, offset)
		// Same guard the explicit --cwd branch applies. subdirOffset already
		// rejects ".." escapes, but two paths reach this cd and only validating
		// one of them is how the next refactor introduces a hole.
		if !strings.HasPrefix(resolved+"/", remoteProjectDir+"/") {
			return "", errors.New(errors.ErrConfig,
				fmt.Sprintf("subdirectory '%s' escapes the remote project root", offset),
				"run rr from inside the project, or pass --cwd with a path under the project root")
		}
		cmd = cdOrWarn(resolved, offset, cmd)
		reportAutoCWD(wf, offset)
	}

	// defaults.setup goes before the cd into a subdirectory: it runs at the
	// project root, as for tasks, so a setup command like
	// `. ./scripts/env.sh` finds its file wherever rr was run from.
	if len(wf.Resolved.Project.Defaults.Setup) > 0 {
		setup := make([]string, 0, len(wf.Resolved.Project.Defaults.Setup))
		for _, s := range wf.Resolved.Project.Defaults.Setup {
			setup = append(setup, exec.ShellGroup(s))
		}
		cmd = strings.Join(setup, " && ") + " && " + cmd
	}

	return exec.BuildRemoteCommand(cmd, &wf.Conn.Host), nil
}

// cdOrFail prefixes cmd with a cd into dir for an explicit --cwd: when dir
// isn't there, cmd doesn't run. cmd must already be grouped (exec.ShellGroup).
func cdOrFail(dir, cmd string) string {
	return fmt.Sprintf("cd %s && %s", util.ShellQuotePreserveTilde(dir), cmd)
}

// cdOrWarn prefixes cmd with a soft cd into dir, the caller's subdirectory
// offset on the remote. The offset may not exist there (excluded from sync),
// and it's implicit, so it must never turn a working command into a failure.
// Braces keep the fallback confined to this cd. The fallback warns on stderr:
// the output of a command run at the root otherwise looks like a normal run in
// the subdirectory. cmd must already be grouped (exec.ShellGroup).
func cdOrWarn(dir, offset, cmd string) string {
	warning := util.ShellQuote(fmt.Sprintf(
		"rr: warning: %s/ isn't on the remote (excluded from sync?), so this ran at the project root", offset))
	return fmt.Sprintf("{ cd %s 2>/dev/null || echo %s >&2; } && %s", util.ShellQuotePreserveTilde(dir), warning, cmd)
}

// autoSubdirOffset returns the caller's subdirectory offset to apply to an
// ad-hoc remote command, or "" when none should apply.
//
// Named tasks never reach here - they declare their own directories
// (docs/configuration.md shows "run: cd backend && pytest"), so an offset would
// double up, and their args are already rewritten relative to the project root.
//
// The offset may not exist remotely (e.g. invoked from inside node_modules/,
// which sync excludes); the soft cd at the call site absorbs that rather than
// re-deriving rsync's exclude semantics here.
func autoSubdirOffset(wf *WorkflowContext) string {
	return wf.SubdirOffset
}

// localRunDir picks the working directory for a local (--local or fallback) run.
//
// It applies the same subdirectory offset as the remote path, so a command means
// the same thing either way. Without this, `local_fallback` would make identical
// invocations behave differently depending on whether a host happened to answer.
// Falls back to the project root when the offset doesn't resolve.
func localRunDir(wf *WorkflowContext, opts RunOptions) string {
	return offsetRunDir(wf, effectiveRunOffset(wf, opts))
}

// offsetRunDir resolves an already-computed offset to an absolute directory.
// Callers that have validated an offset use this instead of localRunDir so the
// directory is derived once - re-deriving it re-stats the path and can degrade
// to the project root, discarding an explicit --cwd that already passed.
func offsetRunDir(wf *WorkflowContext, offset string) string {
	if offset == "" {
		return wf.WorkDir
	}
	return filepath.Join(wf.WorkDir, filepath.FromSlash(offset))
}

// effectiveRunOffset returns the project-root-relative directory the command
// runs in: an explicit --cwd wins over the caller's subdirectory. Returns ""
// when neither applies or the directory doesn't exist locally, matching the
// soft cd's fallback to the project root.
func effectiveRunOffset(wf *WorkflowContext, opts RunOptions) string {
	offset, err := validatedRunOffset(wf, opts)
	if err != nil {
		return ""
	}
	return offset
}

// validatedRunOffset is effectiveRunOffset with the traversal check surfaced,
// so the local path can reject an escaping --cwd instead of silently running
// outside the project. Same guard the remote path applies in
// buildRemoteRunCommand - an identical invocation must not be an error on one
// and a silent escape on the other.
func validatedRunOffset(wf *WorkflowContext, opts RunOptions) (string, error) {
	offset := opts.RemoteCWD
	explicit := offset != ""
	if !explicit {
		offset = autoSubdirOffset(wf)
	}
	if offset == "" {
		return "", nil
	}

	dir := filepath.Join(wf.WorkDir, filepath.FromSlash(offset))
	sep := string(filepath.Separator)
	if !strings.HasPrefix(dir+sep, wf.WorkDir+sep) {
		if explicit {
			return "", errors.New(errors.ErrConfig,
				fmt.Sprintf("--cwd '%s' escapes the project root", opts.RemoteCWD),
				"use a path relative to the project root without '..' components")
		}
		return "", nil
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		// Explicit --cwd is a direct request: the remote path emits a hard
		// `cd X && cmd`, so a missing directory fails there. Silently running
		// at the root here would ignore the flag and report success.
		if explicit {
			return "", errors.New(errors.ErrConfig,
				fmt.Sprintf("--cwd '%s' doesn't exist in the project", opts.RemoteCWD),
				"check the path, or omit --cwd to run at the project root")
		}
		// An implicit offset is rr's inference, not the user's instruction, so
		// it falls back to the root instead - matching the remote soft cd.
		return "", nil
	}
	return offset, nil
}

// reportAutoCWD records the implicit working directory so the behavior is
// visible rather than magic, mirroring how path rewrites are reported.
func reportAutoCWD(wf *WorkflowContext, offset string) {
	wf.AddResultDetail("remote_cwd", offset)
	if PrettyMode() {
		return
	}
	WritePhaseEvent(PhaseEvent{
		Type:   "phase",
		Phase:  "exec",
		Status: "info",
		Details: map[string]interface{}{
			"remote_cwd": offset,
			"reason":     "matched_invocation_dir",
		},
	})
}

// renderFinalStatus displays the final execution status line.
func renderFinalStatus(_ *ui.PhaseDisplay, exitCode int, totalTime, execTime time.Duration, host string) {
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

	// Summary line: [symbol] Completed on [host] in [time]
	if exitCode == 0 {
		fmt.Printf("%s Completed on %s %s\n",
			symbolStyle.Render(symbol),
			host,
			mutedStyle.Render(fmt.Sprintf("(%.1fs total, %.1fs exec)",
				totalTime.Seconds(), execTime.Seconds())),
		)
	} else {
		fmt.Printf("%s Failed on %s with exit code %d %s\n",
			symbolStyle.Render(symbol),
			host,
			exitCode,
			mutedStyle.Render(fmt.Sprintf("(%.1fs)", totalTime.Seconds())),
		)
	}
}

// renderFailureHelp displays contextual help for command failures.
// This is shown when the failure wasn't already explained (e.g., missing tool).
// inPlace is true for a run on this machine (a local host or a bare local
// run), which has no SSH to suggest.
func renderFailureHelp(exitCode int, command, host string, inPlace bool) {
	mutedStyle := lipgloss.NewStyle().Foreground(ui.ColorMuted)

	var hint string
	switch exitCode {
	case 1:
		hint = "General error. Check command output above for details."
	case 2:
		hint = "Misuse or command failed. Check if a dependency is missing or command syntax is wrong."
	case 126:
		hint = "Command found but not executable. Check file permissions on the host."
	case 127:
		hint = "Command not found. The tool may not be installed or not in PATH."
	case 128:
		hint = "Invalid exit argument. The command may have a bug."
	case 130:
		hint = "Interrupted by Ctrl+C."
	case 137:
		hint = "Killed (likely OOM). The host may have run out of memory."
	case 139:
		hint = "Segmentation fault. The command crashed."
	case 143:
		hint = "Terminated by SIGTERM."
	default:
		if exitCode > 128 && exitCode < 165 {
			signal := exitCode - 128
			hint = fmt.Sprintf("Killed by signal %d.", signal)
		}
	}

	if hint != "" {
		fmt.Printf("\n%s\n", mutedStyle.Render(hint))
	}

	// Always show recovery suggestions for non-trivial failures
	if exitCode != 130 && exitCode != 143 { // Skip for user interrupts
		fmt.Printf("\n%s\n", mutedStyle.Render("Troubleshooting:"))
		if !inPlace {
			fmt.Printf("%s\n", mutedStyle.Render(fmt.Sprintf("  - Run the command directly: ssh %s %q", host, command)))
		}
		if inPlace {
			fmt.Printf("%s\n", mutedStyle.Render("  - Check the command output above and your local environment"))
		} else {
			fmt.Printf("%s\n", mutedStyle.Render("  - Check remote logs or environment"))
		}
		fmt.Printf("%s\n", mutedStyle.Render("  - Run 'rr doctor' to verify configuration"))
	}
}

// mapProbeErrorToStatus converts a probe error to a ConnectionStatus for display.
func mapProbeErrorToStatus(err error) ui.ConnectionStatus {
	if err == nil {
		return ui.StatusSuccess
	}

	// Check if it's a ProbeError with a specific reason
	if probeErr, ok := err.(*host.ProbeError); ok {
		switch probeErr.Reason {
		case host.ProbeFailTimeout:
			return ui.StatusTimeout
		case host.ProbeFailRefused:
			return ui.StatusRefused
		case host.ProbeFailUnreachable:
			return ui.StatusUnreachable
		case host.ProbeFailAuth:
			return ui.StatusAuthFailed
		default:
			return ui.StatusFailed
		}
	}

	return ui.StatusFailed
}

// runCmdFlags carries the cobra flag values for run/exec into the shared
// command implementation.
type runCmdFlags struct {
	Verb             string // "run" or "exec" - used in messages and validation
	Host             string
	Tag              string
	ProbeTimeout     string
	Local            bool
	SkipRequirements bool
	SkipSync         bool // exec: don't sync before running
	Repeat           int
	Pull             []string
	PullDest         string
	RemoteCWD        string
	Tail             int
	TTY              bool
}

// runCommand is the shared implementation behind 'rr run' and 'rr exec'.
func runCommand(args []string, f runCmdFlags) error {
	if len(args) == 0 {
		return errors.New(errors.ErrExec,
			"What should I run?",
			fmt.Sprintf("Usage: rr %s <command>  (e.g., rr %s \"make test\")", f.Verb, f.Verb))
	}

	if err := validateLeadingArg(args, f.Verb); err != nil {
		return err
	}

	probeTimeout, err := ParseProbeTimeout(f.ProbeTimeout)
	if err != nil {
		return err
	}

	if f.TTY {
		req := currentTTYRequest()
		req.repeat = f.Repeat
		if err := checkTTYRequest(req); err != nil {
			return err
		}
	}

	if err := checkRepeatFlags(f); err != nil {
		return err
	}

	// Join all args as the command (handles "rr run make test")
	cmd := strings.Join(args, " ")

	// If --repeat is specified, use parallel execution
	if f.Repeat > 1 {
		exitCode, err := runRepeated(cmd, f.Repeat, f.Host, f.Tag, f.Local, f.RemoteCWD)
		if err != nil {
			return err
		}
		if exitCode != 0 {
			return errors.NewExitError(exitCode)
		}
		return nil
	}

	exitCode, err := Run(RunOptions{
		Command:          cmd,
		Host:             f.Host,
		Tag:              f.Tag,
		ProbeTimeout:     probeTimeout,
		SkipSync:         f.SkipSync,
		SkipRequirements: f.SkipRequirements,
		Quiet:            Quiet(),
		Local:            f.Local,
		Pull:             f.Pull,
		PullDest:         f.PullDest,
		RemoteCWD:        f.RemoteCWD,
		Tail:             f.Tail,
		LogName:          f.Verb,
		TTY:              f.TTY,
	})

	if err != nil {
		return err
	}

	if exitCode != 0 {
		return errors.NewExitError(exitCode)
	}

	return nil
}

// checkRepeatFlags rejects flags that repeated runs can't honor, for rr run and
// for tasks, instead of dropping them. A flag at its default wasn't asked for,
// and --repeat 1 is a single run, which honors them all.
func checkRepeatFlags(f runCmdFlags) error {
	if f.Repeat <= 1 {
		return nil
	}
	const pullReason = "Repeated runs can share a host and overwrite each other's files, so rr pulls nothing after them."
	var flag, reason string
	switch {
	case len(f.Pull) > 0:
		flag, reason = "--pull", pullReason
	case f.PullDest != "":
		flag, reason = "--pull-dest", pullReason
	case f.Tail != 0:
		flag, reason = "--tail", "Each repeated run has its own log, in the directory the result names."
	case f.ProbeTimeout != "":
		flag, reason = "--probe-timeout", fmt.Sprintf("Repeated runs always connect with a %s timeout.", host.DefaultProbeTimeout)
	default:
		return nil
	}
	return errors.New(errors.ErrConfig,
		flag+" doesn't work with --repeat",
		fmt.Sprintf("%s Drop --repeat, or drop %s.", reason, flag))
}

// repeatedRun is what each run of rr run --repeat executes.
type repeatedRun struct {
	command string // the user's command, behind a cd when it runs in a subdirectory
	workDir string // where it starts; empty means the dir of the host it lands on
	autoCWD string // the caller's subdirectory, when the command cds into it
}

// newRepeatedRun puts cmd in the directory a single rr run uses: --cwd, or
// else the caller's subdirectory. wf needs only its WorkDir and SubdirOffset.
// The directory goes into the command, behind defaults.setup, so setup still
// runs at the project root.
func newRepeatedRun(wf *WorkflowContext, cmd, remoteCWD string, bareLocal bool) (repeatedRun, error) {
	if bareLocal {
		return newBareLocalRepeatedRun(wf, cmd, remoteCWD)
	}

	// One command goes to every host and each has its own dir, so the cd is
	// relative to the dir the run starts in. The ./ keeps the remote shell's
	// CDPATH out of it.
	switch {
	case remoteCWD != "":
		dir := path.Clean(remoteCWD)
		if dir == ".." || strings.HasPrefix(dir, "../") {
			return repeatedRun{}, errors.New(errors.ErrConfig,
				fmt.Sprintf("--cwd '%s' escapes the remote project root", remoteCWD),
				"use a path relative to the project root without '..' components")
		}
		return repeatedRun{command: cdOrFail("./"+dir, exec.ShellGroup(cmd))}, nil
	case autoSubdirOffset(wf) != "":
		offset := autoSubdirOffset(wf)
		return repeatedRun{command: cdOrWarn("./"+offset, offset, exec.ShellGroup(cmd)), autoCWD: offset}, nil
	}
	return repeatedRun{command: cmd}, nil
}

// newBareLocalRepeatedRun is newRepeatedRun for a run on this machine with no
// local host. No host dir applies, so it starts at the project root explicitly:
// it would otherwise start in the caller's directory, and a cd into the
// subdirectory would go one level too deep.
func newBareLocalRepeatedRun(wf *WorkflowContext, cmd, remoteCWD string) (repeatedRun, error) {
	offset, err := validatedRunOffset(wf, RunOptions{RemoteCWD: remoteCWD})
	if err != nil {
		return repeatedRun{}, err
	}
	run := repeatedRun{command: cmd, workDir: wf.WorkDir}
	if offset != "" {
		run.command = cdOrFail(offsetRunDir(wf, offset), exec.ShellGroup(cmd))
	}
	if remoteCWD == "" {
		run.autoCWD = offset
	}
	return run, nil
}

// runRepeated runs a command N times in parallel across available hosts, in
// remoteCWD (--cwd) or the caller's subdirectory.
// Used for flake detection - run the same test multiple times to surface intermittent failures.
func runRepeated(cmd string, repeatCount int, hostFlag, tagFlag string, localFlag bool, remoteCWD string) (int, error) {
	// Load and validate config, and decide local vs remote
	resolved, target, err := loadRunConfig(localFlag, hostFlag, tagFlag)
	if err != nil {
		return 1, err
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

	wf := &WorkflowContext{Resolved: resolved}
	if err := setupWorkDir(wf, WorkflowOptions{}); err != nil {
		return 1, err
	}
	// With no hosts the orchestrator runs here, without a host's dir.
	run, err := newRepeatedRun(wf, cmd, remoteCWD, len(hosts) == 0)
	if err != nil {
		return 1, err
	}

	// Create N synthetic tasks with the same command
	tasks := make([]parallel.TaskInfo, repeatCount)
	for i := 0; i < repeatCount; i++ {
		tasks[i] = parallel.TaskInfo{
			Name:    fmt.Sprintf("run-%d", i+1),
			Index:   i,
			Command: run.command,
			WorkDir: run.workDir,
		}
	}

	// Build parallel config. Workers sync through the same callbacks as a
	// single run, so invalidation, provenance and prune notices show up.
	syncNotices := &parallelSyncNotices{}
	parallelCfg := parallel.Config{
		OutputMode:  parallel.OutputProgress,
		SaveLogs:    true,
		SyncOptions: syncNotices.optionsFor,
	}

	// Set up log writer
	var logWriter *logs.LogWriter
	logDir := resolved.Global.Logs.Dir
	if logDir == "" {
		logDir = "~/.rr/logs"
	}
	logWriter, err = logs.NewLogWriter(logDir, "repeat")
	if err != nil {
		logWriter = nil
	} else {
		parallelCfg.LogDir = logWriter.Dir()
	}

	// Cleanup old logs
	_ = logs.Cleanup(resolved.Global.Logs)

	if target.local && !PrettyMode() {
		emitLocalConnect(target)
	}
	if run.autoCWD != "" {
		reportAutoCWD(wf, run.autoCWD)
	}

	// Create orchestrator
	orchestrator := parallel.NewOrchestrator(tasks, hosts, hostOrder, resolved, parallelCfg)

	// Create context with signal handling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		cancel()
	}()

	// Execute
	result, err := orchestrator.Run(ctx)
	syncNotices.flush()
	if err != nil {
		return 1, err
	}

	// The test framework is detected from the command, so report the user's: a
	// directory in the cd can be named after another framework.
	for i := range result.TaskResults {
		result.TaskResults[i].Command = cmd
	}

	return renderParallelResult(result, logWriter, "repeat", target.reason), nil
}

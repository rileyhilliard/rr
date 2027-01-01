package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
)

// RunOptions holds options for the run command.
type RunOptions struct {
	Command          string
	Host             string        // Preferred host name
	Tag              string        // Filter hosts by tag
	Exclude          []string      // Hosts to leave out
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
	Exclusive        *bool         // --exclusive, nil when it wasn't passed
}

// Run syncs files and executes a command on the remote host.
// This is the main workflow that ties together all subsystems.
func Run(opts RunOptions) (int, error) {
	// Setup common workflow phases (config, connect, sync, lock)
	wf, err := SetupWorkflow(WorkflowOptions{
		Host:             opts.Host,
		Tag:              opts.Tag,
		Exclude:          opts.Exclude,
		ProbeTimeout:     opts.ProbeTimeout,
		SkipSync:         opts.SkipSync,
		SkipLock:         opts.SkipLock,
		SkipRequirements: opts.SkipRequirements,
		WorkingDir:       opts.WorkingDir,
		Quiet:            opts.Quiet,
		Local:            opts.Local,
		Command:          opts.Command,
		TTY:              opts.TTY,
		Exclusive:        opts.Exclusive,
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
		start := time.Now()
		exitCode, err = runLocal(wf.Context(), opts.TTY, opts.Command, offsetRunDir(wf, offset), streamHandler)
		wf.durations.Exec = time.Since(start)
	} else {
		remoteProjectDir = config.ExpandRemote(wf.Conn.Host.Dir)
		fullCmd, cmdErr := buildRemoteRunCommand(wf, opts, remoteProjectDir)
		if cmdErr != nil {
			return 1, cmdErr
		}
		stopLoad := wf.sampleLoad(wf.Context())
		start := time.Now()
		exitCode, err = runRemote(wf.Context(), wf.Conn.Client, opts.TTY, wf.slot().Export(fullCmd), ttyOutput, streamHandler)
		wf.durations.Exec = time.Since(start)
		stopLoad()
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
	if wf.pullThenRelease(pullItems, opts.PullDest, exitCode) {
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
		wf.commandComplete(exitCode, execDuration)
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
	} else if exitCode != 0 && !failureExplained && wf.ResultDetails[lostLockDetail] == nil {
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

	// The command runs in --cwd, or else in the caller's subdirectory, so
	// relative paths in it mean what they meant locally: rr executes at the
	// project root, which silently changes every relative path otherwise.
	subdir := runSubdir(wf, opts.RemoteCWD)
	if err := subdir.Check(remoteProjectDir); err != nil {
		return "", err
	}
	if !subdir.Explicit && subdir.Path != "" {
		reportAutoCWD(wf, subdir.Path)
	}

	// Grouped before setup is prefixed to it, so a ; or || inside it can't run
	// part of it after a failed setup or cd.
	cmd = exec.ShellGroup(subdir.Enter(remoteProjectDir, cmd))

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

// runSubdir returns the subdirectory an ad-hoc command runs in on a host:
// remoteCWD (--cwd), or else the caller's.
func runSubdir(wf *WorkflowContext, remoteCWD string) exec.Subdir {
	if remoteCWD != "" {
		return exec.Subdir{Path: remoteCWD, Explicit: true}
	}
	return exec.Subdir{Path: autoSubdirOffset(wf)}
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
	Exclude          []string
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
	Exclusive        *bool // nil when the flag wasn't passed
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
		exitCode, err := runRepeated(cmd, f.Repeat, f.Host, f.Tag, f.Exclude, f.Local, f.RemoteCWD, f.Exclusive)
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
		Exclude:          f.Exclude,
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
		Exclusive:        f.Exclusive,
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
		flag, reason = "--probe-timeout", "Repeated runs connect with the probe_timeout from the config."
	default:
		return nil
	}
	return errors.New(errors.ErrConfig,
		flag+" doesn't work with --repeat",
		fmt.Sprintf("%s Drop --repeat, or drop %s.", reason, flag))
}

// repeatedSubdir returns the subdirectory every repeated run uses, the one a
// single run would, once it's known to be good on every host the runs can land
// on: each has its own project dir. With no hosts the runs are on this machine,
// where a missing --cwd is known now too.
func repeatedSubdir(wf *WorkflowContext, hosts map[string]config.Host, remoteCWD string) (exec.Subdir, error) {
	if len(hosts) == 0 {
		offset, err := validatedRunOffset(wf, RunOptions{RemoteCWD: remoteCWD})
		return exec.Subdir{Path: offset, Explicit: remoteCWD != ""}, err
	}
	subdir := runSubdir(wf, remoteCWD)
	for name := range hosts {
		if err := subdir.Check(config.ExpandRemote(hosts[name].Dir)); err != nil {
			return exec.Subdir{}, err
		}
	}
	return subdir, nil
}

// warnMissingSubdir says once, for all the runs, that an inferred directory
// wasn't on some hosts and those runs used the project root. Each run says so
// too, but only in its own log.
func warnMissingSubdir(result *parallel.Result, subdir exec.Subdir) {
	if subdir.Path == "" || subdir.Explicit {
		return
	}
	marker := []byte(subdir.MissingWarning())
	var hosts []string
	for i := range result.TaskResults {
		tr := &result.TaskResults[i]
		if bytes.Contains(tr.Output, marker) && !slices.Contains(hosts, tr.Host) {
			hosts = append(hosts, tr.Host)
		}
	}
	if len(hosts) == 0 {
		return
	}
	msg := fmt.Sprintf("%s/ isn't on %s (excluded from sync?), so the runs there were at the project root",
		subdir.Path, strings.Join(hosts, ", "))
	emitWarning(PhaseEvent{
		Type:   "phase",
		Phase:  "exec",
		Status: "warn",
		Details: map[string]interface{}{
			"message":     msg,
			"missing_dir": subdir.Path,
			"hosts":       hosts,
		},
	}, msg)
}

// runRepeated runs a command N times in parallel across available hosts, in
// remoteCWD (--cwd) or the caller's subdirectory.
// Used for flake detection - run the same test multiple times to surface intermittent failures.
func runRepeated(cmd string, repeatCount int, hostFlag, tagFlag string, excluded []string, localFlag bool, remoteCWD string, exclusive *bool) (int, error) {
	start := time.Now()
	// Load and validate config, and decide local vs remote
	resolved, target, err := loadRunConfig(localFlag, hostFlag, tagFlag, excluded)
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
	subdir, err := repeatedSubdir(wf, hosts, remoteCWD)
	if err != nil {
		return 1, err
	}
	// A host's runs start in its own dir. With no hosts they'd start in the
	// caller's directory, and setup and the subdirectory need the root.
	workDir := ""
	if len(hosts) == 0 {
		workDir = wf.WorkDir
	}

	// Create N synthetic tasks with the same command
	tasks := make([]parallel.TaskInfo, repeatCount)
	for i := 0; i < repeatCount; i++ {
		tasks[i] = parallel.TaskInfo{
			Name:      fmt.Sprintf("run-%d", i+1),
			Index:     i,
			Command:   cmd,
			WorkDir:   workDir,
			Exclusive: exclusiveOr(exclusive, false),
		}
	}

	// Build parallel config. Workers sync through the same callbacks as a
	// single run, so invalidation, provenance and prune notices show up.
	syncNotices := &parallelSyncNotices{idleAfter: config.PruneIdleAfter(resolved)}
	parallelCfg := parallel.Config{
		LocalReason: target.reason,
		StartTime:   start,
		OutputMode:  parallel.OutputProgress,
		SaveLogs:    true,
		Subdir:      subdir,
		SyncOptions: syncNotices.optionsFor,
		CheckTask:   checkTaskTools(resolved),
	}
	setParallelEventHooks(&parallelCfg, resolved.Project.Lock.Timeout)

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

	reports := make(taskReports, len(tasks))
	reportUnstarted := reports.reportTasks(&parallelCfg, logWriter, resolved.ProjectRoot)

	// Cleanup old logs
	_ = logs.Cleanup(resolved.Global.Logs)

	if target.local && !PrettyMode() {
		emitLocalConnect(target)
	}
	if !subdir.Explicit && subdir.Path != "" {
		reportAutoCWD(wf, subdir.Path)
	}

	// Create orchestrator
	orchestrator := parallel.NewOrchestrator(tasks, hosts, hostOrder, resolved, parallelCfg)

	result, _, err := executeParallel(orchestrator, syncNotices, logWriter, "repeat")
	if err != nil {
		return errorExitCode(err), err
	}
	reportUnstarted()

	warnMissingSubdir(result, subdir)

	return reports.renderParallelResult(result, logWriter, "repeat", target.reason, true), nil
}

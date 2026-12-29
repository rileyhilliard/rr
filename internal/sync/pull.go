package sync

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// pullStopGrace is how long an interrupted rsync gets to remove its temporary
// files and stop its ssh before it's killed. It also bounds the wait for a
// process rsync left behind holding its output open.
const pullStopGrace = 2 * time.Second

// PullOptions configures a pull operation.
type PullOptions struct {
	// Patterns are the remote paths or glob patterns to pull.
	Patterns []config.PullItem

	// DefaultDest is the default destination directory for patterns without a dest.
	// If empty, current directory is used.
	DefaultDest string

	// Flags are extra rsync flags to pass. Don't put the project's sync.flags
	// here: they're written for pushing, and a --delete among them would
	// delete local files.
	Flags []string
}

// Pull downloads files from the remote host to the local machine using rsync.
// Progress output is streamed to the progress writer if provided.
//
// If conn.InPlace() (local fallback or a local host), Pull does nothing: the
// files are already on this machine, and PullInPlace copies them.
//
// When ctx is done, rsync is interrupted, then killed after pullStopGrace, and
// Pull returns an ErrInterrupted error.
//
// The rsync command follows this pattern:
// - Base flags: -az --checksum (archive mode, compress, compare contents)
// - No --delete (don't remove local files)
// - Glob patterns are expanded on the remote side
func Pull(ctx context.Context, conn *host.Connection, opts PullOptions, progress io.Writer) error {
	// Validate connection
	if conn == nil {
		return errors.New(errors.ErrSync,
			"No connection provided",
			"Connect to the remote host first.")
	}

	// Skip pull for connections that run in the local project dir (local
	// fallback or a local host) - we're already working with local files
	if conn.InPlace() {
		return nil
	}

	if len(opts.Patterns) == 0 {
		return nil // Nothing to pull
	}

	rsyncPath, err := FindRsync()
	if err != nil {
		return err
	}

	// Ensure the SSH control socket directory exists for ControlMaster
	if err := os.MkdirAll(controlSocketDir, 0700); err != nil {
		return errors.WrapWithCode(err, errors.ErrSync,
			fmt.Sprintf("creating SSH control socket dir %s", controlSocketDir),
			"Check directory permissions and disk space")
	}

	// Group patterns by destination
	groups := groupByDest(opts.Patterns, opts.DefaultDest)

	// Sort destinations for deterministic execution order
	dests := make([]string, 0, len(groups))
	for dest := range groups {
		dests = append(dests, dest)
	}
	sort.Strings(dests)

	// Execute one rsync per destination group
	for _, dest := range dests {
		patterns := groups[dest]
		recordFlags, refused := recordServer(conn)
		args, err := BuildPullArgs(conn, patterns, dest, slices.Concat(recordFlags, opts.Flags))
		if err != nil {
			return err
		}

		if err := runRsyncPullContext(ctx, rsyncPath, args, conn.Name, progress, refused); err != nil {
			if ctx.Err() != nil {
				return pullInterruptedError(ctx.Err(), conn.Name,
					fmt.Sprintf("Fetch them with: rr pull --host %s <pattern>", conn.Name))
			}
			return err
		}
	}

	return nil
}

// pullInterruptedError reports a pull from source (a host, or a directory for
// PullInPlace) stopped by its context. cause is the context's error, and
// recovery says how to get the files that weren't copied.
func pullInterruptedError(cause error, source, recovery string) error {
	return errors.WrapWithCode(cause, errors.ErrInterrupted,
		fmt.Sprintf("The pull from '%s' was interrupted", source),
		"Some files may be missing or out of date at the destination. "+recovery)
}

// groupByDest groups pull items by their destination directory.
func groupByDest(items []config.PullItem, defaultDest string) map[string][]string {
	groups := make(map[string][]string)

	for _, item := range items {
		dest := item.Dest
		if dest == "" {
			dest = defaultDest
		}
		if dest == "" {
			dest = "."
		}
		groups[dest] = append(groups[dest], item.Src)
	}

	return groups
}

// BuildPullArgs constructs the rsync command arguments for pulling files.
// Exported for testing command construction without running rsync.
func BuildPullArgs(conn *host.Connection, patterns []string, localDest string, extraFlags []string) ([]string, error) {
	if conn == nil {
		return nil, errors.New(errors.ErrSync,
			"No connection provided",
			"Connect to the remote host first.")
	}

	if len(patterns) == 0 {
		return nil, errors.New(errors.ErrSync,
			"No patterns provided",
			"Specify at least one file or pattern to pull.")
	}

	// Ensure localDest ends with / for directory behavior
	localDest = filepath.Clean(localDest)
	if localDest != "." && !strings.HasSuffix(localDest, "/") {
		localDest += "/"
	}

	// Ensure the local destination directory exists
	if localDest != "." {
		if err := os.MkdirAll(strings.TrimSuffix(localDest, "/"), 0755); err != nil {
			return nil, errors.WrapWithCode(err, errors.ErrSync,
				fmt.Sprintf("Couldn't create destination directory %s", localDest),
				"Check file permissions.")
		}
	}

	// Build remote base path: remote-dir/
	remoteDir := config.ExpandRemote(conn.Host.Dir)
	if !strings.HasSuffix(remoteDir, "/") {
		remoteDir += "/"
	}

	// Base flags for pull (archive mode, compress, but no --delete)
	args := []string{
		"-az", // archive mode, compress
		// Without it rsync skips a file whose size and mtime match the local
		// copy, even when its contents changed.
		"--checksum",
	}

	// Use SSH with ControlMaster for connection reuse and user's SSH config
	// for ProxyCommand, IdentityFile, and other host-specific settings.
	args = append(args, "-e", buildSSHCmd(conn.Alias))

	// Add progress info flag for parsing
	args = append(args, "--info=progress2")

	// Add extra flags
	args = append(args, extraFlags...)

	// Build remote sources: [user@]host:remote-dir/pattern for each pattern
	for _, pattern := range patterns {
		args = append(args, rsyncRemote(conn.Alias, remoteDir+pattern))
	}

	// Destination last
	args = append(args, localDest)

	return args, nil
}

// runRsyncPullContext executes rsync with the given arguments and handles
// output. When ctx is done it interrupts rsync, then kills it after
// pullStopGrace. With progress set, it also waits for everything rsync started
// to close its output. refused says from rsync's stderr whether the host kept it
// from starting (see recordServer).
func runRsyncPullContext(ctx context.Context, rsyncPath string, args []string, hostName string, progress io.Writer, refused func(stderr string) error) error {
	cmd := exec.CommandContext(ctx, rsyncPath, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = pullStopGrace

	// Set up progress output if provided
	if progress != nil {
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return errors.WrapWithCode(err, errors.ErrSync,
				"Couldn't capture rsync output",
				"Try running rsync manually to see what's happening.")
		}

		stderr, err := cmd.StderrPipe()
		if err != nil {
			return errors.WrapWithCode(err, errors.ErrSync,
				"Couldn't capture rsync stderr",
				"Try running rsync manually to see what's happening.")
		}

		if err := cmd.Start(); err != nil {
			return errors.WrapWithCode(err, errors.ErrSync,
				"Couldn't start rsync",
				"Make sure rsync is installed and the paths are valid.")
		}

		// Capture stderr for error analysis while also streaming to progress
		var stderrBuf bytes.Buffer
		stderrWriter := io.MultiWriter(&stderrBuf, progress)

		// Stream stdout (progress info) to progress, and stderr
		// (errors/warnings) to both the buffer and progress
		streamPipes(stdout, stderr, progress, stderrWriter)

		err = cmd.Wait()
		if refusal := refused(stderrBuf.String()); refusal != nil {
			return refusal
		}
		if err != nil {
			return handlePullError(err, hostName, stderrBuf.String())
		}
	} else {
		// No progress output - stream stdout to discard, capture only stderr
		// This avoids OOM with large rsync progress output
		var stderrBuf bytes.Buffer
		cmd.Stdout = io.Discard
		cmd.Stderr = &stderrBuf
		// ErrWaitDelay means rsync exited 0 but something it started kept its
		// output open: the files are here.
		err := cmd.Run()
		if refusal := refused(stderrBuf.String()); refusal != nil {
			return refusal
		}
		if err != nil && !stderrors.Is(err, exec.ErrWaitDelay) {
			return handlePullError(err, hostName, stderrBuf.String())
		}
	}

	return nil
}

// handlePullError wraps rsync exit errors with helpful messages for pull operations.
// It shares the exit-code table with handleRsyncError, but a pull has no
// progress output to point at, so the error carries the tail of rsync's own
// stderr, and the suggestions for exit codes 3, 11 and 23 name the pull's
// sides: the remote paths are the source and the local disk is the destination.
func handlePullError(err error, hostName string, stderrOutput string) error {
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		return errors.WrapWithCode(err, errors.ErrSync,
			"rsync pull failed",
			"Try running rsync manually to diagnose")
	}

	if isRsyncVersionError(stderrOutput) {
		return handleRsyncError(err, hostName, stderrOutput)
	}

	tail := lastLines(stderrOutput, pullErrorTailLines)
	cause := err
	if tail != "" {
		cause = fmt.Errorf("%w:\n  %s", err, strings.ReplaceAll(tail, "\n", "\n  "))
	}

	if strings.Contains(stderrOutput, "No such file or directory") {
		return errors.WrapWithCode(cause, errors.ErrSync,
			"Remote file or pattern not found",
			"Check that the file exists on the remote host.")
	}

	exitCode := exitErr.ExitCode()
	msg, suggestion, known := rsyncExitDescription(exitCode, hostName)

	switch {
	case exitCode == 3:
		suggestion = "Check that the remote paths exist and are readable"
	case exitCode == 11:
		suggestion = "Check disk space and file permissions on the local destination"
	case exitCode == 23:
		suggestion = "Some files may be missing or unreadable on the remote host, or the local destination may not be writable"
	case !known && tail != "":
		suggestion = "rsync's own error says what went wrong"
	case !known:
		suggestion = "Run rsync manually to see the error details"
	}

	return errors.WrapWithCode(cause, errors.ErrSync, msg, suggestion)
}

// pullErrorTailLines caps how much of rsync's stderr goes into a pull error.
const pullErrorTailLines = 5

// lastLines returns the last n non-blank lines of s, trimmed, joined by newlines.
func lastLines(s string, n int) string {
	var lines []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

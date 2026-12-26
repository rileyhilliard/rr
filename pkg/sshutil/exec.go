package sshutil

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"golang.org/x/crypto/ssh"
)

// Exec runs a command on the remote host and returns the output.
// Returns stdout, stderr, exit code, and any error.
// Exit code is -1 if the command couldn't be executed at all.
func (c *Client) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	session, err := c.newSSHSession()
	if err != nil {
		return nil, nil, -1, errors.WrapWithCode(err, errors.ErrSSH,
			"Couldn't create an SSH session",
			"The connection might have dropped. Try reconnecting.")
	}
	defer session.Close()

	var stdoutBuf, stderrBuf bytes.Buffer
	session.Stdout = &stdoutBuf
	session.Stderr = &stderrBuf

	exitCode = 0
	err = session.Run(cmd)
	if err != nil {
		if exitErr, ok := err.(*ssh.ExitError); ok {
			exitCode = exitErr.ExitStatus()
			err = nil // Command ran, just had non-zero exit
		} else {
			return nil, nil, -1, errors.WrapWithCode(err, errors.ErrExec,
				fmt.Sprintf("Couldn't run: %s", cmd),
				"Make sure the command exists on the remote.")
		}
	}

	return stdoutBuf.Bytes(), stderrBuf.Bytes(), exitCode, nil
}

// ExecStream runs a command and streams output to the provided writers.
// Returns the exit code and any error.
// Exit code is -1 if the command couldn't be executed at all.
func (c *Client) ExecStream(cmd string, stdout, stderr io.Writer) (exitCode int, err error) {
	return c.ExecStreamContext(context.Background(), cmd, stdout, stderr)
}

// interruptGrace is how long a command gets to stop after a signal. A var so
// tests can shorten it.
var interruptGrace = 3 * time.Second

// ExecStreamContext runs a command with context cancellation support.
// When the context is cancelled, SIGINT is sent to the remote process. One
// that's still running after a grace period is left behind when the session
// closes, unless the context's deadline passed: then the command and anything
// it started in the background are killed, since closing a session without a
// PTY doesn't stop them.
// Returns the exit code and any error. A command that ran and exited non-zero
// is not an error. The exit code is -1 with an error if the command couldn't
// start, the connection dropped before it finished (IsConnectionLost), or its
// output couldn't be written.
func (c *Client) ExecStreamContext(ctx context.Context, cmd string, stdout, stderr io.Writer) (exitCode int, err error) {
	session, err := c.newSSHSession()
	if err != nil {
		return -1, errors.WrapWithCode(err, errors.ErrSSH,
			"Couldn't create an SSH session",
			"The connection might have dropped. Try reconnecting.")
	}
	defer session.Close()

	session.Stdout = stdout
	session.Stderr = stderr

	// Start the command (non-blocking)
	if err := session.Start(cmd); err != nil {
		return -1, errors.WrapWithCode(err, errors.ErrExec,
			fmt.Sprintf("Couldn't start: %s", cmd),
			"Make sure the command exists on the remote.")
	}

	// Wait for either command completion or context cancellation
	done := make(chan error, 1)
	go func() {
		done <- session.Wait()
	}()

	select {
	case <-ctx.Done():
		timedOut := stderrors.Is(ctx.Err(), context.DeadlineExceeded)
		if timedOut {
			// Read before the SIGINT: once the command's shell exits, nothing
			// links what it left in the background to this connection.
			groups := c.commandGroups()
			defer c.killGroups(groups)
		}
		// Context cancelled - send SIGINT to the remote process
		_ = session.Signal(ssh.SIGINT)
		// Give the remote process time to handle SIGINT before force-closing
		select {
		case runErr := <-done:
			return exitCodeFromError(runErr), ctx.Err()
		case <-time.After(interruptGrace):
			if timedOut {
				_ = session.Signal(ssh.SIGKILL)
				select {
				case <-done: //nolint:errcheck // killed: the exit code is 130 whatever Wait says
				case <-time.After(interruptGrace):
				}
			}
			session.Close()
			return 130, ctx.Err()
		}
	case runErr := <-done:
		return waitResult(runErr)
	}
}

// commandGroups returns the process groups of the commands running over this
// connection. sshd starts each one's shell as a group leader, and the shell of
// this query has the same parent. Empty when the host can't say (no POSIX ps,
// a login shell without $PPID, a dead connection).
func (c *Client) commandGroups() []string {
	out := c.execWithin(interruptGrace, `ps -A -o ppid= -o pid= | while read -r parent pid; do `+
		`if [ "$parent" = "$PPID" ] && [ "$pid" != "$$" ]; then echo "$pid"; fi; done`)
	return strings.Fields(out)
}

// killGroups sends SIGKILL to each process group. One that has already
// exited is not an error.
func (c *Client) killGroups(groups []string) {
	for _, group := range groups {
		c.execWithin(interruptGrace, "kill -KILL -- -"+group+" 2>/dev/null")
	}
}

// execWithin runs a short command and returns its stdout, or "" when it fails
// or the host takes longer than limit to answer.
func (c *Client) execWithin(limit time.Duration, cmd string) string {
	out := make(chan string, 1)
	go func() {
		stdout, _, _, err := c.Exec(cmd)
		if err != nil {
			stdout = nil
		}
		out <- string(stdout)
	}()
	select {
	case stdout := <-out:
		return stdout
	case <-time.After(limit):
		return ""
	}
}

// waitResult turns session.Wait's error into an exit code. A command that
// exited, even non-zero, is not an error. Anything else is: the session
// ended without an exit status (the connection dropped), or copying the
// command's output failed locally.
func waitResult(runErr error) (int, error) {
	if runErr == nil {
		return 0, nil
	}
	var exitErr *ssh.ExitError
	if stderrors.As(runErr, &exitErr) {
		return exitErr.ExitStatus(), nil
	}
	if IsConnectionLost(runErr) {
		return -1, errors.WrapWithCode(runErr, errors.ErrSSH,
			"Lost the connection before the command finished",
			"The network dropped or the machine running rr slept. Run the command again.")
	}
	return -1, errors.WrapWithCode(runErr, errors.ErrExec,
		"Couldn't write the command's output",
		"Check that wherever the output goes (a file or a pipe) is writable and has space.")
}

// ErrConnectionLost marks a connection found dead between commands (a failed
// keepalive), as opposed to one that dropped mid-command.
var ErrConnectionLost = stderrors.New("connection lost")

// IsConnectionLost reports whether err means the connection dropped: either
// mid-command (the session ended without an exit status) or between commands
// (ErrConnectionLost).
func IsConnectionLost(err error) bool {
	var missing *ssh.ExitMissingError
	return stderrors.As(err, &missing) || stderrors.Is(err, ErrConnectionLost)
}

// exitCodeFromError extracts the exit code from an error.
func exitCodeFromError(err error) int {
	if err == nil {
		return 0
	}
	if exitErr, ok := err.(*ssh.ExitError); ok {
		return exitErr.ExitStatus()
	}
	return -1
}

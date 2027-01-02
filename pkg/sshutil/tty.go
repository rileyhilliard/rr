package sshutil

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/util"
	"golang.org/x/crypto/ssh"
)

// DefaultTerm is the terminal type requested when TTYOptions.Term is empty.
const DefaultTerm = "xterm-256color"

// ttyCloseWait bounds the wait for a cancelled TTY session to wind down
// after it's closed.
const ttyCloseWait = time.Second

// ttyRefused is the exit code of a TTY command that was kept from starting (see
// JobDir). A command can exit with it too, so it isn't enough to go by.
const ttyRefused = 97

// WindowSize is a terminal size in character cells.
type WindowSize struct {
	Width  int
	Height int
}

// TTYOptions configures ExecTTYContext.
type TTYOptions struct {
	Term   string            // $TERM for the remote PTY; DefaultTerm when empty
	Width  int               // columns; 80 when not positive
	Height int               // rows; 24 when not positive
	Stdin  io.Reader         // what the user types; nil sends nothing
	Output io.Writer         // the PTY merges stdout and stderr into this
	Resize <-chan WindowSize // nil: no resize forwarding
}

// TTYExecer runs a command on a remote PTY. It's separate from SSHClient so
// mocks and other clients don't need it; callers type-assert and fail with a
// clear error when a client doesn't have it.
type TTYExecer interface {
	ExecTTYContext(ctx context.Context, cmd string, opts TTYOptions) (int, error)
}

var _ TTYExecer = (*Client)(nil)

// ExecTTYContext runs cmd on a remote PTY, the way `ssh -t` does, so a
// command that needs a terminal (a sudo password prompt, an apt
// confirmation) can talk to the user. Output arrives as the PTY produces it,
// prompts without a newline included. Resize events are forwarded as
// window-change requests.
//
// When ctx is done the session is closed: the remote PTY gets a hangup and
// its process group goes with it. The result is then 130 with ctx.Err().
// Otherwise exit codes and errors are as for ExecStreamContext.
func (c *Client) ExecTTYContext(ctx context.Context, cmd string, opts TTYOptions) (int, error) {
	session, err := c.openSession(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return 130, ctx.Err()
		}
		return -1, sessionOpenError(err)
	}
	defer session.Close()

	term := opts.Term
	if term == "" {
		term = DefaultTerm
	}
	width, height := opts.Width, opts.Height
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	// ECHO on: the remote PTY echoes what the user types, as with ssh -t.
	// The local terminal is in raw mode and echoes nothing itself.
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := session.RequestPty(term, height, width, modes); err != nil {
		return -1, errors.WrapWithCode(err, errors.ErrSSH,
			"Couldn't allocate a PTY on the remote",
			"The SSH server may not allow PTYs (PermitTTY no). Run without --tty.")
	}

	session.Stdin = opts.Stdin
	session.Stdout = opts.Output
	session.Stderr = opts.Output

	job := c.jobs.newJob()
	if job != nil {
		// The PTY has no stderr of its own for a marker, so a refusal is the
		// exit code, with the key gone or the directory not writable.
		//
		// When rr dies, or closes the session below, the PTY hangs up. That ends
		// the login shell, but not a command that ignores it. Nobody is there to
		// note that then, so the shell counts as told to stop from the start.
		script := job.start("$PPID", fmt.Sprintf("exit %d", ttyRefused)) +
			` { echo > "$jobs/stopped.$PPID"; } 2>/dev/null; :`
		cmd = fmt.Sprintf("sh -c %s || exit %d; %s", util.ShellQuote(script), ttyRefused, cmd)
	}
	c.observe(session)
	if err := session.Start(cmd); err != nil {
		return -1, errors.WrapWithCode(err, errors.ErrExec,
			fmt.Sprintf("Couldn't start: %s", cmd),
			"Make sure the command exists on the remote.")
	}

	done := make(chan error, 1)
	go func() {
		err := session.Wait()
		c.ObserveStatus(err)
		done <- err
	}()

	stopResize := make(chan struct{})
	defer close(stopResize)
	if opts.Resize != nil {
		go forwardResizes(session, opts.Resize, stopResize)
	}

	select {
	case <-ctx.Done():
		job.leave() // a command that ignores the hangup runs on
		session.Close()
		select {
		case <-done: //nolint:errcheck // cancelled: the exit code is 130 whatever Wait says
		case <-time.After(ttyCloseWait):
		}
		return 130, ctx.Err()
	case runErr := <-done:
		if !IsConnectionLost(runErr) {
			job.over()
		}
		if job != nil && exitCodeFromError(runErr) == ttyRefused {
			if c.lacksKey(job.dir) {
				return -1, job.dir.Refused
			}
			if c.cannotRecord(job.dir) {
				return -1, job.dir.Unrecorded
			}
		}
		return waitResult(runErr)
	}
}

// forwardResizes sends each size from resize to the remote PTY until stop
// closes or resize does. A failed request means the session is ending, and
// the next size will fail the same way, so errors are dropped.
func forwardResizes(session *ssh.Session, resize <-chan WindowSize, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case size, ok := <-resize:
			if !ok {
				return
			}
			_ = session.WindowChange(size.Height, size.Width)
		}
	}
}

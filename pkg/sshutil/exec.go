package sshutil

import (
	"bytes"
	"context"
	"crypto/rand"
	stderrors "errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/util"
	"golang.org/x/crypto/ssh"
)

// Observe both streams before a writer can block, discard output or strip
// a shell marker. Even a long-running command can answer immediately.
type answerWriter struct {
	client *Client
	out    io.Writer
}

func (w answerWriter) Write(p []byte) (int, error) {
	if len(p) != 0 {
		w.client.reportAnswer()
	}
	return w.out.Write(p)
}

func (c *Client) observe(session *ssh.Session) {
	if c.answered == nil {
		return
	}
	wrap := func(dst io.Writer) io.Writer {
		if dst == nil {
			dst = io.Discard
		}
		return answerWriter{c, dst}
	}
	session.Stdout, session.Stderr = wrap(session.Stdout), wrap(session.Stderr)
}

// ObserveStatus reports a command that ran in a session from NewSession, where
// the client can't see the answer itself. err is what the session returned.
func (c *Client) ObserveStatus(err error) {
	if exitCodeFromError(err) >= 0 {
		c.reportAnswer()
	}
}

func (c *Client) reportAnswer() {
	if c.answered != nil {
		c.firstAnswer.Do(c.answered)
	}
}

// Exec runs a command on the remote host and returns the output.
// Returns stdout, stderr, exit code, and any error.
// Exit code is -1 if the command couldn't be executed at all.
func (c *Client) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	return c.exec(context.Background(), cmd)
}

// exec honors ctx while opening the session. Once started, the command runs
// to completion.
func (c *Client) exec(ctx context.Context, cmd string) (stdout, stderr []byte, exitCode int, err error) {
	session, err := c.openSession(ctx)
	if err != nil {
		return nil, nil, -1, sessionOpenError(err)
	}
	defer session.Close()

	var stdoutBuf, stderrBuf bytes.Buffer
	session.Stdout = &stdoutBuf
	session.Stderr = &stderrBuf

	exitCode = 0
	c.observe(session)
	err = session.Run(cmd)
	c.ObserveStatus(err)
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

// sessionOpenError distinguishes a slow host from a dropped connection.
func sessionOpenError(err error) error {
	if stderrors.Is(err, ErrNoAnswer) {
		return errors.WrapWithCode(err, errors.ErrSSH,
			fmt.Sprintf("The host didn't open a session within %s", sessionOpenLimit),
			"The host accepts SSH connections but may be hung or overloaded. Try again later.")
	}
	return errors.WrapWithCode(err, errors.ErrSSH,
		"Couldn't create an SSH session",
		"The connection might have dropped. Try reconnecting.")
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
// When the context is cancelled, SIGINT is sent to the remote process. If it
// exits within a grace period, whatever it left in the background is killed.
// If not, it's left to finish its cleanup, and its background processes are
// left too. When the context's deadline passed, the command and everything
// running under it are killed after the grace period either way: closing a
// session without a PTY doesn't stop them. Other commands on the connection
// are left alone.
//
// If this process dies or the connection drops while the command runs, the
// host stops the command and everything running under it (see watcher.go).
// That needs a context that can end: a command without one runs to its end.
//
// Returns the exit code and any error. A command that ran and exited non-zero
// is not an error. The exit code is -1 with an error if the command couldn't
// start, the connection dropped before it finished (IsConnectionLost), or its
// output couldn't be written.
func (c *Client) ExecStreamContext(ctx context.Context, cmd string, stdout, stderr io.Writer) (exitCode int, err error) {
	session, err := c.openSession(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return 130, ctx.Err()
		}
		return -1, sessionOpenError(err)
	}
	defer session.Close()

	session.Stdout = stdout
	session.Stderr = stderr

	var reporter *pidReporter
	watched := &watchedCommand{client: c}
	var job *recordedJob
	remoteCmd := cmd
	if ctx.Done() != nil {
		defer watched.end()
		job = c.jobs.newJob()
		reporter = newPIDReporter(stderr, watched.started)
		session.Stderr = reporter
		remoteCmd = reporter.wrap(cmd, job)
	}

	// Start the command (non-blocking)
	c.observe(session)
	if err := session.Start(remoteCmd); err != nil {
		return -1, errors.WrapWithCode(err, errors.ErrExec,
			fmt.Sprintf("Couldn't start: %s", cmd),
			"Make sure the command exists on the remote.")
	}

	// Wait for either command completion or context cancellation
	done := make(chan error, 1)
	go func() {
		waitErr := session.Wait()
		c.ObserveStatus(waitErr)
		if reporter != nil {
			reporter.flush()
		}
		done <- waitErr
	}()

	select {
	case <-ctx.Done():
		timedOut := stderrors.Is(ctx.Err(), context.DeadlineExceeded)
		// Read before the SIGINT: once the command's shell exits, nothing
		// links what it left in the background to it.
		groups := c.processGroups(reporter.shell())
		// Context cancelled - send SIGINT to the remote process
		_ = session.Signal(ssh.SIGINT)
		// Give the remote process time to handle SIGINT before force-closing
		select {
		case runErr := <-done:
			c.killGroups(groups)
			job.over()
			return exitCodeFromError(runErr), ctx.Err()
		case <-time.After(interruptGrace):
			if timedOut {
				_ = session.Signal(ssh.SIGKILL)
			}
			// A background process can hold the output open after the command
			// has exited, so check for the command itself.
			over := timedOut || c.exited(reporter.shell())
			if over {
				// Before the wait, for the same reason.
				c.killGroups(groups)
				select {
				case <-done: //nolint:errcheck // killed: the exit code is 130 whatever Wait says
				case <-time.After(interruptGrace):
				}
			}
			session.Close()
			if over {
				job.over()
			} else {
				job.leave()
				watched.leave()
			}
			return 130, ctx.Err()
		}
	case runErr := <-done:
		if !IsConnectionLost(runErr) { // else the host is still stopping it
			job.over()
		}
		if reporter != nil {
			if refusal := reporter.refusal(job); refusal != nil {
				return -1, refusal
			}
		}
		return waitResult(runErr)
	}
}

// pidReporter passes a command's stderr through, except for the line in which
// the command's own shell says its process ID and that of its guard.
type pidReporter struct {
	marker   string
	reported func(shell, guard int) // called once, when the shell has said its pid
	pid      atomic.Int64           // the shell's; outside mu, which a Write that blocks holds
	refused  atomic.Value           // the mark that says why the command didn't start (see JobDir.refusal)

	mu      sync.Mutex
	out     io.Writer
	pending []byte // held back until the marker has been seen
	seen    bool
}

func newPIDReporter(out io.Writer, reported func(shell, guard int)) *pidReporter {
	if out == nil {
		out = io.Discard
	}
	return &pidReporter{out: out, reported: reported, marker: "rr-shell-" + rand.Text() + ":"}
}

// wrap makes cmd start with a guard (see guardScript), and report the process
// IDs of the login shell sshd runs it in and of the guard. The inner sh is that
// shell's child, and works from shells without $$, like fish. It also puts job
// on record, and cmd doesn't run if that's refused.
//
// When nobody reads stderr this early, the connection dropped while the login
// shell was starting. Then cmd doesn't run at all.
func (r *pidReporter) wrap(cmd string, job *recordedJob) string {
	script := fmt.Sprintf(`%s %s %s echo "%s$PPID $!" >&2`, oneLine(stopFunction),
		job.start("$PPID", fmt.Sprintf(`echo "%s$why" >&2; exit 1`, r.marker)),
		oneLine(guardScript), r.marker)
	return fmt.Sprintf(`sh -c %s rr-guard '%s' || exit 1; %s`, util.ShellQuote(script), oneLine(watchedTargets), cmd)
}

// refusal is why job's command didn't start, nil if it did. The reason comes
// after the marker, in place of the process IDs.
func (r *pidReporter) refusal(job *recordedJob) error {
	mark, _ := r.refused.Load().(string)
	if job == nil || mark == "" {
		return nil
	}
	return job.dir.refusal(mark)
}

func (r *pidReporter) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen {
		return r.out.Write(p)
	}
	r.pending = append(r.pending, p...)
	before, rest, ok := bytes.Cut(r.pending, []byte(r.marker))
	if !ok {
		return len(p), nil
	}
	pids, rest, ok := bytes.Cut(rest, []byte("\n"))
	if !ok {
		return len(p), nil
	}
	r.seen = true
	if mark := strings.TrimSpace(string(pids)); mark == refusedMark || mark == unrecordedMark {
		r.refused.Store(mark)
	}
	var shell, guard int // 0 means unknown
	_, _ = fmt.Sscan(string(pids), &shell, &guard)
	r.pid.Store(int64(shell))
	r.reported(shell, guard)
	r.pending = slices.Concat(before, rest)
	return len(p), r.release()
}

// flush writes what's still held back, for a command that never reported.
func (r *pidReporter) flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = true
	_ = r.release()
}

func (r *pidReporter) release() error {
	if len(r.pending) == 0 {
		return nil
	}
	_, err := r.out.Write(r.pending)
	r.pending = nil
	return err
}

func (r *pidReporter) shell() int {
	return int(r.pid.Load())
}

// exited reports whether the host says shell is gone. False when shell is
// unknown or the host doesn't answer.
func (c *Client) exited(shell int) bool {
	if shell <= 1 {
		return false
	}
	check := fmt.Sprintf("kill -0 %d 2>/dev/null || echo gone", shell)
	return strings.TrimSpace(c.execWithin(interruptGrace, check)) == "gone"
}

// processGroups returns the process groups of shell and of everything running
// under it. sshd makes the shell a group leader, so its own group is there
// even when the host can't list processes. Empty when shell is unknown.
func (c *Client) processGroups(shell int) []int {
	if shell <= 1 {
		return nil
	}
	type process struct{ pid, group int }
	children := map[int][]process{}
	for _, line := range strings.Split(c.execWithin(interruptGrace, "ps -A -o ppid= -o pid= -o pgid="), "\n") {
		var parent int
		var p process
		if _, err := fmt.Sscan(line, &parent, &p.pid, &p.group); err == nil {
			children[parent] = append(children[parent], p)
		}
	}
	groups := []int{shell}
	for tree := []int{shell}; len(tree) > 0; tree = tree[1:] {
		for _, child := range children[tree[0]] {
			tree = append(tree, child.pid)
			if child.group > 1 && !slices.Contains(groups, child.group) {
				groups = append(groups, child.group)
			}
		}
	}
	return groups
}

// killGroups sends SIGKILL to each process group. One that has already
// exited is not an error.
func (c *Client) killGroups(groups []int) {
	if len(groups) == 0 {
		return
	}
	var kill strings.Builder
	for _, group := range groups {
		// Not "-KILL -- -N", which dash, the sh of Debian and Ubuntu, refuses.
		fmt.Fprintf(&kill, "kill -KILL -%d 2>/dev/null; ", group)
	}
	c.execWithin(interruptGrace, kill.String())
}

// execWithin runs a short command and returns its stdout, or "" when it fails
// or the host takes longer than limit to answer.
func (c *Client) execWithin(limit time.Duration, cmd string) string {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	out := make(chan string, 1)
	go func() {
		stdout, _, _, err := c.exec(ctx, cmd)
		if err != nil {
			stdout = nil
		}
		out <- string(stdout)
	}()
	select {
	case stdout := <-out:
		return stdout
	case <-ctx.Done():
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

// ErrNoAnswer marks a host that accepted the connection but didn't answer in
// time. The connection may still work: a hung host can answer keepalives.
var ErrNoAnswer = stderrors.New("the host stopped answering")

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

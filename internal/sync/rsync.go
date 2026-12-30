package sync

import (
	"bytes"
	"context"
	stderrors "errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
)

// FindRsync locates the rsync binary on the local system.
// Returns the full path to rsync or an error if not found.
func FindRsync() (string, error) {
	path, err := exec.LookPath("rsync")
	if err != nil {
		return "", errors.New(errors.ErrDependency,
			"rsync isn't installed locally",
			"Grab it with: brew install rsync (macOS) or apt install rsync (Linux)")
	}
	return path, nil
}

// Version returns the rsync version string from the local installation.
func Version() (string, error) {
	rsyncPath, err := FindRsync()
	if err != nil {
		return "", err
	}

	cmd := exec.Command(rsyncPath, "--version")
	out, err := cmd.Output()
	if err != nil {
		return "", errors.WrapWithCode(err, errors.ErrSync,
			"Couldn't get rsync version",
			"Make sure rsync is installed correctly.")
	}

	// First line typically contains version info like:
	// "rsync  version 3.2.7  protocol version 31"
	lines := strings.Split(string(out), "\n")
	if len(lines) > 0 {
		return strings.TrimSpace(lines[0]), nil
	}

	return "", errors.New(errors.ErrSync,
		"Couldn't parse the rsync version output",
		"Try running 'rsync --version' to check your installation.")
}

// rsyncStopGrace is how long an interrupted rsync gets to remove its temporary
// files and stop its ssh before it's killed. It also bounds the wait for a
// process rsync left behind holding its output open.
const rsyncStopGrace = 2 * time.Second

// runRsync runs rsync until it ends and returns what it wrote to stderr. With
// progress set, both of its outputs are also streamed there line by line. When
// ctx is done it interrupts rsync, then kills it after rsyncStopGrace.
//
// The error is rsync's own, usually an *exec.ExitError, or ctx's. An rsync that
// finished its work before the stop reached it is no error.
func runRsync(ctx context.Context, rsyncPath string, args []string, progress io.Writer) (stderr string, err error) {
	cmd := exec.CommandContext(ctx, rsyncPath, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = rsyncStopGrace

	var captured bytes.Buffer
	if progress == nil {
		cmd.Stderr = &captured
		err = cmd.Run()
	} else {
		stdoutLines := newLineStream(progress)
		stderrLines := newLineStream(io.MultiWriter(&captured, progress))
		cmd.Stdout, cmd.Stderr = stdoutLines, stderrLines
		err = cmd.Run()
		stdoutLines.finish()
		stderrLines.finish()
	}
	// ErrWaitDelay means rsync exited 0 but something it started, such as ssh's
	// connection sharing master, kept its output open: the files are there.
	if stderrors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return captured.String(), err
}

// lineStream passes what's written to it on to another writer, line by line
// (see streamOutput). exec.Cmd writes to it instead of handing out a pipe, so
// that WaitDelay also covers a process that keeps the output open.
type lineStream struct {
	*io.PipeWriter
	done chan struct{}
}

func newLineStream(out io.Writer) *lineStream {
	r, w := io.Pipe()
	s := &lineStream{PipeWriter: w, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		streamOutput(r, out)
	}()
	return s
}

// finish returns once everything written has been passed on.
func (s *lineStream) finish() {
	_ = s.Close() // a PipeWriter's Close never fails
	<-s.done
}

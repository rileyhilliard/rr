//go:build !windows

package sshutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errLostHost   = errors.New("another run has the host")
	errUnrecorded = errors.New("the command can't be recorded")
)

// newJobDir returns an empty record with its key in place.
func newJobDir(t *testing.T) JobDir {
	t.Helper()
	dir := JobDir{Path: t.TempDir(), Key: NewJobKey(), Refused: errLostHost, Unrecorded: errUnrecorded}
	require.NoError(t, exec.Command("sh", "-c", dir.CreateKey()).Run())
	return dir
}

func (d JobDir) files(t *testing.T, kind string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(d.Path, kind+".*"))
	require.NoError(t, err)
	return files
}

// runJobsCommand runs CheckJobs or StopJobs the way a host does, under login,
// and returns its exit code.
func runJobsCommand(t *testing.T, login []string, command string, env ...string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, login[0], append(login[1:], "-c", command)...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		require.NoError(t, err, string(out))
	}
	assert.Empty(t, string(out))
	return cmd.ProcessState.ExitCode()
}

// Whoever wants the host next has to know whether a command of the last run is
// still there, and be able to stop it, however little the command cooperates.
// What a finished command left running on purpose isn't anybody's business.
func TestJobs_CheckAndStop(t *testing.T) {
	const noPS = "#!/bin/sh\nexit 1\n"
	tests := []struct {
		name    string
		command string        // prints the pid of another process
		started time.Duration // how long ago the record says it started
		over    bool          // its shell exits by itself
		stopped bool          // the record says its shell was told to stop
		noPS    bool
		check   int
		stop    int
		// What's left after the stop.
		shellRuns, otherRuns bool
	}{
		{name: "running", command: `sleep 60 >/dev/null 2>&1 & echo $!; wait; :`, check: JobsRunning, stop: JobsStopped},
		{name: "ignores SIGTERM", command: `trap "" TERM INT; sleep 60 >/dev/null 2>&1 & echo $!; while :; do sleep 1; done`, check: JobsRunning, stop: JobsStopped},
		{name: "process in a group of its own", command: `bash -c "set -m; sleep 60 >/dev/null 2>&1 & echo \$!; wait" 2>/dev/null; :`, check: JobsRunning, stop: JobsStopped},
		{name: "finished, left a process in the background", command: `sleep 60 >/dev/null 2>&1 & echo $!`, over: true, otherRuns: true},
		{name: "told to stop, left a process that ignores it", command: `sleep 60 >/dev/null 2>&1 & echo $!`, over: true, stopped: true, check: JobsRunning, stop: JobsStopped},
		{name: "another process has its pid now", command: `sleep 60 >/dev/null 2>&1 & echo $!; wait; :`, started: time.Hour, shellRuns: true, otherRuns: true},
		{name: "the host can't tell how old it is", command: `sleep 60 >/dev/null 2>&1 & echo $!; wait; :`, noPS: true, check: JobsRunning, shellRuns: true, otherRuns: true},
	}
	for _, login := range hostShells(t) {
		for _, tt := range tests {
			t.Run(filepath.Base(login[0])+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				dir := newJobDir(t)
				shell, other := startShell(t, tt.command, &syscall.SysProcAttr{Setpgid: true})
				if tt.over {
					assertRunning(t, "the shell", shell, false)
				}
				// The record of an earlier job that's long over doesn't get in the way.
				writeJob(t, dir, "over", 999999, time.Now())
				writeJob(t, dir, "this", shell, time.Now().Add(-tt.started))
				if tt.stopped {
					require.NoError(t, os.WriteFile(filepath.Join(dir.Path, fmt.Sprintf("stopped.%d", shell)), nil, 0o600))
				}
				var env []string
				if tt.noPS {
					bin := t.TempDir()
					writeExecutable(t, filepath.Join(bin, "ps"), noPS)
					env = []string{"PATH=" + bin + ":" + os.Getenv("PATH")}
				}
				word := fmt.Sprintf("%q", dir.Path)

				assert.Equal(t, tt.check, runJobsCommand(t, login, CheckJobs(word), env...), "check")
				assert.Len(t, dir.files(t, "key"), 1, "a check changes nothing")
				assert.Equal(t, tt.stop, runJobsCommand(t, login, StopJobs(word), env...), "stop")
				assertRunning(t, "the shell", shell, tt.shellRuns)
				assertRunning(t, "the other process", other, tt.otherRuns)
				assert.Empty(t, dir.files(t, "key"), "nothing starts here any more")
			})
		}
	}
}

func writeJob(t *testing.T, dir JobDir, name string, pid int, started time.Time) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir.Path, "job."+name), []byte(fmt.Sprintf("%d %d\n", pid, started.Unix())), 0o600))
}

// When a job can't be stopped, its run keeps the host, and may go on using it.
func TestStopJobs_CannotStop(t *testing.T) {
	dir := newJobDir(t)
	shell, _ := startShell(t, `sleep 60 >/dev/null 2>&1 & echo $!; wait; :`, &syscall.SysProcAttr{Setpgid: true})
	writeJob(t, dir, "this", shell, time.Now())
	key := dir.files(t, "key")

	// A kill that's refused, as for another user's process.
	script := strings.Replace(StopJobs(fmt.Sprintf("%q", dir.Path)), "exec 2>/dev/null;", "kill() { return 0; }; exec 2>/dev/null;", 1)
	assert.Equal(t, JobsRunning, runJobsCommand(t, []string{"/bin/sh"}, script))
	assertRunning(t, "the shell", shell, true)
	assert.Equal(t, key, dir.files(t, "key"))
}

// A lock dir can have any name, and nobody may have used the host yet.
func TestJobs_NothingOnRecord(t *testing.T) {
	for _, login := range hostShells(t) {
		for name, path := range map[string]string{
			"empty":              t.TempDir(),
			"missing":            filepath.Join(t.TempDir(), "gone"),
			"spaces and a quote": filepath.Join(t.TempDir(), "it's  here"),
		} {
			t.Run(filepath.Base(login[0])+"/"+name, func(t *testing.T) {
				assert.Zero(t, runJobsCommand(t, login, CheckJobs(fmt.Sprintf("%q", path))))
				assert.Zero(t, runJobsCommand(t, login, StopJobs(fmt.Sprintf("%q", path))))
			})
		}
	}
}

// A command is on record from before it starts until the next one starts.
func TestExecStreamContext_RecordsJob(t *testing.T) {
	client := startExecServer(t)
	dir := newJobDir(t)
	client.RecordJobs(dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	run := func(command string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code, err := client.ExecStreamContext(ctx, command, &stdout, &stderr)
		require.NoError(t, err)
		assert.Zero(t, code)
		assert.Empty(t, stderr.String())
		return strings.TrimSpace(stdout.String())
	}
	show := fmt.Sprintf(`echo $$; cat %q/job.*`, dir.Path)

	for range 2 {
		pid, record, _ := strings.Cut(run(show), "\n")
		recorded, started, _ := strings.Cut(record, " ")
		assert.Equal(t, pid, recorded, "one job on record, this one: %q", record)
		assert.Regexp(t, `^\d{10}$`, started)
	}

	client.RecordJobs(JobDir{})
	run("true")
	assert.Len(t, dir.files(t, "job"), 1, "no more jobs recorded")
}

// A run that lost the host, because this machine slept for example, doesn't
// start another command there. Nor does one whose command can't be recorded,
// on a full disk for example: nobody could tell that it runs.
func TestRecordedJob_Refused(t *testing.T) {
	stream := func(c *Client, command string) error {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var stdout, stderr bytes.Buffer
		_, err := c.ExecStreamContext(ctx, command, &stdout, &stderr)
		assert.Empty(t, stdout.String()+stderr.String())
		return err
	}
	tty := func(c *Client, command string) error {
		_, err := c.ExecTTYContext(context.Background(), command, TTYOptions{Output: io.Discard})
		return err
	}
	program := func(c *Client, command string) error {
		wrapped, done := c.RecordedProgram("sh")
		out, err := exec.Command("sh", "-c", wrapped+" -c '"+command+"'").CombinedOutput()
		if refused := done(string(out)); refused != nil {
			assert.Error(t, err)
			return refused
		}
		return err
	}
	reasons := []struct {
		name   string
		become func(t *testing.T, dir JobDir)
		want   error
	}{
		{"the key is gone", func(t *testing.T, dir JobDir) {
			require.NoError(t, os.Remove(dir.files(t, "key")[0]))
		}, errLostHost},
		{"the directory is gone", func(t *testing.T, dir JobDir) {
			require.NoError(t, os.RemoveAll(dir.Path))
		}, errLostHost},
		{"it can't be recorded", func(t *testing.T, dir JobDir) {
			if os.Getuid() == 0 {
				t.Skip("root can write anywhere")
			}
			require.NoError(t, os.Chmod(dir.Path, 0o500))
			t.Cleanup(func() { _ = os.Chmod(dir.Path, 0o700) })
		}, errUnrecorded},
	}
	for name, run := range map[string]func(*Client, string) error{"command": stream, "TTY command": tty, "program": program} {
		for _, reason := range reasons {
			t.Run(name+"/"+reason.name, func(t *testing.T) {
				client := startExecServer(t)
				dir := newJobDir(t)
				client.RecordJobs(dir)
				ran := filepath.Join(t.TempDir(), "ran")

				require.NoError(t, run(client, "true"))
				reason.become(t, dir)
				assert.Equal(t, reason.want, run(client, fmt.Sprintf("echo ok > %q", ran)))
				assert.NoFileExists(t, ran)
			})
		}
	}
}

// A TTY command that exits with the code of a refusal wasn't refused.
func TestExecTTYContext_ExitCodeOfARefusal(t *testing.T) {
	client := startExecServer(t)
	client.RecordJobs(newJobDir(t))
	code, err := client.ExecTTYContext(context.Background(), fmt.Sprintf("exit %d", ttyRefused), TTYOptions{Output: io.Discard})
	require.NoError(t, err)
	assert.Equal(t, ttyRefused, code)
}

// After a Ctrl+C the run ends, but its command may still be cleaning up. rr has
// to know that, and when it's over.
func TestLeftRunning(t *testing.T) {
	old := interruptGrace
	interruptGrace = 300 * time.Millisecond
	t.Cleanup(func() { interruptGrace = old })

	t.Run("still cleaning up", func(t *testing.T) {
		client := startExecServer(t)
		client.RecordJobs(newJobDir(t))
		leftRunning := func() bool {
			left, err := client.LeftRunning()
			return assert.NoError(t, err) && left
		}
		pid, _, stop := startWatched(t, client, `trap "" INT; echo $$; sleep 60; :`)
		assert.False(t, leftRunning(), "nothing was canceled")
		stop()
		require.Eventually(t, leftRunning, 10*time.Second, 50*time.Millisecond)
		require.NoError(t, syscall.Kill(-pid, syscall.SIGKILL))
		require.Eventually(t, func() bool { return !leftRunning() }, 10*time.Second, 50*time.Millisecond)
	})

	t.Run("stopped in time", func(t *testing.T) {
		client := startExecServer(t)
		client.RecordJobs(newJobDir(t))
		ctx, cancel := context.WithCancel(context.Background())
		stdout := &sharedBuffer{}
		done := make(chan error, 1)
		go func() {
			_, err := client.ExecStreamContext(ctx, `echo $$; sleep 60`, stdout, io.Discard)
			done <- err
		}()
		waitForPID(t, stdout)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		left, err := client.LeftRunning()
		require.NoError(t, err)
		assert.False(t, left)

		client.Close()
		cancelled := &recordedJob{record: &client.jobs, dir: client.jobs.dir}
		cancelled.leave()
		_, err = client.LeftRunning()
		assert.Error(t, err, "nobody to ask")
	})
}

// A connection that drops makes the host stop the command. Until its last
// process is gone, one that ignores SIGTERM, the job isn't over, although its
// login shell is.
func TestLostConnection_JobRunsUntilItIsStopped(t *testing.T) {
	client := startExecServer(t)
	dir := newJobDir(t)
	client.RecordJobs(dir)
	stdout := &sharedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, _ = client.ExecStreamContext(ctx, `sh -c "trap \"\" TERM; echo \$\$; while :; do sleep 0.1; done"; :`, stdout, io.Discard)
	}()
	stubborn := waitForPID(t, stdout)
	waitForWatcher(t, client)
	client.Close()

	require.Eventually(t, func() bool { return len(dir.files(t, "stopped")) == 1 }, 10*time.Second, 5*time.Millisecond)
	check := CheckJobs(fmt.Sprintf("%q", dir.Path))
	deadline := time.Now().Add(20 * time.Second)
	for running(stubborn) {
		require.True(t, time.Now().Before(deadline), "pid %d was told to stop and never killed", stubborn)
		if runJobsCommand(t, []string{"/bin/sh"}, check) != JobsRunning {
			assert.False(t, running(stubborn), "said to be over while pid %d runs", stubborn)
			break
		}
	}
	assert.Zero(t, runJobsCommand(t, []string{"/bin/sh"}, check))
}

// Closing a PTY hangs up on its command, whether rr was stopped or died. That
// ends the login shell, but not a command that ignores it: the job isn't over.
func TestTTYJob_RunsOnAfterTheHangup(t *testing.T) {
	for name, end := range map[string]func(cancel func(), client *Client){
		"canceled":        func(cancel func(), _ *Client) { cancel() },
		"connection lost": func(_ func(), client *Client) { client.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			client := startExecServer(t)
			dir := newJobDir(t)
			client.RecordJobs(dir)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stdout := &sharedBuffer{}
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = client.ExecTTYContext(ctx, `sh -c "trap \"\" HUP; echo \$\$; while :; do sleep 0.1; done"; :`, TTYOptions{Output: stdout})
			}()
			stubborn := waitForPID(t, stdout)
			login, err := syscall.Getpgid(stubborn)
			require.NoError(t, err)
			end(cancel, client)
			<-done
			// The test's host has no PTY to hang up.
			require.NoError(t, syscall.Kill(login, syscall.SIGKILL))
			assertRunning(t, "the login shell", login, false)

			word := fmt.Sprintf("%q", dir.Path)
			assertRunning(t, "the command", stubborn, true)
			assert.Equal(t, JobsRunning, runJobsCommand(t, []string{"/bin/sh"}, CheckJobs(word)))
			assert.Equal(t, JobsStopped, runJobsCommand(t, []string{"/bin/sh"}, StopJobs(word)))
			assertRunning(t, "the command", stubborn, false)
		})
	}
}

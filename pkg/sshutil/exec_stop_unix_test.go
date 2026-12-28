//go:build !windows

package sshutil

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// startExecServer returns a Client whose commands really run, the way sshd
// runs them without a PTY: each in its own session and process group, with
// signals delivered to the group. Closing the session leaves them running.
func startExecServer(t *testing.T) *Client {
	t.Helper()
	return execServer{}.start(t)
}

// execServer is a host whose sshd behaves in ways that vary.
type execServer struct {
	maxSessions   int32  // 0 for no limit
	watcherLogin  string // what the login shell runs before the watcher
	ignoreSignals bool   // like OpenSSH before 8.9
}

func (s execServer) start(t *testing.T) *Client {
	t.Helper()
	var sessions atomic.Int32
	admit := func() bool {
		if sessions.Add(1) > s.maxSessions && s.maxSessions > 0 {
			sessions.Add(-1)
			return false
		}
		return true
	}
	return serveSSH(t, admit, func(ch ssh.Channel, reqs <-chan *ssh.Request) {
		var cmd *exec.Cmd
		for req := range reqs {
			switch req.Type {
			case "exec":
				var e struct{ Command string }
				_ = ssh.Unmarshal(req.Payload, &e)
				if strings.Contains(e.Command, "rr-watcher") {
					e.Command = s.watcherLogin + e.Command
				}
				cmd = exec.Command("sh", "-c", e.Command)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
				cmd.Stdin = ch
				cmd.Stdout = ch
				cmd.Stderr = ch.Stderr()
				_ = req.Reply(cmd.Start() == nil, nil)
				go func() {
					_ = cmd.Wait()
					status := uint32(cmd.ProcessState.ExitCode())
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
					sessions.Add(-1)
					_ = ch.Close()
				}()
			case "signal":
				if s.ignoreSignals {
					continue
				}
				var sig struct{ Name string }
				_ = ssh.Unmarshal(req.Payload, &sig)
				number := map[string]syscall.Signal{"INT": syscall.SIGINT, "KILL": syscall.SIGKILL}[sig.Name]
				_ = syscall.Kill(-cmd.Process.Pid, number)
			default:
				_ = req.Reply(true, nil)
			}
		}
	})
}

// A command whose deadline passes leaves nothing running on the host, even
// when it ignores SIGINT or left a process in the background, which a shell
// starts with SIGINT ignored. A cancel (Ctrl+C) only interrupts the command,
// so its cleanup can finish, but clears what it left behind if it exits in time.
func TestExecStreamContext_StopsCommand(t *testing.T) {
	old := interruptGrace
	interruptGrace = 500 * time.Millisecond
	t.Cleanup(func() { interruptGrace = old })

	tests := []struct {
		name    string
		command string // prints the pid to look for
		cancel  bool
		running bool
	}{
		{name: "deadline, ignores SIGINT", command: `trap "" INT; echo $$; sleep 60`},
		{name: "deadline, background process holding the output", command: `sleep 60 & echo $!; wait`},
		{name: "deadline, detached background process", command: `sleep 60 >/dev/null 2>&1 & echo $!; wait`},
		{name: "deadline, background process in a group of its own", command: `bash -c "set -m; sleep 60 >/dev/null 2>&1 & echo \$!; wait"`},
		{name: "cancel, ignores SIGINT", command: `trap "" INT; echo $$; sleep 60`, cancel: true, running: true},
		{name: "cancel, background process holding the output", command: `sleep 60 & echo $!; wait`, cancel: true},
		{name: "cancel, detached background process", command: `sleep 60 >/dev/null 2>&1 & echo $!; wait`, cancel: true},
		{name: "cancel, background process in a group of its own", command: `bash -c "set -m; sleep 60 >/dev/null 2>&1 & echo \$!; wait"`, cancel: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := startExecServer(t)
			ctx, stop := context.WithTimeout(context.Background(), 300*time.Millisecond)
			wantErr := context.DeadlineExceeded
			if tt.cancel {
				stop()
				ctx, stop = context.WithCancel(context.Background())
				time.AfterFunc(300*time.Millisecond, stop)
				wantErr = context.Canceled
			}
			defer stop()

			var stdout, stderr sharedBuffer // a cancelled command can still be writing
			_, err := client.ExecStreamContext(ctx, tt.command, &stdout, &stderr)
			require.ErrorIs(t, err, wantErr)
			assert.Empty(t, stderr.String())

			pid, err := strconv.Atoi(strings.TrimSpace(stdout.String()))
			require.NoError(t, err)
			alive := func() bool { return syscall.Kill(pid, 0) == nil }
			if tt.running {
				assert.True(t, alive())
				require.NoError(t, syscall.Kill(-pid, syscall.SIGKILL))
				return
			}
			assert.Eventually(t, func() bool { return !alive() }, 5*time.Second, 20*time.Millisecond, "pid %d is still running", pid)
		})
	}
}

// Parallel dependencies share a connection, so one's deadline must not stop
// the other.
func TestExecStreamContext_DeadlineSparesOtherCommands(t *testing.T) {
	client := startExecServer(t)
	other := make(chan int, 1)
	started := make(chan struct{})
	go func() {
		var once sync.Once
		code, _ := client.ExecStream("echo started; sleep 2; exit 7", writerFunc(func(p []byte) (int, error) {
			once.Do(func() { close(started) })
			return len(p), nil
		}), io.Discard)
		other <- code
	}()
	<-started

	ctx, stop := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer stop()
	_, err := client.ExecStreamContext(ctx, "sleep 60", io.Discard, io.Discard)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, 7, <-other)
}

// sharedBuffer is a bytes.Buffer that can be read while it's written.
type sharedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *sharedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *sharedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A command with a deadline that finishes in time gives its own output and
// exit code, with nothing of how rr finds its processes.
func TestExecStreamContext_DeadlineLeavesOutputAlone(t *testing.T) {
	client := startExecServer(t)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	var stdout, stderr bytes.Buffer
	code, err := client.ExecStreamContext(ctx, "echo out; echo one >&2; printf two >&2; exit 3", &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, 3, code)
	assert.Equal(t, "out\n", stdout.String())
	assert.Equal(t, "one\ntwo", stderr.String())
}

// A deadline ends the command even while whoever reads its stderr is stuck.
func TestExecStreamContext_DeadlineWithBlockedStderr(t *testing.T) {
	old := interruptGrace
	interruptGrace = 500 * time.Millisecond
	t.Cleanup(func() { interruptGrace = old })

	client := startExecServer(t)
	ctx, stop := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer stop()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	blocked := writerFunc(func(p []byte) (int, error) {
		<-release
		return len(p), nil
	})

	var stdout sharedBuffer
	done := make(chan error, 1)
	go func() {
		_, err := client.ExecStreamContext(ctx, "echo $$; echo stuck >&2; sleep 60", &stdout, blocked)
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(10 * time.Second):
		t.Fatal("the deadline didn't end the command")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(stdout.String()))
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil }, 5*time.Second, 20*time.Millisecond)
}

// Nothing writes the output after a deadline returns, even when a background
// process in a group of its own was still printing, so the caller can read it. The race detector
// checks this, since bytes.Buffer isn't safe to share.
func TestExecStreamContext_DeadlineSettlesOutput(t *testing.T) {
	old := interruptGrace
	interruptGrace = 500 * time.Millisecond
	t.Cleanup(func() { interruptGrace = old })

	client := startExecServer(t)
	ctx, stop := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer stop()
	var stdout, stderr bytes.Buffer
	_, err := client.ExecStreamContext(ctx, `bash -c "set -m; while :; do echo tick; echo tock >&2; sleep 0.01; done & wait"`, &stdout, &stderr)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, stdout.String(), "tick")
	assert.Contains(t, stderr.String(), "tock")
}

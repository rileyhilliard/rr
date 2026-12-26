//go:build !windows

package sshutil

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"strconv"
	"strings"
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
	return serveSSH(t, func(ch ssh.Channel, reqs <-chan *ssh.Request) {
		var cmd *exec.Cmd
		for req := range reqs {
			switch req.Type {
			case "exec":
				var e struct{ Command string }
				_ = ssh.Unmarshal(req.Payload, &e)
				cmd = exec.Command("sh", "-c", e.Command)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
				cmd.Stdout = ch
				_ = req.Reply(cmd.Start() == nil, nil)
				go func() {
					_ = cmd.Wait()
					status := uint32(cmd.ProcessState.ExitCode())
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
					_ = ch.Close()
				}()
			case "signal":
				var sig struct{ Name string }
				_ = ssh.Unmarshal(req.Payload, &sig)
				number := map[string]syscall.Signal{"INT": syscall.SIGINT, "KILL": syscall.SIGKILL}[sig.Name]
				_ = syscall.Kill(-cmd.Process.Pid, number)
			}
		}
	})
}

// A command whose deadline passes leaves nothing running on the host, even
// when it ignores SIGINT or left a process in the background, which a shell
// starts with SIGINT ignored. A cancel (Ctrl+C) only interrupts it, so its
// cleanup can finish.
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
		{name: "cancel, ignores SIGINT", command: `trap "" INT; echo $$; sleep 60`, cancel: true, running: true},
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

			var stdout bytes.Buffer
			_, err := client.ExecStreamContext(ctx, tt.command, &stdout, io.Discard)
			require.ErrorIs(t, err, wantErr)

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

//go:build !windows

package parallel

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// Several subtasks share one SSH connection to a host, so these run over one.

// sshdSessions is how many sessions sshd allows on a connection by default.
const sshdSessions = 10

// sshHost is an SSH server on this machine that runs commands as sshd does:
// each in a session of its own, and no more at once than sshd allows.
type sshHost struct {
	env []string // what its commands have in their environment

	mu       sync.Mutex
	conns    []net.Conn
	sessions int
	most     int // the most sessions anyone wanted at once
}

// startSSHHost makes a host of f reachable over SSH, without a sync.
func startSSHHost(t *testing.T, f *lockFleet, name string) *sshHost {
	t.Helper()
	sshutil.StrictHostKeyChecking = false
	t.Cleanup(func() { sshutil.StrictHostKeyChecking = true })
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(key, "")
	require.NoError(t, err)
	keyFile := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(block), 0o600))
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("RR_TEST_SSH_KEY", keyFile)

	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	h := &sshHost{env: append(os.Environ(), "LOCK_ROOT="+f.roots[name])}
	t.Cleanup(func() {
		_ = listener.Close()
		h.hangUp()
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go h.serve(conn, config)
		}
	}()
	f.wrap[name] = func(sshutil.SSHClient) sshutil.SSHClient {
		client, err := sshutil.Dial(listener.Addr().String(), 10*time.Second)
		require.NoError(t, err)
		return client
	}
	return h
}

// hangUp drops every connection, as when the network goes away.
func (h *sshHost) hangUp() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, conn := range h.conns {
		_ = conn.Close()
	}
}

func (h *sshHost) serve(conn net.Conn, config *ssh.ServerConfig) {
	_, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	h.mu.Lock()
	h.conns = append(h.conns, conn)
	h.mu.Unlock()
	go func() {
		for req := range requests {
			_ = req.Reply(false, nil)
		}
	}()
	for open := range channels {
		if !h.admit() {
			_ = open.Reject(ssh.ResourceShortage, "open failed")
			continue
		}
		channel, requests, err := open.Accept()
		if err != nil {
			return
		}
		go h.runSession(channel, requests)
	}
}

func (h *sshHost) admit() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.most = max(h.most, h.sessions+1)
	if h.sessions >= sshdSessions {
		return false
	}
	h.sessions++
	return true
}

func (h *sshHost) mostSessions() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.most
}

// runSession runs the session's command until it exits, and passes signals on.
func (h *sshHost) runSession(channel ssh.Channel, requests <-chan *ssh.Request) {
	leave := sync.OnceFunc(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.sessions--
	})
	defer leave() // also for one that's closed before its command ends
	var cmd *exec.Cmd
	for req := range requests {
		switch req.Type {
		case "exec":
			var payload struct{ Command string }
			_ = ssh.Unmarshal(req.Payload, &payload)
			cmd = exec.Command("sh", "-c", payload.Command)
			cmd.Env = h.env
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			cmd.Stdin, cmd.Stdout, cmd.Stderr = channel, channel, channel.Stderr()
			_ = req.Reply(cmd.Start() == nil, nil)
			go func() {
				_ = cmd.Wait()
				status := struct{ Status uint32 }{uint32(cmd.ProcessState.ExitCode())}
				_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(status))
				leave()
				_ = channel.Close()
			}()
		case "signal":
			var sig struct{ Name string }
			_ = ssh.Unmarshal(req.Payload, &sig)
			number := map[string]syscall.Signal{"INT": syscall.SIGINT, "KILL": syscall.SIGKILL}[sig.Name]
			_ = syscall.Kill(-cmd.Process.Pid, number)
		default:
			_ = req.Reply(false, nil)
		}
	}
}

// The subtasks that ran when the connection dropped have failed, as one does on
// a host with one slot. The rest go to another host, which is said once.
func TestLanesOverSSH_LostConnectionEndsEveryLane(t *testing.T) {
	f, log := slotFleet(t, 3, "a"), newSlotLog(t)
	f.roots["b"], f.hosts["b"] = t.TempDir(), host.NewLocalHostConnection("b", f.hosts["a"]).Host
	f.giveSlots("b", 1)
	remote := startSSHHost(t, f, "a")
	f.dialing["b"] = func() { f.until("a leaves", f.requeued("a")) }
	f.startsWhenFull(log, 3, remote.hangUp)
	tasks := numberedTasks(5)
	for i := range tasks {
		tasks[i].Command = log.file.note("start:") + "; [ $(grep -c ^start: " + string(log.file) + ") -gt 3 ] || exec sleep 30"
	}
	result := f.run(t.Context(), Config{}, []string{"a", "b"}, tasks...)

	assert.Equal(t, 3, result.Failed)
	assert.Equal(t, 2, result.Passed)
	for i := range result.TaskResults {
		r := &result.TaskResults[i]
		if r.Host == "a" {
			assert.True(t, sshutil.IsConnectionLost(r.Error), "%s: %v", r.TaskName, r.Error)
		}
	}
	assert.Len(t, f.handed, 1, "a is reported once: %v", f.handed)
	assert.Equal(t, map[string]RequeueReason{"a": ConnectionLost}, f.reasons)
}

// Stopping a command takes another session, to list its processes. All lanes stop
// without needing more than sshd allows.
func TestLanesOverSSH_StopStaysWithinTheSessionLimit(t *testing.T) {
	f, log := slotFleet(t, 9, "a"), newSlotLog(t)
	remote := startSSHHost(t, f, "a")
	tasks := numberedTasks(9)
	for i := range tasks {
		tasks[i].Command = log.file.note("start:") + "; exec sleep 60"
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.startsWhenFull(log, maxLanes, cancel)
	result := f.run(ctx, Config{}, []string{"a"}, tasks...)

	ran := 0
	for i := range result.TaskResults {
		if result.TaskResults[i].Ran {
			ran++
			assert.True(t, errors.IsCode(result.TaskResults[i].Error, errors.ErrInterrupted))
		}
	}
	assert.Equal(t, maxLanes, ran)
	assert.LessOrEqual(t, remote.mostSessions(), sshdSessions)
	assert.False(t, f.isLocked("a"))
}

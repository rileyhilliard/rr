//go:build !windows

package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/logins"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

func TestLoginNotice(t *testing.T) {
	statusProject(t, "free")
	now := time.Now()
	prev := logins.Default
	logins.Default = &logins.Limiter{
		Now:    func() time.Time { return now },
		Wait:   func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil },
		Notice: prev.Notice,
	}
	t.Cleanup(func() { logins.Default = prev })
	withStructuredOutput(t)
	stderr := captureStderr(t, func() {
		for range 22 {
			_, err := host.Probe("free-ssh", 5*time.Second)
			require.NoError(t, err)
		}
	})
	events := parseEvents(t, stderr)
	require.Len(t, events, 1)
	ev := events[0]
	assert.Equal(t, "connect", ev.Phase)
	assert.Equal(t, "waiting", ev.Status)
	assert.Equal(t, "free-ssh", ev.Host)
	assert.Contains(t, ev.Details["message"], "Waiting 3s before logging in to free-ssh")
	assert.Contains(t, ev.Details["message"], "'rr run'")
	withPrettyOutput(t)
	pretty := captureStderr(t, func() { loginNotice("free-ssh", ev.Details["message"].(string)) })
	assert.Contains(t, pretty, "Waiting 3s before logging in to free-ssh")
	assert.NotContains(t, pretty, `"phase"`)
}

func TestLoginSkippedByRunAndStatus(t *testing.T) {
	statusProject(t, "hung", "free")
	now := time.Now().Add(-20 * time.Second)
	l := &logins.Limiter{Now: func() time.Time { return now }}
	for range 2 {
		turn, err := l.Before(t.Context(), "hung-ssh", false)
		require.NoError(t, err)
		turn.Finish(true)
		now = now.Add(6 * time.Second)
		turn.Closed()
	}
	report := runPsProcess(t, "status")
	require.Equal(t, 0, report.code, report.stderr)
	assert.Equal(t, []string{"hung not_answering", "free free"}, psHostStates(t, report.stdout))
	assert.Contains(t, psHostsJSON(t, report.stdout)[0]["error"], "didn't answer the last 2 times")
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	ctx.selector = host.NewSelector(map[string]config.Host{
		"hung": {SSH: []string{"hung-ssh"}},
		"free": {SSH: []string{"free-ssh"}},
	})
	ctx.selector.SetHostOrder([]string{"hung", "free"})
	stderr := captureStderr(t, func() {
		result, err := findAvailableHost(ctx, WorkflowOptions{SkipLock: true})
		require.NoError(t, err)
		ctx.Conn = result.conn
		require.Equal(t, "free", result.conn.Name)
		require.ErrorIs(t, result.hostsState[0].connErr, sshutil.ErrNoAnswer)
	})
	checkSkippedHost(t, parseEvents(t, stderr), "hung", "SSH_TIMEOUT")
}

// Interrupt status once its lock command has reached a server that won't
// answer.
func TestLoginStatusInterrupted(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() }) // a failed test may already have closed it
	alias := ln.Addr().String()
	writePsGlobalConfig(t, "version: 1\nhosts:\n  box: {ssh: ['"+alias+"'], dir: ~/app}\n")
	inProject(t, "version: 1\nhosts: [box]\n")
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(private)
	require.NoError(t, err)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	for i := range 2 {
		interruptStatus(t, ln.(*net.TCPListener), cfg)
		now := time.Now().Add(6 * time.Second)
		l := &logins.Limiter{Now: func() time.Time { return now }}
		turn, err := l.Before(t.Context(), alias, false)
		if i == 0 {
			require.NoError(t, err, "one Ctrl+C must count only once")
			turn.Finish(false)
			continue
		}
		require.ErrorIs(t, err, sshutil.ErrNoAnswer)
		assert.Contains(t, err.Error(), "last 2 times")
	}
}

func interruptStatus(t *testing.T, ln *net.TCPListener, cfg *ssh.ServerConfig) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var group sync.WaitGroup
	defer group.Wait()
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "status", "--no-strict-host-key-checking")
	cmd.Env = append(os.Environ(), runCLIEnv+"=1")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill() // usually already interrupted
		if cmd.ProcessState == nil {
			_ = cmd.Wait() // reap a child killed during cleanup
		}
	})
	deadline, _ := ctx.Deadline()
	require.NoError(t, ln.SetDeadline(deadline))
	ready := make(chan string, 1)
	conn, err := ln.Accept()
	require.NoError(t, err)
	group.Go(func() { waitForStatusCommand(ctx, conn, cfg, ready) })
	select {
	case request := <-ready:
		require.Equal(t, "exec", request)
	case <-ctx.Done():
		t.Fatal("status didn't ask the host anything")
	}
	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	require.Error(t, cmd.Wait())
	require.NoError(t, ctx.Err())
}

func waitForStatusCommand(ctx context.Context, conn net.Conn, cfg *ssh.ServerConfig, ready chan<- string) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() }) // unblock a handshake on failure
	defer stop()
	_, sessions, requests, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return // the parent stopped the test
	}
	go ssh.DiscardRequests(requests)
	session, ok := <-sessions
	if !ok {
		return
	}
	_, reqs, err := session.Accept()
	if err != nil {
		return // the client has gone
	}
	if req, ok := <-reqs; ok {
		ready <- req.Type
		<-ctx.Done()
	}
}

// Ctrl+C has to end the wait itself. Going on to the next host or to a local
// fallback would run the command the user just stopped.
func TestLoginWaitInterrupted(t *testing.T) {
	for name, hosts := range map[string][]string{"one host": {"busy"}, "several hosts": {"busy", "free"}} {
		t.Run(name, func(t *testing.T) {
			statusProject(t, hosts...)
			resolved, err := config.LoadResolved(Config())
			require.NoError(t, err)
			for range 20 {
				turn, err := logins.Default.Before(t.Context(), "busy-ssh", true)
				require.NoError(t, err)
				turn.Finish(true)
			}
			mode := config.LocalFallbackOnUnreachable
			resolved.Project.LocalFallback = &mode
			withStructuredOutput(t)
			ctx := &WorkflowContext{Resolved: resolved}
			ctx.ctx, ctx.cancel = context.WithCancel(t.Context())
			t.Cleanup(ctx.Close)
			prev := logins.Default
			logins.Default = &logins.Limiter{Notice: func(string, string) { ctx.cancel() }}
			t.Cleanup(func() { logins.Default = prev })

			stderr := captureStderr(t, func() { err = connectRemote(ctx, WorkflowOptions{SkipLock: true}) })
			require.True(t, errors.IsCode(err, errors.ErrInterrupted), "got %v", err)
			require.ErrorIs(t, err, context.Canceled)
			assert.Contains(t, err.Error(), "Stopped connecting to 'busy'")
			assert.Nil(t, ctx.Conn)
			assert.NotContains(t, stderr, "free")
		})
	}
}

// Two misses are on record, but the pause is over and the host works again.
func TestStatus_RecoveredHost(t *testing.T) {
	statusProject(t, "free")
	now := time.Now().Add(-40 * time.Second)
	l := &logins.Limiter{Now: func() time.Time { return now }}
	for range 2 {
		turn, err := l.Before(t.Context(), "free-ssh", false)
		require.NoError(t, err)
		turn.Finish(true)
	}
	got := runPsProcess(t, "status")
	require.Equal(t, 0, got.code, got.stderr)
	var env struct{ Data StatusOutput }
	require.NoError(t, json.Unmarshal([]byte(got.stdout), &env))
	assert.Equal(t, &Selected{Host: "free", Alias: "free-ssh"}, env.Data.Selected)
	require.Len(t, env.Data.Hosts[0].Aliases, 1)
	alias := env.Data.Hosts[0].Aliases[0]
	assert.Equal(t, "connected", alias.Status, alias.Error)
	assert.NotEmpty(t, alias.Latency)
	assert.Len(t, loginRecords(t, "login"), 3, "status logs in once for a host with one address")
}

// loginRecords lists the records of one kind that rr keeps in HOME.
func loginRecords(t *testing.T, kind string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(os.Getenv("HOME"), ".rr", "logins", "*."+kind))
	require.NoError(t, err)
	return files
}

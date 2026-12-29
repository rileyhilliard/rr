package integration

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// maxSessions is sshd's default MaxSessions, which the test server keeps.
const maxSessions = 10

// printShellAndJob prints its shell's pid and that of a background process in
// a group of its own, then keeps running.
const printShellAndJob = "set -m; sleep 60 >/dev/null 2>&1 & echo $$ $!; wait"

// The case #235 is about: a killed rr can't stop what it started, so the
// host has to.
func TestKilledRR_StopsRemoteCommand(t *testing.T) {
	RequireSSH(t)
	bin := buildRRBinary(t) // before HOME changes, or go build fills the new one
	observer := GetSSHConnection(t)
	RequireRemoteRsync(t, observer)
	waitForWatchers(t, observer, false)
	home := setupParallelSSHHome(t)
	seedKnownHosts(t, home)

	dir := observer.Host.Dir
	t.Cleanup(func() {
		CleanupRemoteDir(t, observer, dir)
		CleanupRemoteDir(t, observer, dir+"-locks")
	})
	globalCfg := fmt.Sprintf("version: 1\nhosts:\n  h:\n    ssh: [%s]\n    dir: %s\n", parallelTestAlias, dir)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".rr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".rr", "config.yaml"), []byte(globalCfg), 0o644))
	project := TempSyncDirWithFiles(t, map[string]string{
		".rr.yaml": fmt.Sprintf("version: 1\nhost: h\nlock:\n  dir: %s-locks\n", dir),
	})

	stdout := &lockedBuffer{}
	rr := exec.Command(bin, "run", printShellAndJob)
	rr.Dir = project
	rr.Env = append(os.Environ(), "HOME="+home)
	rr.Stdout, rr.Stderr = stdout, os.Stderr
	require.NoError(t, rr.Start())
	t.Cleanup(func() { _ = rr.Process.Kill() })

	pids := strings.Fields(waitForLine(t, stdout))
	require.Len(t, pids, 2)
	killRemoteAtEnd(t, observer, pids...)
	waitForWatchers(t, observer, true)

	require.NoError(t, rr.Process.Kill())
	_ = rr.Wait()

	for i, what := range []string{"the command", "its background process"} {
		assert.Eventually(t, func() bool { return !remoteRunning(t, observer, pids[i]) },
			15*time.Second, 200*time.Millisecond, "%s (pid %s) outlived rr", what, pids[i])
	}
}

// rr can die before the watcher is up (#351). Here it never is, because the
// connection has no session left for it.
func TestClosedConnection_StopsCommandWithoutWatcher(t *testing.T) {
	observer := GetSSHConnection(t)
	waitForWatchers(t, observer, false)
	client := dialSecond(t)
	for range maxSessions - 1 {
		_, err := client.NewSession()
		require.NoError(t, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stdout := &lockedBuffer{}
	done := make(chan error, 1)
	go func() {
		_, err := client.ExecStreamContext(ctx, printShellAndJob, stdout, io.Discard)
		done <- err
	}()
	pids := strings.Fields(waitForLine(t, stdout))
	require.Len(t, pids, 2)
	killRemoteAtEnd(t, observer, pids...)

	client.Close()
	assert.True(t, sshutil.IsConnectionLost(<-done))
	for i, what := range []string{"the command", "its background process"} {
		assert.Eventually(t, func() bool { return !remoteRunning(t, observer, pids[i]) },
			15*time.Second, 200*time.Millisecond, "%s (pid %s) outlived the connection", what, pids[i])
	}
}

// What a finished command left running was left on purpose.
func TestClosedConnection_SparesBackgroundProcessOfFinishedCommand(t *testing.T) {
	observer := GetSSHConnection(t)
	waitForWatchers(t, observer, false)
	client := dialSecond(t)
	dir := observer.Host.Dir
	EnsureRemoteDir(t, observer, dir)
	t.Cleanup(func() { CleanupRemoteDir(t, observer, dir) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stdout := &lockedBuffer{}
	done := make(chan error, 1)
	go func() {
		code, err := client.ExecStreamContext(ctx, "sleep 60 >/dev/null 2>&1 & echo $!; while [ ! -e "+dir+"/finish ]; do sleep 0.1; done", stdout, io.Discard)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit code %d", code)
		}
		done <- err
	}()
	pid := waitForLine(t, stdout)
	killRemoteAtEnd(t, observer, pid)
	waitForWatchers(t, observer, true)
	CreateRemoteFile(t, observer, dir+"/finish", "")
	require.NoError(t, <-done)

	client.Close()
	waitForWatchers(t, observer, false)
	assert.True(t, remoteRunning(t, observer, pid), "the background process was stopped")
}

// rr stops waiting for a command that's still cleaning up after Ctrl+C, and
// its exit must not cut that short.
func TestClosedConnection_SparesCleanupAfterCancel(t *testing.T) {
	observer := GetSSHConnection(t)
	waitForWatchers(t, observer, false)
	client := dialSecond(t)
	dir := observer.Host.Dir
	EnsureRemoteDir(t, observer, dir)
	t.Cleanup(func() { CleanupRemoteDir(t, observer, dir) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stdout := &lockedBuffer{}
	done := make(chan error, 1)
	go func() {
		_, err := client.ExecStreamContext(ctx, `trap "" INT; echo $$; sleep 7; echo ok > `+dir+"/cleaned", stdout, io.Discard)
		done <- err
	}()
	killRemoteAtEnd(t, observer, waitForLine(t, stdout))
	waitForWatchers(t, observer, true)

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	client.Close()
	assert.Eventually(t, func() bool { return RemoteFileExists(t, observer, dir+"/cleaned") },
		15*time.Second, 200*time.Millisecond, "the cleanup was cut short")
}

// Commands that run at once share a connection, whose sessions sshd limits.
// The watcher takes one, and has to give it back when a command needs it.
func TestExecStreamContext_WatcherLeavesSessionsToCommands(t *testing.T) {
	observer := GetSSHConnection(t)
	waitForWatchers(t, observer, false)
	client := dialSecond(t)
	dir := observer.Host.Dir
	EnsureRemoteDir(t, observer, dir)
	t.Cleanup(func() { CleanupRemoteDir(t, observer, dir) })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// Each command runs until all of them do, or the test has cleaned up.
	command := fmt.Sprintf(`cd %s; : > $$; while [ -d %s ] && [ "$(ls | wc -l)" -lt %d ]; do sleep 0.1; done`, dir, dir, maxSessions)
	var wg sync.WaitGroup
	run := func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, err := client.ExecStreamContext(ctx, command, io.Discard, io.Discard)
			if !assert.NoError(t, err) {
				cancel() // the others would wait for this one
			}
			assert.Zero(t, code)
		}()
	}
	run()
	waitForWatchers(t, observer, true)
	for range maxSessions - 1 {
		run()
	}
	wg.Wait()
	waitForWatchers(t, observer, false)
}

// dialSecond opens a connection of its own to the test server, for a test to
// drop. GetSSHConnection has to be called first: it sets up host key checking.
func dialSecond(t *testing.T) *sshutil.Client {
	t.Helper()
	client, err := sshutil.Dial(GetTestSSHHost(), 10*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	return client
}

// waitForLine waits for a command to print a line and returns it.
func waitForLine(t *testing.T, stdout *lockedBuffer) string {
	t.Helper()
	require.Eventually(t, func() bool { return strings.HasSuffix(stdout.String(), "\n") }, time.Minute, 20*time.Millisecond, "the command printed nothing")
	return strings.TrimSpace(stdout.String())
}

// waitForWatchers waits until the host does, or doesn't, have a watcher
// running.
func waitForWatchers(t *testing.T, observer *host.Connection, want bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		stdout, _, _, err := observer.Client.Exec("ps -A -o args= | grep '[r]r-watcher'")
		return err == nil && len(stdout) > 0 == want
	}, 15*time.Second, 50*time.Millisecond, "watcher on the host: want %t", want)
}

func remoteRunning(t *testing.T, observer *host.Connection, pid string) bool {
	t.Helper()
	_, _, code, err := observer.Client.Exec("kill -0 " + pid)
	require.NoError(t, err)
	return code == 0
}

func killRemoteAtEnd(t *testing.T, observer *host.Connection, pids ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, pid := range pids {
			_, _, _, _ = observer.Client.Exec(fmt.Sprintf("kill -KILL -%s %s", pid, pid))
		}
	})
}

// lockedBuffer collects output that's read while it's still being written.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

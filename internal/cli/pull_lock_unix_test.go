//go:build !windows

package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/logins"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// pullTestHost is a remote host for a run that pulls: an SSH server in this
// process that really runs its commands, a project configured to use it, and
// a scripted rsync standing in for the transfer. It notes which events the
// run had written when the host's lock was removed.
type pullTestHost struct {
	lockDir    string
	eventsFile string // the run's stderr
	scriptedRsync
	onFree func() // called when the lock is removed, before rr hears of it

	mu            sync.Mutex
	locked        bool
	eventsAtFree  string
	timesReleased int
}

// scriptedRsync is where a shell script standing in for rsync leaves its pid,
// while it runs, and the signals it got.
type scriptedRsync struct{ pidFile, signalFile string }

// scriptRsync puts a shell script that runs body first on PATH as rsync. The
// body can use $PID_FILE and $SIGNAL_FILE.
func scriptRsync(t *testing.T, body string) scriptedRsync {
	t.Helper()
	dir := t.TempDir()
	r := scriptedRsync{pidFile: filepath.Join(dir, "pid"), signalFile: filepath.Join(dir, "signals")}
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	script := fmt.Sprintf("#!/bin/sh\nPID_FILE='%s'\nSIGNAL_FILE='%s'\n%s\n", r.pidFile, r.signalFile, body)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "rsync"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		if pid := writtenPid(r.pidFile); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return r
}

// startPullTestHost moves the test into a project whose only host is a
// pullTestHost, with rsync scripted to run rsyncBody.
func startPullTestHost(t *testing.T, rsyncBody string) *pullTestHost {
	t.Helper()
	withStructuredOutput(t)
	scratch := t.TempDir()
	lockBase := filepath.Join(scratch, "locks")
	h := &pullTestHost{
		lockDir:       filepath.Join(lockBase, "rr.lock"),
		eventsFile:    filepath.Join(scratch, "events"),
		scriptedRsync: scriptRsync(t, rsyncBody),
	}

	remoteDir := filepath.Join(scratch, "remote")
	require.NoError(t, os.MkdirAll(remoteDir, 0o755))
	writeGlobalConfig(t, fmt.Sprintf("version: 1\nhosts:\n  box:\n    ssh: [rr-pull-test]\n    dir: %s\n", remoteDir))
	writeTestSSHConfig(t, "rr-pull-test", h.serve(t))
	hang := fmt.Sprintf("echo $$ > %s; exec sleep 20", h.pidFile)
	inProject(t, `version: 1
hosts: [box]
lock:
  dir: `+lockBase+`
tasks:
  prep: {run: "true"}
  plain: {run: exit 3}
  report: {run: exit 3, pull: [report.txt]}
  plain-deps: {depends: [prep], run: exit 3}
  report-deps: {depends: [prep], run: exit 3, pull: [report.txt]}
  hang: {run: "`+hang+`"}
  hang-deps: {depends: [prep], run: "`+hang+`"}
`)
	return h
}

// writeTestSSHConfig maps alias to the server on addr in HOME's SSH config,
// with a key of its own so nothing depends on this machine's agent.
func writeTestSSHConfig(t *testing.T, alias string, addr *net.TCPAddr) {
	t.Helper()
	sshutil.StrictHostKeyChecking = false
	t.Cleanup(func() { sshutil.StrictHostKeyChecking = true })

	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(key, "")
	require.NoError(t, err)
	sshDir := filepath.Join(os.Getenv("HOME"), ".ssh")
	require.NoError(t, os.MkdirAll(sshDir, 0o700))
	keyFile := filepath.Join(sshDir, "id_test")
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(block), 0o600))
	config := fmt.Sprintf("Host %s\n  HostName %s\n  Port %d\n  IdentityFile %s\n  IdentitiesOnly yes\n  StrictHostKeyChecking no\n  UserKnownHostsFile /dev/null\n",
		alias, addr.IP, addr.Port, keyFile)
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "config"), []byte(config), 0o600))
}

// serve starts the SSH server and returns its address.
func (h *pullTestHost) serve(t *testing.T) *net.TCPAddr {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go h.serveConn(conn, config)
		}
	}()
	return ln.Addr().(*net.TCPAddr)
}

func (h *pullTestHost) serveConn(conn net.Conn, config *ssh.ServerConfig) {
	defer conn.Close()
	_, channels, reqs, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for newChannel := range channels {
		ch, chReqs, err := newChannel.Accept()
		if err != nil {
			return
		}
		go h.serveSession(ch, chReqs)
	}
}

// serveSession runs the session's command and checks the lock before it
// reports the exit status, so rr is still waiting on the command that
// removed the lock when the events are read. As with sshd, the command gets a
// session of its own, and the signals rr sends it.
func (h *pullTestHost) serveSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	cmd := &exec.Cmd{}
	for req := range reqs {
		if req.Type == "signal" && cmd.Process != nil {
			var payload struct{ Name string }
			_ = ssh.Unmarshal(req.Payload, &payload)
			signals := map[string]syscall.Signal{"INT": syscall.SIGINT, "KILL": syscall.SIGKILL}
			_ = syscall.Kill(-cmd.Process.Pid, signals[payload.Name])
		}
		if req.Type != "exec" {
			_ = req.Reply(false, nil)
			continue
		}
		var payload struct{ Command string }
		_ = ssh.Unmarshal(req.Payload, &payload)
		_ = req.Reply(true, nil)
		cmd = exec.Command("sh", "-c", payload.Command)
		cmd.Dir = os.Getenv("HOME") // where sshd starts a command
		cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		_ = cmd.Start()
		go func() {
			_ = cmd.Wait()
			h.noteLock()
			code := cmd.ProcessState.ExitCode()
			if ended := cmd.ProcessState.Sys().(syscall.WaitStatus); ended.Signaled() {
				code = 128 + int(ended.Signal())
			}
			status := struct{ Status uint32 }{uint32(code)}
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(status))
			_ = ch.Close()
		}()
	}
}

func (h *pullTestHost) noteLock() {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := os.Stat(h.lockDir)
	wasLocked := h.locked
	h.locked = err == nil
	if wasLocked && !h.locked {
		events, _ := os.ReadFile(h.eventsFile)
		h.eventsAtFree = string(events)
		h.timesReleased++
		if h.onFree != nil {
			h.onFree()
		}
	}
}

// run calls fn with stderr going to eventsFile, and returns every event it
// wrote and the ones already written when the lock was released.
func (h *pullTestHost) run(t *testing.T, fn func()) (all, atFree []PhaseEvent) {
	t.Helper()
	events, err := os.Create(h.eventsFile)
	require.NoError(t, err)
	old := os.Stderr
	os.Stderr = events
	defer func() {
		os.Stderr = old
		_ = events.Close()
	}()
	captureStdout(t, fn)

	written, err := os.ReadFile(h.eventsFile)
	require.NoError(t, err)
	h.mu.Lock()
	defer h.mu.Unlock()
	require.Equal(t, 1, h.timesReleased, "the lock was taken and released once; events:\n%s", written)
	return parseEvents(t, string(written)), parseEvents(t, h.eventsAtFree)
}

func hasResult(events []PhaseEvent) bool {
	for _, ev := range events {
		if ev.Type == "result" {
			return true
		}
	}
	return false
}

// pullPath is one way to run a command that exits 3, with and without a pull.
type pullPath struct {
	name     string
	run      func() (int, error)
	withPull func() (int, error)
}

func pullPaths() []pullPath {
	task := func(name string) func() (int, error) {
		return func() (int, error) { return RunTask(TaskOptions{TaskName: name, SkipSync: true}) }
	}
	return []pullPath{
		{
			name: "rr run",
			run:  func() (int, error) { return Run(RunOptions{Command: "exit 3", SkipSync: true}) },
			withPull: func() (int, error) {
				return Run(RunOptions{Command: "exit 3", SkipSync: true, Pull: []string{"report.txt"}})
			},
		},
		{name: "task", run: task("plain"), withPull: task("report")},
		{name: "task with dependencies", run: task("plain-deps"), withPull: task("report-deps")},
	}
}

// A waiting run syncs with --delete as soon as it gets the lock, so the lock
// is held until the pull has finished, whether the pull worked or not.
func TestPull_HoldsLockUntilPulled(t *testing.T) {
	outcomes := []struct{ name, rsync, status string }{
		{name: "pull works", rsync: "exit 0", status: "complete"},
		{name: "pull fails", rsync: "exit 23", status: "failed"},
	}
	for _, path := range pullPaths() {
		for _, outcome := range outcomes {
			t.Run(path.name+", "+outcome.name, func(t *testing.T) {
				h := startPullTestHost(t, outcome.rsync)

				var code int
				var err error
				all, atFree := h.run(t, func() { code, err = path.withPull() })

				require.NoError(t, err)
				assert.Equal(t, 3, code, "a pull doesn't change the command's exit code")
				assert.Len(t, eventsWith(atFree, "pull", outcome.status), 1, "the pull ended before the lock was released")
				assert.False(t, hasResult(atFree), "the lock was released before the result")
				assert.True(t, hasResult(all))
			})
		}
	}
}

// With nothing to pull, the host is free as soon as the command is done,
// before rr reads the log and reports the result.
func TestPull_NothingToPullReleasesLockAtOnce(t *testing.T) {
	for _, path := range pullPaths() {
		t.Run(path.name, func(t *testing.T) {
			h := startPullTestHost(t, "exit 0")

			var code int
			var err error
			all, atFree := h.run(t, func() { code, err = path.run() })

			require.NoError(t, err)
			assert.Equal(t, 3, code)
			assert.False(t, hasResult(atFree), "the lock was released before the result")
			assert.True(t, hasResult(all))
			for _, ev := range all {
				assert.NotEqual(t, "pull", ev.Phase)
			}
		})
	}
}

// stalledRsync hangs until it's interrupted, as a transfer over a dead
// network does. It gives up on its own after about 30 seconds.
const stalledRsync = `trap 'rm -f "$PID_FILE"' EXIT
trap 'echo int >> "$SIGNAL_FILE"; exit 20' INT
echo $$ > "$PID_FILE"
i=0
while [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done`

// Ctrl+C or SIGTERM during a stalled pull stops rsync, frees the host and
// exits 130, as it does during the command. The lock's heartbeat would
// otherwise keep the host locked for as long as the pull hangs.
func TestPull_InterruptStopsPullAndFreesHost(t *testing.T) {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM, os.Interrupt}
	for i, path := range pullPaths() {
		t.Run(fmt.Sprintf("%s, %s", path.name, signals[i]), func(t *testing.T) {
			h := startPullTestHost(t, stalledRsync)
			signalSelfOnceWritten(t, h.pidFile, signals[i])

			var code int
			var err error
			start := time.Now()
			all, atFree := h.run(t, func() { code, err = path.withPull() })

			require.NoError(t, err)
			assert.Equal(t, 130, code)
			assert.Less(t, time.Since(start), 15*time.Second, "the pull was stopped, not waited out")
			assert.Equal(t, []string{"int"}, signalLines(t, h.signalFile), "rsync was asked to stop")
			assert.NoFileExists(t, h.pidFile, "rsync is gone")

			failed := eventsWith(atFree, "pull", "failed")
			require.Len(t, failed, 1, "the pull ended before the lock was released")
			assert.Contains(t, failed[0].Error, "interrupted")
			assert.False(t, hasResult(all), "an interrupted run has no result")
		})
	}
}

// Ctrl+C during the command exits 130 with no result, with or without
// dependencies.
func TestRunTask_InterruptedCommandExits130(t *testing.T) {
	for _, task := range []string{"hang", "hang-deps"} {
		t.Run(task, func(t *testing.T) {
			h := startPullTestHost(t, "exit 0")
			signalSelfOnceWritten(t, h.pidFile, os.Interrupt)

			var code int
			var err error
			all, _ := h.run(t, func() { code, err = RunTask(TaskOptions{TaskName: task, SkipSync: true}) })

			require.NoError(t, err)
			assert.Equal(t, 130, code)
			assert.False(t, hasResult(all), "an interrupted run has no result")
		})
	}
}

// Once the command and the pull are done, only the lock is left to release, so
// a signal that arrives then doesn't take the result away.
func TestPull_SignalDuringReleaseKeepsResult(t *testing.T) {
	for _, path := range pullPaths() {
		for name, run := range map[string]func() (int, error){"no pull": path.run, "pull": path.withPull} {
			t.Run(path.name+", "+name, func(t *testing.T) {
				h := startPullTestHost(t, "exit 0")
				caught := make(chan os.Signal, 1)
				signal.Notify(caught, os.Interrupt)
				t.Cleanup(func() { signal.Stop(caught) })
				h.onFree = func() {
					_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
					<-caught
					time.Sleep(50 * time.Millisecond) // for rr's own handler to cancel the run
				}

				var code int
				var err error
				all, _ := h.run(t, func() { code, err = run() })

				require.NoError(t, err)
				assert.Equal(t, 3, code)
				assert.True(t, hasResult(all))
			})
		}
	}
}

// A run on the local host copies its files with a local rsync, under this
// machine's lock. SIGTERM reaches only rr, so rr has to stop the copy.
func TestPull_InterruptStopsLocalHostCopy(t *testing.T) {
	withStructuredOutput(t)
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	t.Chdir(projectDir)
	rsync := scriptRsync(t, stalledRsync)
	signalSelfOnceWritten(t, rsync.pidFile, syscall.SIGTERM)

	start := time.Now()
	code, stderr, err := runQuietly(t, RunOptions{
		Command:  "echo hi > report.txt",
		Pull:     []string{"report.txt"},
		PullDest: t.TempDir(),
	})

	require.NoError(t, err, stderr)
	assert.Equal(t, 130, code, stderr)
	assert.Less(t, time.Since(start), 15*time.Second, "the copy was stopped, not waited out")
	assert.Equal(t, []string{"int"}, signalLines(t, rsync.signalFile), "rsync was asked to stop")
	assert.NoFileExists(t, rsync.pidFile, "rsync is gone")
	assert.False(t, lock.IsLocked(host.NewLocalHostConnection("dev", config.Host{Local: true}), lockCfg), "the host is free")

	events := parseEvents(t, stderr)
	failed := eventsWith(events, "pull", "failed")
	require.Len(t, failed, 1)
	assert.Contains(t, failed[0].Error, "The pull from '"+projectDir+"' was interrupted")
	assert.NotContains(t, failed[0].Error, "rr pull", "rr pull can't fetch from a local host")
	assert.False(t, hasResult(events), "an interrupted run has no result")
}

// signalSelfOnceWritten sends sig to this process, as the terminal or a
// supervisor would send it to rr, once path has a pid in it.
func signalSelfOnceWritten(t *testing.T, path string, sig os.Signal) {
	t.Helper()
	self, err := os.FindProcess(os.Getpid())
	require.NoError(t, err)
	// Caught here too, so a run that ended early fails its assertions
	// instead of the signal killing the test binary.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, sig)

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for writtenPid(path) == 0 {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		_ = self.Signal(sig)
	}()
	t.Cleanup(func() {
		close(stop)
		<-done
		signal.Stop(caught)
	})
}

// The JSON error of a failed rr pull has what rsync said, not only the
// meaning of its exit code.
func TestPull_ErrorCauseHasRsyncsOwnError(t *testing.T) {
	startPullTestHost(t, `echo 'rsync: [sender] send_files failed to open "/srv/secret": Permission denied (13)' >&2; exit 23`)

	var err error
	runCaptured(t, func() { err = pullCommand([]string{"secret"}, "", "", "", "", false) })

	result := ErrorToJSON(err)
	require.NotNil(t, result)
	assert.Equal(t, ErrCodeRsyncFailed, result.Code)
	assert.Equal(t, "Partial transfer due to error", result.Message)
	assert.Equal(t, `exit status 23: rsync: [sender] send_files failed to open "/srv/secret": Permission denied (13)`, result.Cause)
}

// rsync logs in on its own, so rr's connection carries no command unless Pull
// sends one. Without an answer two long pulls would pause a healthy host.
func TestPull_ReportsThatTheHostAnswered(t *testing.T) {
	startPullTestHost(t, "exit 0")
	prev := logins.Default
	t.Cleanup(func() { logins.Default = prev })
	now := time.Now()
	logins.Default = &logins.Limiter{Now: func() time.Time {
		now = now.Add(6 * time.Second) // every pull takes longer than the grace for an answer
		return now
	}}
	for range 3 {
		require.NoError(t, Pull(PullOptions{Patterns: []string{"report.txt"}, Dest: t.TempDir()}))
	}
}

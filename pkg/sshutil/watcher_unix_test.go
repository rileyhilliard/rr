//go:build !windows

package sshutil

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// ownGroupJob starts a background job in a process group of its own, prints
// the job's pid and waits for it.
const ownGroupJob = `bash -c "set -m; sleep 60 >/dev/null 2>&1 & echo \$!; wait"`

// Nothing on the host stops a command whose connection is gone, so what rr
// left there has to.
func TestExecStreamContext_LostConnectionStopsCommand(t *testing.T) {
	tests := []struct {
		name    string
		command string // prints the pid to look for
	}{
		{name: "the command", command: `echo $$; sleep 60`},
		{name: "ignores SIGTERM", command: `trap "" TERM; echo $$; while :; do sleep 1; done`},
		{name: "background process in a group of its own", command: ownGroupJob},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := startExecServer(t)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()

			stdout := &sharedBuffer{}
			done := make(chan error, 1)
			go func() {
				_, err := client.ExecStreamContext(ctx, tt.command, stdout, io.Discard)
				done <- err
			}()
			pid := waitForPID(t, stdout)
			waitForWatcher(t, client)

			client.Close()
			assert.True(t, IsConnectionLost(<-done))
			assert.Eventually(t, func() bool { return !running(pid) }, 10*time.Second, 20*time.Millisecond, "pid %d is still running", pid)
		})
	}
}

// Ctrl+C leaves a command that's still cleaning up to finish, and rr exits
// while it does.
func TestExecStreamContext_LostConnectionSparesCleanupAfterCancel(t *testing.T) {
	old := interruptGrace
	interruptGrace = 300 * time.Millisecond
	t.Cleanup(func() { interruptGrace = old })

	client := startExecServer(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	cleaned := filepath.Join(t.TempDir(), "cleaned")

	stdout := &sharedBuffer{}
	done := make(chan error, 1)
	go func() {
		_, err := client.ExecStreamContext(ctx, fmt.Sprintf(`trap "" INT; echo $$; sleep 2; echo ok > %q`, cleaned), stdout, io.Discard)
		done <- err
	}()
	waitForPID(t, stdout)
	waitForWatcher(t, client)

	stop()
	require.ErrorIs(t, <-done, context.Canceled)
	client.Close()
	assert.Eventually(t, func() bool {
		_, err := os.Stat(cleaned)
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "the cleanup was cut short")
}

// A second Ctrl+C, or a kill, ends rr while it's still giving the command time
// to clean up. Then nobody is waiting for that any more.
func TestExecStreamContext_LostConnectionDuringCancelStopsCommand(t *testing.T) {
	client := startExecServer(t)
	pid, stdout, stop := startWatched(t, client, `trap "echo cleaning" INT; echo $$; while :; do sleep 0.1; done`)

	stop()
	require.Eventually(t, func() bool { return strings.Contains(stdout.String(), "cleaning") }, 5*time.Second, 5*time.Millisecond)
	client.Close()
	assert.Eventually(t, func() bool { return !running(pid) }, 10*time.Second, 20*time.Millisecond, "pid %d is still running", pid)
}

// On a host with no session to spare, a command gets the watcher's, however
// long the watcher takes to let go of it.
func TestWatcher_LeavesItsSessionToCommands(t *testing.T) {
	old := interruptGrace
	interruptGrace = 50 * time.Millisecond
	t.Cleanup(func() { interruptGrace = old })

	slowLogin := execServer{maxSessions: 2, watcherLogin: "sleep 1; ", ignoreSignals: true}
	stuckLogin := execServer{maxSessions: 2, watcherLogin: "sleep 60; "}
	exec := func(c *Client) (int, error) {
		_, _, code, err := c.Exec("exit 3")
		return code, err
	}
	stream := func(c *Client) (int, error) {
		return c.ExecStreamContext(context.Background(), "exit 3", io.Discard, io.Discard)
	}
	tty := func(c *Client) (int, error) {
		return c.ExecTTYContext(context.Background(), "exit 3", TTYOptions{})
	}
	tests := []struct {
		name   string
		server execServer
		run    func(*Client) (int, error)
	}{
		{name: "Exec, slow login shell", server: slowLogin, run: exec},
		{name: "ExecStreamContext, slow login shell", server: slowLogin, run: stream},
		{name: "ExecTTYContext, slow login shell", server: slowLogin, run: tty},
		{name: "ExecStreamContext, stuck login shell", server: stuckLogin, run: stream},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := tt.server.start(t)
			startWatched(t, client, "echo $$; sleep 60")

			withTimeout(t, "the command", func() {
				code, err := tt.run(client)
				assert.NoError(t, err)
				assert.Equal(t, 3, code)
			})
		})
	}
}

// Ctrl+C ends the wait for the watcher's session.
func TestExecStreamContext_CancelWhileWaitingForSession(t *testing.T) {
	client := execServer{maxSessions: 2, watcherLogin: "sleep 60; ", ignoreSignals: true}.start(t)
	startWatched(t, client, "echo $$; sleep 60")

	waiting, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	withTimeout(t, "the cancel", func() {
		code, err := client.ExecStreamContext(waiting, "true", io.Discard, io.Discard)
		assert.Equal(t, context.DeadlineExceeded, err)
		assert.Equal(t, 130, code)
	})
}

// Dropbear runs a connection's commands and the watcher in one process group.
func TestWatchCommand_SharedGroup(t *testing.T) {
	group, finished := startShell(t, `sleep 60 >/dev/null 2>&1 & echo $!`, &syscall.SysProcAttr{Setpgid: true})
	shared := &syscall.SysProcAttr{Setpgid: true, Pgid: group}
	shell, background := startShell(t, `trap "" TERM; sleep 60 >/dev/null 2>&1 & echo $!; wait`, shared)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	watcher := exec.CommandContext(ctx, "/bin/sh", "-c", watchCommand(""))
	watcher.SysProcAttr = shared
	watcher.Stdin = strings.NewReader(fmt.Sprintln(shell))
	require.NoError(t, watcher.Start())
	_ = watcher.Wait() // nobody is left to read its exit status
	require.NoError(t, ctx.Err(), "the watcher didn't end")

	assertRunning(t, "the shell", shell, false)
	assertRunning(t, "its background process", background, false)
	assertRunning(t, "the finished command's process", finished, true)
}

// rr can die before the host's watcher has heard of a command, or has even
// started (#351). What went along with the command has to stop it then.
func TestPIDReporter_GuardStopsCommand(t *testing.T) {
	const noPS = "#!/bin/sh\nexit 1\n"
	tests := []struct {
		name    string
		command string // prints the pid of its shell and of another process
		noPS    bool
		// What's left some time after sshd is gone.
		shellRuns, otherRuns bool
	}{
		{name: "command running", command: `sleep 60 >/dev/null 2>&1 & echo $$ $!; wait; :`},
		{name: "ignores SIGTERM", command: `trap "" TERM; sleep 60 >/dev/null 2>&1 & echo $$ $!; wait; :`},
		{name: "background process in a group of its own", command: `bash -c "set -m; sleep 60 >/dev/null 2>&1 & echo $$ \$!; wait" 2>/dev/null; :`},
		{name: "stubborn background process in a group of its own, and a sibling", command: `bash -c "set -m; sh -c \"trap '' TERM; exec sleep 60\" >/dev/null 2>&1 & sleep 0.6; echo $$ \$!; wait" 2>/dev/null & sleep 0.3; sh -c "sleep 60; :"; :`},
		{name: "command finished", command: `sleep 60 >/dev/null 2>&1 & echo $$ $!`, otherRuns: true},
		{name: "no ps", command: `sleep 60 >/dev/null 2>&1 & echo $$ $!; wait; :`, noPS: true, shellRuns: true, otherRuns: true},
	}
	for _, shell := range hostShells(t) {
		for _, tt := range tests {
			t.Run(filepath.Base(shell[0])+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				bin := t.TempDir()
				writeExecutable(t, filepath.Join(bin, "sh"), fmt.Sprintf("#!/bin/sh\nexec %s \"$@\"\n", strings.Join(shell, " ")))
				if tt.noPS {
					writeExecutable(t, filepath.Join(bin, "ps"), noPS)
				}

				// The login shell leads a group, and its parent stands in for sshd.
				// Bash can complain about set -m, so its own stderr is dropped.
				stdout, stderr := &sharedBuffer{}, &sharedBuffer{}
				reported := make(chan [2]int, 1)
				reporter := newPIDReporter(stderr, func(shell, guard int) { reported <- [2]int{shell, guard} })
				sshd := exec.Command("bash", "-c", `exec 3>&2 2>/dev/null; set -m; /bin/sh -c "$1" 2>&3 3>&- & exec 3>&-; set +m; wait`, "sshd", reporter.wrap(tt.command, nil))
				sshd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
				sshd.Stdout, sshd.Stderr = stdout, reporter
				sshd.WaitDelay = time.Millisecond // its children keep the pipes open
				require.NoError(t, sshd.Start())

				require.Eventually(t, func() bool { return strings.HasSuffix(stdout.String(), "\n") }, 10*time.Second, 5*time.Millisecond)
				var pid, other int
				_, err := fmt.Sscan(stdout.String(), &pid, &other)
				require.NoError(t, err)
				t.Cleanup(func() {
					_ = syscall.Kill(-pid, syscall.SIGKILL)
					_ = syscall.Kill(other, syscall.SIGKILL)
				})
				pids := <-reported
				assert.Equal(t, pid, pids[0])

				require.NoError(t, sshd.Process.Kill())
				_ = sshd.Wait()

				// The guard is the last to go, whatever it decided.
				require.Eventually(t, func() bool { return !running(pids[1]) }, 15*time.Second, 20*time.Millisecond, "the guard is still running")
				assertRunning(t, "the shell", pid, tt.shellRuns)
				assertRunning(t, "the other process", other, tt.otherRuns)
				assert.Empty(t, stderr.String())
			})
		}
	}
}

// When rr dies while the login shell is still starting, there's no guard and no
// watcher yet, and the command must not start.
func TestPIDReporter_ConnectionGoneBeforeCommand(t *testing.T) {
	started := filepath.Join(t.TempDir(), "started")
	reporter := newPIDReporter(io.Discard, func(int, int) {})
	r, w, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, r.Close())
	defer w.Close()
	shell := exec.Command("sh", "-c", reporter.wrap(fmt.Sprintf("echo ok > %q", started), nil))
	shell.Stderr = w

	assert.Error(t, shell.Run())
	assert.NoFileExists(t, started)
}

// A shell that's gone finished its command, and its pid can be another process's
// by the time it would be signaled.
func TestWatchedTargets_SkipsFinishedShell(t *testing.T) {
	awk := exec.Command("awk", "-v", "running=30 20", "-v", "silent=0", watchedTargets)
	awk.Stdin = strings.NewReader("1 20 20 00:05\n20 21 20 00:04\n")
	targets, err := awk.Output()
	require.NoError(t, err)
	assert.Equal(t, "-20", strings.TrimSpace(string(targets)))
}

// A guard that outlived its use would cut short what a command does after
// Ctrl+C, once rr has exited.
func TestGuard_EndsBeforeItsCommand(t *testing.T) {
	old := interruptGrace
	interruptGrace = 300 * time.Millisecond
	t.Cleanup(func() { interruptGrace = old })

	guardOf := func(shell int) string {
		out, err := exec.Command("ps", "-A", "-o", "pgid=", "-o", "pid=", "-o", "args=").Output()
		require.NoError(t, err)
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			leader := strconv.Itoa(shell) // has the guard's script in its own arguments
			if len(fields) > 1 && fields[0] == leader && fields[1] != leader && strings.Contains(line, "rr-guard") {
				return line
			}
		}
		return ""
	}
	tests := []struct {
		name   string
		server execServer
		cancel bool
	}{
		{name: "the watcher is up"},
		{name: "canceled before the watcher is up", server: execServer{watcherLogin: "sleep 60; "}, cancel: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pid, _, stop := startWatched(t, tt.server.start(t), `trap "" INT; echo $$; while :; do sleep 0.1; done`)
			if tt.cancel {
				require.NotEmpty(t, guardOf(pid))
				stop()
			}
			assert.Eventually(t, func() bool { return guardOf(pid) == "" }, 10*time.Second, 50*time.Millisecond, "the guard is still running")
			assert.True(t, running(pid), "the command was stopped")
		})
	}
}

// The watcher can take longer to start than a guard lasts, and the guard's pid can
// be another process's by then.
func TestWatchCommand_EndsOnlyGuards(t *testing.T) {
	for _, shell := range hostShells(t) {
		t.Run(filepath.Base(shell[0]), func(t *testing.T) {
			bin := t.TempDir()
			writeExecutable(t, filepath.Join(bin, "sh"), fmt.Sprintf("#!/bin/sh\nexec %s \"$@\"\n", strings.Join(shell, " ")))
			_, guard := startSession(t, "sh -c '"+guardMark+"$1; echo $$; sleep 60; :'; :")
			other, _ := startSession(t, "echo $$; sleep 60; :")

			watcher := exec.Command("/bin/sh", "-c", watchCommand(""))
			watcher.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			watcher.Stdin = strings.NewReader(fmt.Sprintf("guard%d\nguard%d\n", other, guard))
			require.NoError(t, watcher.Run())
			assertRunning(t, "the guard", guard, false)
			assertRunning(t, "the other process", other, true)
		})
	}
}

// A guard ends along with its command, and then its pid is up for grabs.
func TestWatcher_ForgetsGuardOfFinishedCommand(t *testing.T) {
	w := &watcher{}
	w.add(10, 11)
	w.add(20, 21)
	w.remove(10)

	r, stdin := io.Pipe()
	go func() {
		w.attach(&ssh.Session{}, stdin)
		_ = stdin.Close()
	}()
	sent, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, "20\nguard21\n", string(sent))
}

// The watcher runs under whatever sh and ps the host has.
func TestWatchCommand(t *testing.T) {
	const noPS = "#!/bin/sh\nexit 1\n"
	// Says 1000 seconds went by between its first call and the next.
	const slowDate = "#!/bin/sh\nif [ -e \"$0.called\" ]; then echo 2000; else : > \"$0.called\"; echo 1000; fi\n"

	tests := []struct {
		name  string
		stubs map[string]string // commands the host has instead of its own
		job   func(t *testing.T) (shell, background int)
		input string // %d is the shell
		// What's left once the watcher is done.
		shellRuns, backgroundRuns bool
	}{
		{name: "input ends with the command running", job: startJob, input: "%d\n"},
		{name: "command finished", job: startJob, input: "%d\n\n", shellRuns: true, backgroundRuns: true},
		{name: "last line cut off", job: startJob, input: "%d", shellRuns: true, backgroundRuns: true},
		{name: "one of two commands finished", job: startJob, input: "1 %d\n%[1]d\n"},
		{name: "shell exited and left a background process", job: startFinishedJob, input: "%d\n", backgroundRuns: true},
		{name: "another process got the shell's pid", stubs: map[string]string{"date": slowDate}, job: startJob, input: "%d\n", shellRuns: true, backgroundRuns: true},
		{name: "no ps", stubs: map[string]string{"ps": noPS}, job: startJob, input: "%d\n", backgroundRuns: true},
		{name: "no ps, shell exited", stubs: map[string]string{"ps": noPS}, job: startFinishedJob, input: "%d\n", backgroundRuns: true},
	}
	for _, shell := range hostShells(t) {
		for _, tt := range tests {
			t.Run(filepath.Base(shell[0])+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				bin := t.TempDir()
				sh := fmt.Sprintf("#!/bin/sh\nexec %s \"$@\"\n", strings.Join(shell, " "))
				writeExecutable(t, filepath.Join(bin, "sh"), sh)
				for name, script := range tt.stubs {
					writeExecutable(t, filepath.Join(bin, name), script)
				}
				pid, background := tt.job(t)

				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				watcher := exec.CommandContext(ctx, "/bin/sh", "-c", watchCommand(""))
				watcher.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
				watcher.Stdin = strings.NewReader(fmt.Sprintf(tt.input, pid))
				output, _ := watcher.CombinedOutput() // nobody is left to read its exit status
				require.NoError(t, ctx.Err(), "the watcher didn't end")

				assert.Empty(t, string(output))
				assertRunning(t, "the shell", pid, tt.shellRuns)
				assertRunning(t, "the background process", background, tt.backgroundRuns)
			})
		}
	}
}

// startWatched runs a command that prints its pid, and returns once the host
// watches it. The connection closes when the test ends.
func startWatched(t *testing.T, client *Client, command string) (pid int, stdout *sharedBuffer, stop func()) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	stdout = &sharedBuffer{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = client.ExecStreamContext(ctx, command, stdout, io.Discard)
	}()
	t.Cleanup(func() {
		client.Close()
		<-done
		stop()
	})
	pid = waitForPID(t, stdout)
	waitForWatcher(t, client)
	return pid, stdout, stop
}

// hostShells returns the shells this machine has out of the ones a host's sh
// can be.
func hostShells(t *testing.T) [][]string {
	t.Helper()
	var shells [][]string
	for _, shell := range [][]string{{"sh"}, {"bash", "--posix"}, {"dash"}, {"zsh", "--emulate", "sh"}, {"busybox", "sh"}} {
		path, err := exec.LookPath(shell[0])
		if err != nil {
			continue
		}
		// Ubuntu's busybox has no etime, which makes it a host without a
		// working ps, and it ignores stubs for the commands it has built in.
		if shell[0] == "busybox" && exec.Command(path, "ps", "-o", "etime").Run() != nil {
			continue
		}
		shells = append(shells, append([]string{path}, shell[1:]...))
	}
	require.NotEmpty(t, shells)
	return shells
}

// startJob runs a command the way sshd does, with a background process in a
// group of its own, and returns both pids.
func startJob(t *testing.T) (shell, background int) {
	t.Helper()
	return startSession(t, ownGroupJob+"; :")
}

// startFinishedJob is a command that has exited and left a process running in
// its own group, like `server &`.
func startFinishedJob(t *testing.T) (shell, background int) {
	t.Helper()
	shell, background = startSession(t, `sleep 60 >/dev/null 2>&1 & echo $!`)
	require.Eventually(t, func() bool { return !running(shell) }, 5*time.Second, 5*time.Millisecond)
	return shell, background
}

// startSession runs command in a session of its own and returns its shell's
// pid and the one it prints.
func startSession(t *testing.T, command string) (shell, printed int) {
	t.Helper()
	return startShell(t, command, &syscall.SysProcAttr{Setsid: true})
}

func startShell(t *testing.T, command string, attr *syscall.SysProcAttr) (shell, printed int) {
	t.Helper()
	stdout := &sharedBuffer{}
	cmd := exec.Command("sh", "-c", command)
	cmd.SysProcAttr = attr
	cmd.Stdout = stdout
	require.NoError(t, cmd.Start())
	shell = cmd.Process.Pid
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() {
		_ = syscall.Kill(-shell, syscall.SIGKILL)
		_ = syscall.Kill(shell, syscall.SIGKILL)
	})
	return shell, waitForPID(t, stdout)
}

// waitForPID reads the pid a command prints, and kills that process and its
// group when the test ends.
func waitForPID(t *testing.T, stdout *sharedBuffer) int {
	t.Helper()
	require.Eventually(t, func() bool { return strings.HasSuffix(stdout.String(), "\n") }, 5*time.Second, 5*time.Millisecond, "the command printed no pid")
	pid, err := strconv.Atoi(strings.TrimSpace(stdout.String()))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})
	return pid
}

// waitForWatcher waits until the host knows which commands client is running.
func waitForWatcher(t *testing.T, client *Client) {
	t.Helper()
	require.Eventually(t, func() bool {
		current, ok := watchers.Load(client.Client)
		if !ok {
			return false
		}
		w := current.(*watcher)
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.session != nil && len(w.shells) > 0
	}, 5*time.Second, 5*time.Millisecond, "the watcher didn't start")
}

func running(pid int) bool { return syscall.Kill(pid, 0) == nil }

func assertRunning(t *testing.T, what string, pid int, want bool) {
	t.Helper()
	if want {
		assert.True(t, running(pid), "%s was killed", what)
		return
	}
	// A killed process answers until its parent has collected it.
	assert.Eventually(t, func() bool { return !running(pid) }, 5*time.Second, 5*time.Millisecond, "%s is still running", what)
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o755))
}

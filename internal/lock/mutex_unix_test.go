//go:build !windows

package lock

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

// inEachShell runs test side by side in every shell a host can log in with that
// this machine has.
func inEachShell(t *testing.T, test func(t *testing.T, shell string)) {
	t.Helper()
	for _, name := range []string{"sh", "dash", "bash", "zsh"} {
		shell, err := exec.LookPath(name)
		if err != nil {
			t.Logf("no %s here", name)
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, shell)
		})
	}
}

// waitForMutex sets how long commands wait for the mutex in this test.
func waitForMutex(t *testing.T, limit time.Duration) {
	t.Helper()
	old := mutexWait
	mutexWait = limit
	t.Cleanup(func() { mutexWait = old })
}

// mutexHost is a free lock whose lock.dir exists.
func mutexHost(t *testing.T) config.LockConfig {
	t.Helper()
	cfg, _ := freeLocalLock(t, time.Second)
	require.NoError(t, os.MkdirAll(cfg.Dir, 0o755))
	return cfg
}

// runIn runs cmd in shell as a host does, and returns its exit code and output.
func runIn(t *testing.T, shell, cmd string) (code int, output string) {
	t.Helper()
	command := host.LocalCommand(t.Context(), shell, cmd)
	out, err := command.CombinedOutput()
	if command.ProcessState == nil {
		require.NoError(t, err)
	}
	return command.ProcessState.ExitCode(), string(out)
}

// writeGuard makes guard n, which names pid and is age old.
func writeGuard(t *testing.T, cfg config.LockConfig, n int, pid string, age time.Duration) string {
	t.Helper()
	guard := filepath.Join(cfg.Dir, fmt.Sprintf("rr.mutex.%d", n))
	require.NoError(t, os.WriteFile(guard, []byte(pid+"\n"), 0o644))
	made := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(guard, made, made))
	return guard
}

// holdMutex starts a shell that holds the mutex until it gets a signal, and
// returns once it has it.
func holdMutex(t *testing.T, cfg config.LockConfig, shell string) *exec.Cmd {
	t.Helper()
	got := filepath.Join(t.TempDir(), "got")
	holder := exec.Command(shell, "-c", withMutex(cfg, fmt.Sprintf("echo > %q; while :; do sleep 0.05; done", got)))
	holder.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, holder.Start())
	t.Cleanup(func() {
		_ = syscall.Kill(-holder.Process.Pid, syscall.SIGKILL)
		_ = holder.Wait()
	})
	require.Eventually(t, func() bool { _, err := os.Stat(got); return err == nil }, 10*time.Second, 5*time.Millisecond, "the holder never got the mutex")
	return holder
}

// The commands are the same text on purpose: a script can be run more than once.
func TestMutex_OneAtATime(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		cfg := mutexHost(t)
		inside := filepath.Join(t.TempDir(), "inside")
		script := withMutex(cfg, fmt.Sprintf("mkdir %[1]q || exit 9; sleep 0.02; rmdir %[1]q", inside))
		commands := make([]*exec.Cmd, 8)
		for i := range commands {
			commands[i] = host.LocalCommand(t.Context(), shell, script)
			commands[i].Stderr = &bytes.Buffer{}
			require.NoError(t, commands[i].Start())
		}
		for _, command := range commands {
			assert.NoError(t, command.Wait(), "%s", command.Stderr)
		}
		assert.Empty(t, lockEntries(t, cfg))
	})
}

func TestMutex_KeepsTheExitCodeAndDeletesScratch(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		for _, script := range []string{`mkdir "$scratch"; exit 5`, `mkdir "$scratch"; (exit 5)`} {
			cfg := mutexHost(t)
			code, output := runIn(t, shell, withMutex(cfg, script))
			assert.Equal(t, 5, code)
			assert.Empty(t, output)
			assert.Empty(t, lockEntries(t, cfg))
		}
	})
}

func TestMutex_IsFreeAfterASignal(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
			cfg := mutexHost(t)
			holder := holdMutex(t, cfg, shell)
			require.Equal(t, []string{"rr.mutex.1"}, lockEntries(t, cfg))

			require.NoError(t, holder.Process.Signal(signal))
			hung := time.AfterFunc(10*time.Second, func() { _ = holder.Process.Kill() })
			require.Error(t, holder.Wait())
			hung.Stop()
			assert.Equal(t, 130, holder.ProcessState.ExitCode(), "%s", signal)
			assert.Empty(t, lockEntries(t, cfg), "%s", signal)
		}
	})
}

// A stopped holder can go on at any time, so it keeps the mutex however long it
// takes. A killed one can't.
func TestMutex_StoppedHolderKeepsItAndKilledOneDoesNot(t *testing.T) {
	waitForMutex(t, time.Second)
	inEachShell(t, func(t *testing.T, shell string) {
		cfg := mutexHost(t)
		holder := holdMutex(t, cfg, shell)
		guard, err := os.Stat(filepath.Join(cfg.Dir, "rr.mutex.1"))
		require.NoError(t, err)
		require.NoError(t, holder.Process.Signal(syscall.SIGSTOP))
		tooOld := mutexGrace + 2*time.Second
		require.Eventually(t, func() bool { return time.Since(guard.ModTime()) > tooOld }, 2*tooOld, 50*time.Millisecond)

		code, _ := runIn(t, shell, withMutex(cfg, "exit 0"))
		assert.Equal(t, exitMutexBusy, code)
		assert.Equal(t, []string{"rr.mutex.1"}, lockEntries(t, cfg), "a command that gave up leaves nothing behind")

		require.NoError(t, holder.Process.Kill())
		require.Error(t, holder.Wait())
		code, output := runIn(t, shell, withMutex(cfg, "exit 0"))
		assert.Equal(t, 0, code, output)
		assert.Empty(t, lockEntries(t, cfg), "the guard of the killed one is gone too")
	})
}

// Which guards keep a command out, by what they say and how old they are.
func TestMutex_WhichGuardsCount(t *testing.T) {
	waitForMutex(t, 0)
	gone, alive := fmt.Sprint(deadPid(t)), fmt.Sprint(os.Getpid())
	tests := []struct {
		name  string
		owner string
		age   time.Duration
		code  int
	}{
		{"process gone", gone, time.Minute, 0},
		{"process gone a moment ago, its last command may still run", gone, -2 * time.Second, exitMutexBusy},
		{"process gone, clock set back since", gone, -time.Hour, 0},
		{"process running", alive, 0, exitMutexBusy},
		{"process younger than the guard, so the pid was reused", alive, 1000 * time.Hour, 0},
		{"process running, clock set back since", alive, -time.Hour, exitMutexBusy},
		{"no pid, after a power failure", "", time.Minute, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				cfg := mutexHost(t)
				writeGuard(t, cfg, 1, tt.owner, tt.age)
				code, output := runIn(t, shell, withMutex(cfg, "exit 0"))
				assert.Equal(t, tt.code, code, output)
				if tt.code == 0 {
					assert.Empty(t, lockEntries(t, cfg))
				} else {
					assert.Equal(t, []string{"rr.mutex.1"}, lockEntries(t, cfg))
				}
			})
		})
	}
}

// Some systems' ps can't say how long one process has been running. Then a guard
// whose process is there could be anyone's.
func TestMutex_WithoutProcessAgesALivePidCounts(t *testing.T) {
	waitForMutex(t, 0)
	for name, ps := range map[string]string{"no such option": "exit 1", "no age": `echo "S -"`} {
		t.Run(name, func(t *testing.T) {
			fakeCommand(t, "ps", ps)
			gone := fmt.Sprint(deadPid(t))
			inEachShell(t, func(t *testing.T, shell string) {
				cfg := mutexHost(t)
				writeGuard(t, cfg, 1, fmt.Sprint(os.Getpid()), 1000*time.Hour)
				code, _ := runIn(t, shell, withMutex(cfg, "exit 0"))
				assert.Equal(t, exitMutexBusy, code)

				if name == "no such option" {
					writeGuard(t, cfg, 1, gone, time.Hour)
					code, _ = runIn(t, shell, withMutex(cfg, "exit 0"))
					assert.Equal(t, 0, code)
				}
			})
		})
	}
}

// While a command finds out that a guard's process is gone, the next holder can
// already have made its own guard with that number. The stand-in for ps lets that
// happen the last time the command looks, after it made its own guard.
func TestMutex_ReadsAGuardAgainBeforeCallingItLeftBehind(t *testing.T) {
	waitForMutex(t, 0)
	fakeCommand(t, "ps", `if [ -n "$SWAP" ] && [ -e "$OWN" ]; then printf '%s\n' "$ALIVE" > "$SWAP"; fi; exec "$REAL" "$@"`)
	gone := fmt.Sprint(deadPid(t))
	inEachShell(t, func(t *testing.T, shell string) {
		cfg := mutexHost(t)
		guard := writeGuard(t, cfg, 1, gone, time.Minute)
		setup := fmt.Sprintf("export SWAP=%q OWN=%q ALIVE=%d\n", guard, filepath.Join(cfg.Dir, "rr.mutex.2"), os.Getpid())
		code, _ := runIn(t, shell, setup+withMutex(cfg, "exit 0"))
		assert.Equal(t, exitMutexBusy, code)
		assert.Equal(t, []string{"rr.mutex.1"}, lockEntries(t, cfg))
	})
}

// Between finding guard 1 left behind and making guard 2, a command can be
// paused while others free the mutex and take number 1 again. Number 1 stays
// theirs, also when the command is stopped before it looks again.
func TestMutex_LooksAgainAtLowerGuardsAfterMakingItsOwn(t *testing.T) {
	waitForMutex(t, 0)
	fakeCommand(t, "ln", `if [ -n "$SWAP" ]; then rm -f "$SWAP"; printf '%s\n' "$ALIVE" > "$SWAP"; fi; exec "$REAL" "$@"`)
	fakeCommand(t, "rm", `"$REAL" "$@"
case "$STOP $2" in (yes*/rr.mutex.new.*) [ ! -e "$OWN" ] || kill -TERM "$PPID";; esac`)
	gone := fmt.Sprint(deadPid(t))
	for stop, want := range map[string]int{"no": exitMutexBusy, "yes": 130} {
		t.Run("stopped="+stop, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				cfg := mutexHost(t)
				guard := writeGuard(t, cfg, 1, gone, time.Minute)
				setup := fmt.Sprintf("export SWAP=%q OWN=%q ALIVE=%d STOP=%s\n", guard, filepath.Join(cfg.Dir, "rr.mutex.2"), os.Getpid(), stop)
				code, output := runIn(t, shell, setup+withMutex(cfg, "exit 0"))
				assert.Equal(t, want, code, output)
				require.Equal(t, []string{"rr.mutex.1"}, lockEntries(t, cfg))
				owner, err := os.ReadFile(guard)
				require.NoError(t, err)
				assert.Equal(t, fmt.Sprintln(os.Getpid()), string(owner))
			})
		})
	}
}

// A login shell's startup file can turn on noclobber. A command that waits writes
// its file again and again.
func TestMutex_WaitsInAShellWithNoclobber(t *testing.T) {
	waitForMutex(t, time.Second)
	inEachShell(t, func(t *testing.T, shell string) {
		cfg := mutexHost(t)
		guard := writeGuard(t, cfg, 1, fmt.Sprint(os.Getpid())+" X.1", 0)
		code, output := runIn(t, shell, "set -C\n"+withMutex(cfg, "exit 0"))
		assert.Equal(t, exitMutexBusy, code)
		assert.Equal(t, fmt.Sprintf("rr-mutex-held %d %s\n", os.Getpid(), guard), output, "only who has it")
	})
}

func TestMutex_DeletesGuardsLeftBehind(t *testing.T) {
	gone := fmt.Sprint(deadPid(t))
	inEachShell(t, func(t *testing.T, shell string) {
		cfg := mutexHost(t)
		for n := 1; n <= 3; n++ {
			writeGuard(t, cfg, n, gone, time.Minute)
		}
		code, output := runIn(t, shell, withMutex(cfg, `ls "$base"`))
		assert.Equal(t, 0, code)
		assert.Equal(t, []string{"rr.mutex.1", "rr.mutex.2", "rr.mutex.3", "rr.mutex.4"}, strings.Fields(output), "they stay while it's in use")
		assert.Empty(t, lockEntries(t, cfg))
	})
}

// Waiting doesn't help when the host can't make a mutex at all.
func TestMutex_HostThatCannotMakeOne(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	t.Run("no hard links", func(t *testing.T) {
		fakeCommand(t, "ln", "echo 'ln: Operation not supported' >&2; exit 1")
		inEachShell(t, func(t *testing.T, shell string) {
			cfg := mutexHost(t)
			code, output := runIn(t, shell, withMutex(cfg, "exit 0"))
			assert.Equal(t, exitLockFailed, code)
			assert.Equal(t, "ln: Operation not supported\ncannot make hard links in "+cfg.Dir+"\n", output)
			assert.Empty(t, lockEntries(t, cfg))
		})
	})
	t.Run("directory not writable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores the read-only dir")
		}
		inEachShell(t, func(t *testing.T, shell string) {
			cfg := mutexHost(t)
			require.NoError(t, os.Chmod(cfg.Dir, 0o555))
			t.Cleanup(func() { _ = os.Chmod(cfg.Dir, 0o755) })
			code, output := runIn(t, shell, withMutex(cfg, "exit 0"))
			assert.Equal(t, exitLockFailed, code)
			assert.Contains(t, output, "cannot write in "+cfg.Dir)
		})
	})
}

//go:build !windows

package script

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

	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock/script/shelltest"
)

// withMutex is script, run while holding h's mutex.
func (h Host) withMutex(script string) string {
	return strings.TrimSuffix(h.underMutex("", nil), lastLine) + "mutex_lock\n" + script + "\n" + lastLine
}

// mutexHost is a host without a lock whose commands wait this long for the mutex.
func mutexHost(t *testing.T, wait time.Duration) Host {
	t.Helper()
	return Host{Dir: t.TempDir(), MutexWait: wait, MutexGrace: 3 * time.Second}
}

// entries lists what's in lock.dir.
func (h Host) entries(t *testing.T) []string {
	t.Helper()
	found, err := os.ReadDir(h.Dir)
	require.NoError(t, err)
	var names []string
	for _, entry := range found {
		names = append(names, entry.Name())
	}
	return names
}

// writeGuard makes guard n, which names pid and is age old.
func writeGuard(t *testing.T, h Host, n int, pid string, age time.Duration) string {
	t.Helper()
	guard := filepath.Join(h.Dir, fmt.Sprintf("rr.mutex.%d", n))
	require.NoError(t, os.WriteFile(guard, []byte(pid+"\n"), 0o644))
	made := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(guard, made, made))
	return guard
}

// holdMutex starts a shell that holds the mutex until it gets a signal, and
// returns once it has it.
func holdMutex(t *testing.T, h Host, shell string) *exec.Cmd {
	t.Helper()
	got := filepath.Join(t.TempDir(), "got")
	holder := exec.Command(shell, "-c", h.withMutex(fmt.Sprintf("echo > %q; while :; do sleep 0.05; done", got)))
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
	shelltest.InEach(t, func(t *testing.T, shell string) {
		h := mutexHost(t, 10*time.Second)
		inside := filepath.Join(t.TempDir(), "inside")
		script := h.withMutex(fmt.Sprintf("mkdir %[1]q || exit 9; sleep 0.02; rmdir %[1]q", inside))
		commands := make([]*exec.Cmd, 8)
		for i := range commands {
			commands[i] = host.LocalCommand(t.Context(), shell, script)
			commands[i].Stderr = &bytes.Buffer{}
			require.NoError(t, commands[i].Start())
		}
		for _, command := range commands {
			assert.NoError(t, command.Wait(), "%s", command.Stderr)
		}
		assert.Empty(t, h.entries(t))
	})
}

func TestMutex_KeepsTheExitCodeAndDeletesScratch(t *testing.T) {
	shelltest.InEach(t, func(t *testing.T, shell string) {
		for _, script := range []string{`mkdir "$scratch"; exit 5`, `mkdir "$scratch"; (exit 5)`} {
			h := mutexHost(t, 10*time.Second)
			code, output := shelltest.Run(t, shell, h.withMutex(script))
			assert.Equal(t, 5, code)
			assert.Empty(t, output)
			assert.Empty(t, h.entries(t))
		}
	})
}

func TestMutex_IsFreeAfterASignal(t *testing.T) {
	shelltest.InEach(t, func(t *testing.T, shell string) {
		for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
			h := mutexHost(t, 10*time.Second)
			holder := holdMutex(t, h, shell)
			require.Equal(t, []string{"rr.mutex.1"}, h.entries(t))

			require.NoError(t, holder.Process.Signal(signal))
			hung := time.AfterFunc(10*time.Second, func() { _ = holder.Process.Kill() })
			require.Error(t, holder.Wait())
			hung.Stop()
			assert.Equal(t, 130, holder.ProcessState.ExitCode(), "%s", signal)
			assert.Empty(t, h.entries(t), "%s", signal)
		}
	})
}

// A stopped holder can go on at any time, so it keeps the mutex however long it
// takes. A killed one can't.
func TestMutex_StoppedHolderKeepsItAndKilledOneDoesNot(t *testing.T) {
	shelltest.InEach(t, func(t *testing.T, shell string) {
		h := mutexHost(t, time.Second)
		holder := holdMutex(t, h, shell)
		guard, err := os.Stat(filepath.Join(h.Dir, "rr.mutex.1"))
		require.NoError(t, err)
		require.NoError(t, holder.Process.Signal(syscall.SIGSTOP))
		tooOld := h.MutexGrace + 2*time.Second
		require.Eventually(t, func() bool { return time.Since(guard.ModTime()) > tooOld }, 2*tooOld, 50*time.Millisecond)

		code, _ := shelltest.Run(t, shell, h.withMutex("exit 0"))
		assert.Equal(t, ExitBusy, code)
		assert.Equal(t, []string{"rr.mutex.1"}, h.entries(t), "a command that gave up leaves nothing behind")

		require.NoError(t, holder.Process.Kill())
		require.Error(t, holder.Wait())
		code, output := shelltest.Run(t, shell, h.withMutex("exit 0"))
		assert.Equal(t, 0, code, output)
		assert.Empty(t, h.entries(t), "the guard of the killed one is gone too")
	})
}

// Which guards keep a command out, by what they say and how old they are.
func TestMutex_WhichGuardsCount(t *testing.T) {
	gone, alive := fmt.Sprint(shelltest.DeadPID(t)), fmt.Sprint(os.Getpid())
	tests := []struct {
		name  string
		owner string
		age   time.Duration
		code  int
	}{
		{"process gone", gone, time.Minute, 0},
		{"process gone a moment ago, its last command may still run", gone, -2 * time.Second, ExitBusy},
		{"process gone, clock set back since", gone, -time.Hour, 0},
		{"process running", alive, 0, ExitBusy},
		{"process younger than the guard, so the pid was reused", alive, 1000 * time.Hour, 0},
		{"process running, clock set back since", alive, -time.Hour, ExitBusy},
		{"no pid, after a power failure", "", time.Minute, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shelltest.InEach(t, func(t *testing.T, shell string) {
				h := mutexHost(t, 0)
				writeGuard(t, h, 1, tt.owner, tt.age)
				code, output := shelltest.Run(t, shell, h.withMutex("exit 0"))
				assert.Equal(t, tt.code, code, output)
				if tt.code == 0 {
					assert.Empty(t, h.entries(t))
				} else {
					assert.Equal(t, []string{"rr.mutex.1"}, h.entries(t))
				}
			})
		})
	}
}

// Some systems' ps can't say how long one process has been running. Then a guard
// whose process is there could be anyone's.
func TestMutex_WithoutProcessAgesALivePidCounts(t *testing.T) {
	for name, ps := range map[string]string{"no such option": "exit 1", "no age": `echo "S -"`} {
		t.Run(name, func(t *testing.T) {
			shelltest.Fake(t, "ps", ps)
			gone := fmt.Sprint(shelltest.DeadPID(t))
			shelltest.InEach(t, func(t *testing.T, shell string) {
				h := mutexHost(t, 0)
				writeGuard(t, h, 1, fmt.Sprint(os.Getpid()), 1000*time.Hour)
				code, _ := shelltest.Run(t, shell, h.withMutex("exit 0"))
				assert.Equal(t, ExitBusy, code)

				if name == "no such option" {
					writeGuard(t, h, 1, gone, time.Hour)
					code, _ = shelltest.Run(t, shell, h.withMutex("exit 0"))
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
	shelltest.Fake(t, "ps", `if [ -n "$SWAP" ] && [ -e "$OWN" ]; then printf '%s\n' "$ALIVE" > "$SWAP"; fi; exec "$REAL" "$@"`)
	gone := fmt.Sprint(shelltest.DeadPID(t))
	shelltest.InEach(t, func(t *testing.T, shell string) {
		h := mutexHost(t, 0)
		guard := writeGuard(t, h, 1, gone, time.Minute)
		setup := fmt.Sprintf("export SWAP=%q OWN=%q ALIVE=%d\n", guard, filepath.Join(h.Dir, "rr.mutex.2"), os.Getpid())
		code, _ := shelltest.Run(t, shell, setup+h.withMutex("exit 0"))
		assert.Equal(t, ExitBusy, code)
		assert.Equal(t, []string{"rr.mutex.1"}, h.entries(t))
	})
}

// Between finding guard 1 left behind and making guard 2, a command can be
// paused while others free the mutex and take number 1 again. Number 1 stays
// theirs, also when the command is stopped before it looks again.
func TestMutex_LooksAgainAtLowerGuardsAfterMakingItsOwn(t *testing.T) {
	shelltest.Fake(t, "ln", `if [ -n "$SWAP" ]; then rm -f "$SWAP"; printf '%s\n' "$ALIVE" > "$SWAP"; fi; exec "$REAL" "$@"`)
	shelltest.Fake(t, "rm", `"$REAL" "$@"
case "$STOP $2" in (yes*/rr.mutex.new.*) [ ! -e "$OWN" ] || kill -TERM "$PPID";; esac`)
	gone := fmt.Sprint(shelltest.DeadPID(t))
	for stop, want := range map[string]int{"no": ExitBusy, "yes": 130} {
		t.Run("stopped="+stop, func(t *testing.T) {
			shelltest.InEach(t, func(t *testing.T, shell string) {
				h := mutexHost(t, 0)
				guard := writeGuard(t, h, 1, gone, time.Minute)
				setup := fmt.Sprintf("export SWAP=%q OWN=%q ALIVE=%d STOP=%s\n", guard, filepath.Join(h.Dir, "rr.mutex.2"), os.Getpid(), stop)
				code, output := shelltest.Run(t, shell, setup+h.withMutex("exit 0"))
				assert.Equal(t, want, code, output)
				require.Equal(t, []string{"rr.mutex.1"}, h.entries(t))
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
	shelltest.InEach(t, func(t *testing.T, shell string) {
		h := mutexHost(t, time.Second)
		guard := writeGuard(t, h, 1, fmt.Sprint(os.Getpid())+" X.1", 0)
		code, output := shelltest.Run(t, shell, "set -C\n"+h.withMutex("exit 0"))
		assert.Equal(t, ExitBusy, code)
		assert.Equal(t, fmt.Sprintf("rr-mutex-held %d %s\n", os.Getpid(), guard), output, "only who has it")
	})
}

func TestMutex_DeletesGuardsLeftBehind(t *testing.T) {
	gone := fmt.Sprint(shelltest.DeadPID(t))
	shelltest.InEach(t, func(t *testing.T, shell string) {
		h := mutexHost(t, 10*time.Second)
		for n := 1; n <= 3; n++ {
			writeGuard(t, h, n, gone, time.Minute)
		}
		code, output := shelltest.Run(t, shell, h.withMutex(`ls "$base"`))
		assert.Equal(t, 0, code)
		assert.Equal(t, []string{"rr.mutex.1", "rr.mutex.2", "rr.mutex.3", "rr.mutex.4"}, strings.Fields(output), "they stay while it's in use")
		assert.Empty(t, h.entries(t))
	})
}

// Waiting doesn't help when the host can't make a mutex at all.
func TestMutex_HostThatCannotMakeOne(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	t.Run("no hard links", func(t *testing.T) {
		shelltest.Fake(t, "ln", "echo 'ln: Operation not supported' >&2; exit 1")
		shelltest.InEach(t, func(t *testing.T, shell string) {
			h := mutexHost(t, 10*time.Second)
			code, output := shelltest.Run(t, shell, h.withMutex("exit 0"))
			assert.Equal(t, ExitFailed, code)
			assert.Equal(t, "ln: Operation not supported\ncannot make hard links in "+h.Dir+"\n", output)
			assert.Empty(t, h.entries(t))
		})
	})
	t.Run("directory not writable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores the read-only dir")
		}
		shelltest.InEach(t, func(t *testing.T, shell string) {
			h := mutexHost(t, 10*time.Second)
			require.NoError(t, os.Chmod(h.Dir, 0o555))
			t.Cleanup(func() { _ = os.Chmod(h.Dir, 0o755) })
			code, output := shelltest.Run(t, shell, h.withMutex("exit 0"))
			assert.Equal(t, ExitFailed, code)
			assert.Contains(t, output, "cannot write in "+h.Dir)
		})
	})
}

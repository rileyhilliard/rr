//go:build !windows

package cli

import (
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
)

// takeoverHost is a host on which one rr runs a command, its victim, until
// something happens to that rr and another one wants the host.
type takeoverHost struct {
	*pullTestHost
	project string
	dir     string // where the victim writes its files
}

// startTakeoverHost sets the host up with a victim that runs body once it has
// written its pid. body can use $DIR.
func startTakeoverHost(t *testing.T, body string) *takeoverHost {
	t.Helper()
	h := &takeoverHost{pullTestHost: startPullTestHost(t, "exit 0"), dir: t.TempDir()}
	var err error
	h.project, err = os.Getwd()
	require.NoError(t, err)

	h.script(t, "victim", `echo $$ > "$DIR/pid"`+"\n"+body)
	// A process that's over but not collected yet still has its pid.
	h.script(t, "next", `case "$(ps -o stat= -p "$(cat "$DIR/pid")")" in (""|Z*) echo alone;; (*) echo overlap;; esac
ls "$DIR" | grep cleaned || true`)
	config, err := os.ReadFile(filepath.Join(h.project, ".rr.yaml"))
	require.NoError(t, err)
	config = fmt.Appendf(config, "  victim: {run: sh %[1]s/victim}\n  both: {parallel: [victim]}\n  next: {run: sh %[1]s/next}\n", h.dir)
	require.NoError(t, os.WriteFile(filepath.Join(h.project, ".rr.yaml"), config, 0o644))
	return h
}

func (h *takeoverHost) script(t *testing.T, name, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(h.dir, name), fmt.Appendf(nil, "DIR='%s'\n%s\n", h.dir, body), 0o755))
}

// startVictim starts task, which runs the victim, and returns once it runs.
func (h *takeoverHost) startVictim(t *testing.T, task string) *rrProcess {
	t.Helper()
	p := startRR(t, h.project, task)
	pidFile := filepath.Join(h.dir, "pid")
	require.Eventually(t, func() bool { return writtenPid(pidFile) > 0 }, 20*time.Second, 10*time.Millisecond, "the command runs")
	t.Cleanup(func() { _ = syscall.Kill(writtenPid(pidFile), syscall.SIGKILL) })
	return p
}

// waitForWatcher waits until the host stops the victim if its rr dies. Until
// then its guard would, but that goes by the end of the connection's sshd, and
// this host has none (see guardScript in sshutil).
func (h *takeoverHost) waitForWatcher(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		processes, err := exec.Command("ps", "-A", "-ww", "-o", "args=").Output()
		watcher, guard := false, false
		for line := range strings.Lines(string(processes)) {
			if strings.Contains(line, h.lockDir) {
				watcher = watcher || strings.Contains(line, "rr-watcher")
				guard = guard || strings.Contains(line, "sh -c pick=")
			}
		}
		return err == nil && watcher && !guard // it ends the guard once it has the list
	}, 20*time.Second, 50*time.Millisecond, "the watcher takes over from the guard")
}

// silence makes the lock look as if its run gave no sign of life for age.
func (h *takeoverHost) silence(t *testing.T, age time.Duration) {
	t.Helper()
	then := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(filepath.Join(h.lockDir, "info.json"), then, then))
}

// runNext runs another rr on the host and returns what its command saw, and its
// lock warnings.
func (h *takeoverHost) runNext(t *testing.T) (saw string, warnings []string) {
	t.Helper()
	p := startRR(t, h.project, "next")
	require.NoError(t, p.wait(t, 60*time.Second), p.stderr.String())
	for _, event := range eventsWith(parseEvents(t, p.stderr.String()), "lock", "warn") {
		warnings = append(warnings, event.Details["message"].(string))
	}
	return strings.TrimSpace(p.cmd.Stdout.(*lockedBuffer).String()), warnings
}

const stubborn = `trap "" INT TERM HUP
while :; do sleep 0.1; done`

// An rr that hangs, or whose machine sleeps, for longer than lock.stale loses
// its host. The next run doesn't start beside its command, and once it's back
// it doesn't take the outcome for the command's own.
func TestTakeover_FrozenRun(t *testing.T) {
	for _, task := range []string{"victim", "both"} {
		t.Run(task, func(t *testing.T) {
			h := startTakeoverHost(t, stubborn)
			frozen := h.startVictim(t, task)
			require.NoError(t, frozen.cmd.Process.Signal(syscall.SIGSTOP))
			h.silence(t, 2*time.Minute)

			saw, warnings := h.runNext(t)
			assert.Equal(t, "alone", saw)
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], "stealing stale lock on box and stopping its command, no sign of life for over 1m30s")

			require.NoError(t, frozen.cmd.Process.Signal(syscall.SIGCONT))
			var exitErr *exec.ExitError
			require.ErrorAs(t, frozen.wait(t, 30*time.Second), &exitErr)
			events := parseEvents(t, frozen.stderr.String())
			result := resultEvent(t, events)
			assert.Equal(t, "failed", result.Status)
			failure := result.Details
			if task == "both" {
				failure = result.Details["failures"].([]interface{})[0].(map[string]interface{})
			}
			assert.Equal(t, true, result.Details["lock_lost"])
			require.Contains(t, failure, "error")
			assert.Equal(t, ErrCodeLockHeld, failure["error"].(map[string]interface{})["code"])
			assert.Contains(t, failure["error"].(map[string]interface{})["message"], "took over box")
			require.Len(t, eventsWith(events, "lock", "warn"), 1)
			assert.Contains(t, eventsWith(events, "lock", "warn")[0].Details["message"], "this run lost the lock on box")
		})
	}
}

// A command that comes through all the same may have shared the host with
// another run, so its success isn't one to rely on.
func TestTakeover_CommandSucceedsAnyway(t *testing.T) {
	for _, task := range []string{"victim", "both"} {
		t.Run(task, func(t *testing.T) {
			h := startTakeoverHost(t, `while [ ! -e "$DIR/go" ]; do sleep 0.05; done`)
			p := h.startVictim(t, task)
			require.NoError(t, os.RemoveAll(h.lockDir)) // as rr unlock does
			require.NoError(t, os.WriteFile(filepath.Join(h.dir, "go"), nil, 0o644))
			require.NoError(t, p.wait(t, 20*time.Second), p.stderr.String())
			events := parseEvents(t, p.stderr.String())
			result := resultEvent(t, events)
			assert.Equal(t, "success", result.Status)
			assert.Equal(t, true, result.Details["lock_lost"])
			if task == "both" {
				assert.Equal(t, []interface{}{"victim"}, result.Details["lock_lost_tasks"])
			}
			assert.Len(t, eventsWith(events, "lock", "warn"), 1)
		})
	}
}

// Losing the host while files are on their way breaks the transfer. The error
// says what happened, not what rsync made of it. It's an error as well when all
// the files got there: the other run may have changed them since.
func TestTakeover_DuringSync(t *testing.T) {
	for name, tt := range map[string]struct{ command, rsyncEnds, message string }{
		"run":                  {"plain", `echo "connection unexpectedly closed" >&2; exit 12`, "Another run took over box while this one was using it"},
		"sync":                 {"sync", `echo "connection unexpectedly closed" >&2; exit 12`, "Another run took over box while this one was using it"},
		"sync, files complete": {"sync", "exit 0", "This run doesn't hold the lock on box any more"},
	} {
		t.Run(name, func(t *testing.T) {
			h := startPullTestHost(t, `echo $$ > "$PID_FILE"; while [ ! -e "$SIGNAL_FILE" ]; do sleep 0.05; done; `+tt.rsyncEnds)
			project, err := os.Getwd()
			require.NoError(t, err)
			p := startRR(t, project, tt.command)
			require.Eventually(t, func() bool { return writtenPid(h.pidFile) > 0 }, 20*time.Second, 10*time.Millisecond, "rsync runs")
			require.NoError(t, os.RemoveAll(h.lockDir))
			require.NoError(t, os.WriteFile(h.signalFile, nil, 0o644))

			require.Error(t, p.wait(t, 20*time.Second))
			assert.Regexp(t, `"code": "LOCK_HELD",\s+"message": "`+tt.message+`"`, p.stderr.String())
		})
	}
}

// A run that keeps the lock says nothing about it.
func TestTakeover_NotFrozen(t *testing.T) {
	h := startTakeoverHost(t, "exit 3")
	p := h.startVictim(t, "victim")
	require.Error(t, p.wait(t, 20*time.Second))
	events := parseEvents(t, p.stderr.String())
	assert.NotContains(t, resultEvent(t, events).Details, "lock_lost")
	assert.NotContains(t, resultEvent(t, events).Details, "error")
	assert.Empty(t, eventsWith(events, "lock", "warn"))
}

// When rr is killed, the host stops its command, which takes some seconds for
// one that ignores SIGTERM. The next run waits for that.
func TestTakeover_KilledRun(t *testing.T) {
	h := startTakeoverHost(t, stubborn)
	killed := h.startVictim(t, "victim")
	h.waitForWatcher(t)
	require.NoError(t, killed.cmd.Process.Kill())
	_ = killed.wait(t, 10*time.Second)

	saw, warnings := h.runNext(t)
	assert.Equal(t, "alone", saw)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "removing lock on box held by dead local process")
}

// Ctrl+C ends rr while its command may still be cleaning up. The next run waits
// until it's done, but not forever.
func TestTakeover_InterruptedRun(t *testing.T) {
	interrupt := func(t *testing.T, h *takeoverHost) {
		t.Helper()
		p := h.startVictim(t, "victim")
		require.NoError(t, p.cmd.Process.Signal(syscall.SIGINT))
		var exitErr *exec.ExitError
		require.ErrorAs(t, p.wait(t, 20*time.Second), &exitErr)
		assert.Equal(t, 130, exitErr.ExitCode())
		warnings := eventsWith(parseEvents(t, p.stderr.String()), "lock", "warn")
		if assert.Len(t, warnings, 1, p.stderr.String()) {
			assert.Contains(t, warnings[0].Details["message"], "'victim' is still shutting down on box")
		}
	}

	t.Run("cleanup finishes", func(t *testing.T) {
		h := startTakeoverHost(t, `trap 'sleep 6; touch "$DIR/cleaned"; exit' INT
while :; do sleep 0.1; done`)
		interrupt(t, h)
		saw, warnings := h.runNext(t)
		assert.Equal(t, "alone\ncleaned", saw)
		assert.Empty(t, warnings, "a normal end")
	})

	t.Run("command never ends", func(t *testing.T) {
		h := startTakeoverHost(t, stubborn)
		interrupt(t, h)
		h.silence(t, 2*time.Minute)
		saw, warnings := h.runNext(t)
		assert.Equal(t, "alone", saw)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "stopped 'victim' on box, which ran on for over 1m30s after its run ended")
	})
}

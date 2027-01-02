package parallel

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// stall blocks matching commands until rr closes the connection. Keepalives
// still work until then, as on a host that accepts SSH but can't start a shell.
func (f *lockFleet) stall(name string, matches func(string) bool) {
	var closed atomic.Bool
	done := make(chan struct{})
	f.onClose[name] = sync.OnceFunc(func() {
		closed.Store(true)
		close(done)
	})
	f.t.Cleanup(f.onClose[name])
	f.dead[name] = closed.Load
	f.refuse[name] = func(cmd string) bool {
		if !matches(cmd) {
			return false
		}
		<-done
		return true
	}
}

func TestStalledReleaseKeepsFinishedTasks(t *testing.T) {
	for name, stop := range map[string]bool{"normal": false, "cancelled": true} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(lock.SetAnswerLimitForTesting(500 * time.Millisecond))
			f := newLockFleet(t, time.Hour, "a", "b")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var finished atomic.Int32
			var stalled atomic.Bool
			f.stall("a", func(string) bool { return stalled.Load() })
			cfg := Config{OnTaskDone: func(r TaskResult) {
				if r.Host == "a" {
					stalled.Store(true)
				}
				if finished.Add(1) == 2 && stop {
					cancel()
				}
			}}
			result := f.run(ctx, cfg, []string{"a", "b"},
				TaskInfo{Name: "one", Command: "true", AllowedHosts: []string{"a"}},
				TaskInfo{Name: "two", Command: "true", AllowedHosts: []string{"b"}})
			assert.Equal(t, []string{"one@a", "two@b"}, ranOn(result))
			assert.False(t, result.Stopped)
			assert.Empty(t, f.requeues)
			assert.Equal(t, 1, f.warningCount)
			assert.Equal(t, "Warning: couldn't release the lock on a: 'a' didn't answer within 500ms. If it stays locked, run 'rr unlock a' once it answers.", f.warnings["a"])
		})
	}
}

func TestStalledHostHandsOnTasks(t *testing.T) {
	for _, step := range []string{"acquire", "claim", "check tools", "after command", "yield"} {
		t.Run(step, func(t *testing.T) {
			t.Cleanup(lock.SetAnswerLimitForTesting(500 * time.Millisecond))
			f := newLockFleet(t, time.Hour, "a", "b")
			var recorded atomic.Bool
			f.stall("a", func(cmd string) bool {
				switch step {
				case "claim":
					return sshtesting.LockCommand(cmd) == "read_holder" && f.isLocked("a")
				case "check tools":
					return cmd == "command -v go"
				case "after command":
					return f.ended(1)
				case "yield":
					return recorded.Load()
				default:
					return true
				}
			})
			var slow []string
			cfg := Config{MaxParallel: 1, OnHostSlow: func(name string) { slow = append(slow, name) }}
			cfg.OnTaskDone = func(TaskResult) { recorded.Store(true) }
			if step == "check tools" {
				cfg.CheckTask = func(_ context.Context, conn *host.Connection, _ TaskInfo) error {
					_, err := conn.Ask(t.Context(), 500*time.Millisecond, "command -v go")
					return err
				}
			}
			result := f.run(t.Context(), cfg, []string{"a", "b"}, TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"})
			want := []string{"one@b", "two@b"}
			if step == "yield" || step == "after command" {
				want[0] = "one@a"
			}
			assert.Equal(t, want, ranOn(result))
			assert.Equal(t, map[string]RequeueReason{"a": NotAnswering}, f.reasons)
			assert.ErrorIs(t, f.causes["a"], sshutil.ErrNoAnswer)
			assert.Empty(t, f.warnings, "a was already reported as unavailable")
			if step == "acquire" || step == "yield" {
				assert.Equal(t, []string{"a"}, slow)
			}
		})
	}
}

// With --pretty there's no OnHostSlow, so the notice has to come from the
// output manager.
func TestReportHostSlowPrintsWithoutAHook(t *testing.T) {
	var out bytes.Buffer
	o := NewOrchestrator(nil, nil, nil, nil, Config{OutputMode: OutputStream})
	o.outputMgr = NewOutputManager(OutputStream, false)
	o.outputMgr.SetWriter(&out)
	w := &hostWorker{orchestrator: o, hostName: "a"}
	w.reportHostSlow()
	assert.Contains(t, out.String(), "'a' hasn't answered for 5s")
}

func TestStalledOnlyHostFailsEveryTask(t *testing.T) {
	t.Cleanup(lock.SetAnswerLimitForTesting(250 * time.Millisecond))
	f := newLockFleet(t, time.Hour, "a")
	f.stall("a", func(string) bool { return true })
	result := f.run(t.Context(), Config{}, []string{"a"}, TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"})
	require.Equal(t, []string{"one@none!", "two@none!"}, ranOn(result))
	assert.Equal(t, NotAnswering, f.reasons["a"])
	for _, tr := range result.TaskResults {
		assert.False(t, tr.Ran)
		assert.ErrorIs(t, tr.Error, sshutil.ErrNoAnswer)
		assert.True(t, errors.IsCode(tr.Error, errors.ErrSSH))
		assert.ErrorContains(t, tr.Error, "'a' didn't answer")
	}
}

// When a takes the last task, b stops waiting for its lock. By the time a
// gives the task back, that wait has cost b its connection.
func TestStalledWaitGetsWorkAgain(t *testing.T) {
	t.Cleanup(host.SetStopGraceForTesting(50 * time.Millisecond))
	f := newLockFleet(t, time.Hour, "a", "b", "c")
	var waiting atomic.Bool
	f.stall("b", func(string) bool {
		waiting.Store(true)
		return true
	})
	f.dialing["a"] = func() { f.until("b tries to lock", waiting.Load) }
	f.dialing["c"] = func() { f.until("b gives up the task", f.requeued("b")) }
	check := func(_ context.Context, conn *host.Connection, task TaskInfo) error {
		if conn.Name == "a" && task.Name == "moves" {
			f.until("b's lock wait closes its connection", f.dead["b"])
			return noTool("a")
		}
		return nil
	}
	result := f.run(t.Context(), Config{CheckTask: check}, []string{"a", "b", "c"},
		TaskInfo{Name: "pinned", Command: "true", AllowedHosts: []string{"a"}},
		TaskInfo{Name: "moves", Command: "true"})
	assert.Equal(t, []string{"moves@c", "pinned@a"}, ranOn(result))
	assert.Equal(t, NotAnswering, f.reasons["b"])
	assert.ErrorIs(t, f.causes["b"], sshutil.ErrNoAnswer)
	assert.True(t, errors.IsCode(f.causes["b"], errors.ErrSSH))
}

// markerTimeoutClient reports a timeout on the first marker read after rsync.
type markerTimeoutClient struct {
	sshutil.SSHClient
	synced string
}

func (c *markerTimeoutClient) Exec(cmd string) ([]byte, []byte, int, error) {
	if strings.Contains(cmd, ".rr-source") && strings.Contains(cmd, "then cat ") {
		if _, err := os.Stat(c.synced); err == nil {
			return nil, nil, -1, sshutil.ErrNoAnswer
		}
	}
	return c.SSHClient.Exec(cmd)
}

func TestStalledMarkerReadHandsOnTheTask(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	f.noSync["a"] = true // use the remote sync path, with a stand-in for rsync
	bin := t.TempDir()
	synced := filepath.Join(bin, "synced")
	require.NoError(t, os.WriteFile(filepath.Join(bin, "rsync"), []byte("#!/bin/sh\ntouch '"+synced+"'\n"), 0o700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := Config{CheckTask: func(_ context.Context, conn *host.Connection, _ TaskInfo) error {
		if conn.Name == "a" {
			conn.Client = &markerTimeoutClient{SSHClient: conn.Client, synced: synced}
		}
		return nil
	}}
	result := f.run(t.Context(), cfg, []string{"a", "b"}, TaskInfo{Name: "one", Command: "true"})
	assert.Equal(t, []string{"one@b"}, ranOn(result))
	assert.Equal(t, NotAnswering, f.reasons["a"])
	assert.ErrorIs(t, f.causes["a"], sshutil.ErrNoAnswer)
	assert.Empty(t, f.warnings)
}

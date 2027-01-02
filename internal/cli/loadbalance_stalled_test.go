package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/parallel"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
)

func stalledWorkflow(t *testing.T, mode config.LocalFallbackMode) *WorkflowContext {
	t.Helper()
	withStructuredOutput(t)
	t.Cleanup(lock.SetAnswerLimitForTesting(300 * time.Millisecond))
	cfg := config.LockConfig{Enabled: true, Dir: mockLockDir, Timeout: time.Second, WaitTimeout: 5 * time.Second, Stale: time.Minute}
	ctx := &WorkflowContext{Resolved: &config.ResolvedConfig{
		Global:  &config.GlobalConfig{},
		Project: &config.Config{Lock: cfg, LocalFallback: &mode},
	}}
	t.Cleanup(ctx.Close)
	return ctx
}

// blockCommand keeps Exec waiting until the test ends, even after rr gives up.
func blockCommand(t *testing.T) func(string) {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	return func(string) { <-done }
}

func stalledHost(t *testing.T, name string) *host.Connection {
	t.Helper()
	return &host.Connection{Name: name, Client: hookedClient{MockClient: sshtesting.NewMockClient(name), onExec: blockCommand(t)}}
}

func checkSkippedHost(t *testing.T, events []PhaseEvent, name, code string) {
	t.Helper()
	warnings := eventsWith(events, "connect", "warn")
	require.Len(t, warnings, 1)
	warn := warnings[0]
	assert.Equal(t, name, warn.Host)
	cause := warn.Details["error"].(map[string]any)
	assert.Equal(t, code, cause["code"])
	assert.NotEmpty(t, cause["suggestion"])
	assert.Equal(t, "Skipping "+name+": "+strings.TrimSuffix(cause["message"].(string), ".")+". "+cause["suggestion"].(string), warn.Details["message"])
}

func TestStalledHost_SkippedBeforeFreeHost(t *testing.T) {
	for _, test := range []struct{ name, code string }{
		{"hung", "SSH_TIMEOUT"}, {"unreachable", "SSH_CONNECTION_FAILED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := stalledWorkflow(t, config.LocalFallbackNever)
			connect := func(name string) (*host.Connection, error) {
				switch name {
				case "hung":
					return stalledHost(t, name), nil
				case "unreachable":
					return nil, errors.New(errors.ErrSSH, "Can't dial unreachable", "Check the network.")
				default:
					return waitedOnHost(t, name, "free").conn, nil
				}
			}
			stderr := captureStderr(t, func() {
				result, err := tryHosts(ctx, WorkflowOptions{}, []string{test.name, "free"}, connect)
				require.NoError(t, err)
				ctx.Conn, ctx.Lock = result.conn, result.lock
			})
			assert.Equal(t, "free", ctx.Conn.Name)
			events := parseEvents(t, stderr)
			checkSkippedHost(t, events, test.name, test.code)
			waiting := eventsWith(events, "connect", "waiting")
			if test.name == "hung" {
				require.Len(t, waiting, 1)
				assert.Equal(t, "hung", waiting[0].Host)
				assert.Contains(t, waiting[0].Details["message"], "'hung' hasn't answered")
			} else {
				assert.Empty(t, waiting)
			}
		})
	}
}

func TestStalledHost_AllUnreachable(t *testing.T) {
	for _, mode := range []config.LocalFallbackMode{config.LocalFallbackOnUnreachable, config.LocalFallbackNever} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := stalledWorkflow(t, mode)
			result, err := tryHosts(ctx, WorkflowOptions{}, []string{"one", "two"}, func(name string) (*host.Connection, error) {
				return stalledHost(t, name), nil
			})
			if mode == config.LocalFallbackNever {
				require.ErrorIs(t, err, sshutil.ErrNoAnswer)
				assert.Equal(t, "SSH_TIMEOUT", ErrorToJSON(err).Code)
				assert.Contains(t, err.Error(), "one")
				return
			}
			require.NoError(t, err, "all hosts stopped answering, so local fallback applies")
			assert.True(t, result.conn.IsLocal)
			assert.Equal(t, "hosts_unreachable", result.conn.LocalReason)
		})
	}
}

func TestStalledHost_BusyHostFreed(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	busy := waitedOnHost(t, "busy", "free").conn
	holder, err := lock.TryAcquire(busy, ctx.Resolved.Project.Lock, "other")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, holder.Release()) })
	result, err := tryHosts(ctx, WorkflowOptions{}, []string{"busy", "hung"}, func(name string) (*host.Connection, error) {
		if name == "busy" {
			return busy, nil
		}
		require.NoError(t, holder.Release())
		return stalledHost(t, name), nil
	})
	require.NoError(t, err)
	ctx.Conn, ctx.Lock = result.conn, result.lock
	assert.Equal(t, "busy", result.conn.Name)
	require.ErrorIs(t, result.hostsState[1].connErr, sshutil.ErrNoAnswer)
}

func TestStalledHost_Interrupted(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackOnUnreachable)
	ctx.ctx, ctx.cancel = context.WithCancel(t.Context())
	var tried []string
	block := blockCommand(t)
	_, err := tryHosts(ctx, WorkflowOptions{}, []string{"hung", "next"}, func(name string) (*host.Connection, error) {
		tried = append(tried, name)
		return &host.Connection{Name: name, Client: hookedClient{MockClient: sshtesting.NewMockClient(name), onExec: func(cmd string) {
			ctx.cancel()
			block(cmd)
		}}}, nil
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, "INTERRUPTED", ErrorToJSON(err).Code)
	assert.Equal(t, []string{"hung"}, tried)
}

func TestStalledHost_StopBetweenHosts(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackOnUnreachable)
	ctx.ctx, ctx.cancel = context.WithCancel(t.Context())
	var tried []string
	_, err := tryHosts(ctx, WorkflowOptions{}, []string{"one", "next"}, func(name string) (*host.Connection, error) {
		tried = append(tried, name)
		ctx.cancel()
		return nil, errors.New(errors.ErrSSH, "Can't connect", "Check the network.")
	})
	assert.Equal(t, []string{"one"}, tried, "a stopped run must not dial the next host")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, "INTERRUPTED", ErrorToJSON(err).Code)
}

func TestStalledHost_JoinQueuesTogether(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	secondJoined := make(chan struct{})
	joined := sync.OnceFunc(func() { close(secondJoined) })
	t.Cleanup(joined)
	first := waitedOnHost(t, "one", "free")
	second := waitedOnHost(t, "two", "free")
	first.conn.Client = hookedClient{MockClient: first.conn.Client.(*sshtesting.MockClient), onExec: func(string) { <-secondJoined }}
	second.conn.Client = hookedClient{MockClient: second.conn.Client.(*sshtesting.MockClient), onExec: func(string) { joined() }}
	locked := []hostAttempt{first, second}
	result, err := roundRobinWait(ctx, locked, ctx.Resolved.Project.Lock, "rr test", locked, nil)
	require.NoError(t, err)
	ctx.Conn, ctx.Lock = result.conn, result.lock
	assert.Equal(t, "one", result.conn.Name, "the first host only answers once the second queue join starts")
	assert.False(t, second.conn.Alive())
}

// Waiting for a hung host to put us in its queue is part of wait_timeout.
func TestStalledHost_JoinsCountTowardsTheWait(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	t.Cleanup(lock.SetAnswerLimitForTesting(1800 * time.Millisecond))
	cfg := ctx.Resolved.Project.Lock
	cfg.WaitTimeout = 2 * time.Second
	locked := []hostAttempt{waitedOnHost(t, "hung", "hung"), waitedOnHost(t, "held", "held")}
	start := time.Now()
	_, err := roundRobinWait(ctx, locked, cfg, "rr test", locked, nil)
	require.Error(t, err)
	assert.True(t, errors.IsCode(err, errors.ErrLock), err)
	assert.Less(t, time.Since(start), 3*time.Second, "the joins took 1.8s of the 2s")
}

// isLeave tells the command that gives up a place in the queue from the rest.
func isLeave(cmd string) bool { return sshtesting.LockCommand(cmd) == "delete_tickets" }

// queuedOnHost is a held host that gives the run a place in its queue.
func queuedOnHost(t *testing.T, name string, onExec func(cmd string)) hostAttempt {
	t.Helper()
	a := waitedOnHost(t, name, "held")
	client := a.conn.Client.(*sshtesting.MockClient)
	client.SetCommandResponse(sshtesting.LockCommandPattern("join_queue"), sshtesting.CommandResponse{Stdout: []byte("1-1-ab-w-cd\n")})
	a.conn.Client = hookedClient{MockClient: client, onExec: onExec}
	return a
}

func TestStalledHost_LeaveQueuesTogether(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	t.Cleanup(lock.SetAnswerLimitForTesting(time.Minute)) // or rr gives up on "one" and asks "two" while it waits
	otherLeaves := make(chan struct{})
	left := sync.OnceFunc(func() { close(otherLeaves) })
	var together atomic.Bool
	one := queuedOnHost(t, "one", func(cmd string) {
		if !isLeave(cmd) {
			return
		}
		select {
		case <-otherLeaves:
			together.Store(true)
		case <-time.After(2 * time.Second):
		}
	})
	two := queuedOnHost(t, "two", func(cmd string) {
		if isLeave(cmd) {
			left()
		}
	})
	locked := []hostAttempt{one, two, waitedOnHost(t, "free", "free")}
	result, err := roundRobinWait(ctx, locked, ctx.Resolved.Project.Lock, "rr test", locked, nil)
	require.NoError(t, err)
	ctx.Conn, ctx.Lock = result.conn, result.lock
	assert.True(t, together.Load(), "the first host only answers once the second is asked")
}

// After Ctrl+C a host that hangs on leaving its queue gets the short grace.
func TestStalledHost_StopWhileLeavingAQueue(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	t.Cleanup(lock.SetAnswerLimitForTesting(time.Minute))
	t.Cleanup(host.SetStopGraceForTesting(50 * time.Millisecond))
	ctx.ctx, ctx.cancel = context.WithCancel(t.Context())
	block := blockCommand(t)
	var left atomic.Bool
	locked := []hostAttempt{queuedOnHost(t, "held", func(cmd string) {
		if isLeave(cmd) {
			left.Store(true)
			block(cmd)
		} else if makesLock(cmd) {
			ctx.cancel()
		}
	})}
	start := time.Now()
	_, err := roundRobinWait(ctx, locked, ctx.Resolved.Project.Lock, "rr test", locked, nil)
	assert.True(t, left.Load(), "a stopped run still gives up its place")
	assert.Equal(t, "INTERRUPTED", ErrorToJSON(err).Code)
	assert.Less(t, time.Since(start), 10*time.Second)
}

// A busy host that takes long for every answer is one notice, however often
// the run asks it.
func TestStalledHost_SlowHostReportedOnce(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	t.Cleanup(lock.SetAnswerLimitForTesting(time.Second)) // slow after a quarter of it
	ctx.Resolved.Project.Lock.WaitTimeout = 500 * time.Millisecond
	slow := waitedOnHost(t, "slow", "held")
	asked := 0
	slow.conn.Client = hookedClient{MockClient: slow.conn.Client.(*sshtesting.MockClient), onExec: func(cmd string) {
		if makesLock(cmd) {
			asked++
			<-time.After(400 * time.Millisecond)
		}
	}}
	stderr := captureStderr(t, func() {
		_, err := tryHosts(ctx, WorkflowOptions{}, []string{"slow"}, func(string) (*host.Connection, error) { return slow.conn, nil })
		assert.Error(t, err)
	})
	require.GreaterOrEqual(t, asked, 2, "the first look and the wait")
	var named []string
	for _, ev := range eventsWith(parseEvents(t, stderr), "connect", "waiting") {
		if ev.Host != "" {
			named = append(named, ev.Host)
		}
	}
	assert.Equal(t, []string{"slow"}, named)
}

// One Ctrl+C ends a tool check on a hung host in a parallel run too.
func TestStalledHost_StopDuringToolCheck(t *testing.T) {
	t.Cleanup(host.SetStopGraceForTesting(50 * time.Millisecond))
	project := config.DefaultConfig()
	project.Require = []string{"go"}
	check := checkTaskTools(&config.ResolvedConfig{Global: &config.GlobalConfig{}, Project: project})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	err := check(ctx, stalledHost(t, "hung"), parallel.TaskInfo{Name: "suite"})
	assert.Equal(t, "INTERRUPTED", ErrorToJSON(err).Code)
	assert.Less(t, time.Since(start), 10*time.Second)
}

func TestStalledHost_OnlyHostHangsJoiningQueue(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	locked := []hostAttempt{{hostName: "hung", conn: stalledHost(t, "hung")}}
	var err error
	stderr := captureStderr(t, func() {
		_, err = roundRobinWait(ctx, locked, ctx.Resolved.Project.Lock, "rr test", locked, nil)
	})
	require.ErrorIs(t, err, sshutil.ErrNoAnswer)
	events := eventsWith(parseEvents(t, stderr), "connect", "waiting")
	require.NotEmpty(t, events)
	assert.Equal(t, "hung", events[0].Host, "named while the join hangs, before the wait starts")
	assert.Equal(t, "SSH_TIMEOUT", ErrorToJSON(err).Code)
	assert.Contains(t, err.Error(), "hung")
}

// The first host stops answering after the joins. The other host has a
// ticket on disk by then and must be left with no ticket after the wait.
func TestStalledHost_DuringWait(t *testing.T) {
	// Only the blocked host should advance the slow host timer.
	synctest.Test(t, testStalledHostDuringWait)
}

func testStalledHostDuringWait(t *testing.T) {
	dir := t.TempDir()
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	cfg := ctx.Resolved.Project.Lock
	cfg.Dir = dir
	block := blockCommand(t)
	hung := hostAttempt{hostName: "hung", conn: &host.Connection{Name: "hung"}}
	joined := false
	hung.conn.Client = hookedClient{MockClient: sshtesting.NewMockClient("hung"), onExec: func(cmd string) {
		if !joined {
			joined = sshtesting.LockCommand(cmd) == "join_queue" // writes the ticket, after a look at the host
			return
		}
		tickets, err := os.ReadDir(filepath.Join(cfg.Dir, "rr.queue"))
		assert.NoError(t, err)
		assert.Len(t, tickets, 1, "the answering host queued us before the first lock attempt")
		block(cmd)
	}}
	free := host.NewLocalHostConnection("free", config.Host{Local: true})
	locked := []hostAttempt{hung, {hostName: "free", conn: free}}
	var result *findAvailableHostResult
	var err error
	stderr := captureStderr(t, func() {
		result, err = roundRobinWait(ctx, locked, cfg, "rr test", slices.Clone(locked), nil)
	})
	require.NoError(t, err)
	ctx.Conn, ctx.Lock = result.conn, result.lock
	assert.Equal(t, "free", result.conn.Name)
	usage, err := lock.ReadUsage(result.conn, cfg)
	require.NoError(t, err)
	assert.Empty(t, usage.Waiting)
	events := parseEvents(t, stderr)
	checkSkippedHost(t, events, "hung", "SSH_TIMEOUT")
	waiting := eventsWith(events, "connect", "waiting")
	require.Len(t, waiting, 2)
	assert.Empty(t, waiting[0].Host)
	assert.Equal(t, "hung", waiting[1].Host)
	assert.ErrorIs(t, result.hostsState[0].connErr, sshutil.ErrNoAnswer)
}

func TestStalledHost_PrettyLockSpinner(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	withPrettyOutput(t)
	ctx.Conn = stalledHost(t, "mini")
	var err error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() { err = lockPhase(ctx, WorkflowOptions{Host: "mini"}) })
	})
	require.ErrorIs(t, err, sshutil.ErrNoAnswer)
	assert.Contains(t, stdout, "'mini' hasn't answered")
	assert.Empty(t, stderr, "a running spinner shows the warning itself")
}

func TestStalledHost_ClosesEarlierBusyHost(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	busy := waitedOnHost(t, "busy", "held")
	free := waitedOnHost(t, "free", "free")
	result, err := tryHosts(ctx, WorkflowOptions{}, []string{"busy", "free"}, func(name string) (*host.Connection, error) {
		if name == "busy" {
			return busy.conn, nil
		}
		return free.conn, nil
	})
	require.NoError(t, err)
	ctx.Conn, ctx.Lock = result.conn, result.lock
	assert.False(t, busy.conn.Alive(), "the earlier busy host is no longer needed")
	assert.True(t, free.conn.Alive())
	ctx.Close()
	assert.False(t, free.conn.Alive(), "SelectHost leaves the chosen connection uncached")
}

func TestStalledHost_LockWaiting(t *testing.T) {
	for _, entry := range []string{"pinned", "sync", "prune"} {
		t.Run(entry, func(t *testing.T) {
			ctx := stalledWorkflow(t, config.LocalFallbackNever)
			ctx.Conn = stalledHost(t, "mini")
			cfg := ctx.Resolved.Project.Lock
			var err error
			stderr := captureStderr(t, func() {
				switch entry {
				case "pinned":
					err = lockPhase(ctx, WorkflowOptions{Host: "mini"})
				case "sync":
					_, err = acquireSyncLock(t.Context(), ctx.Conn, cfg, nil)
				case "prune":
					outcome := pruneConnectedHost(ctx.Conn, "", cfg, rrsync.PruneOptions{})
					assert.Equal(t, "failed", outcome.Status)
					assert.Contains(t, outcome.Error, "'mini' didn't answer")
				}
			})
			if entry != "prune" {
				require.ErrorIs(t, err, sshutil.ErrNoAnswer)
				assert.Equal(t, "SSH_TIMEOUT", ErrorToJSON(err).Code)
			}
			waiting := eventsWith(parseEvents(t, stderr), "lock", "waiting")
			require.Len(t, waiting, 1)
			assert.Equal(t, "mini", waiting[0].Host)
			assert.Contains(t, waiting[0].Details["message"], "'mini' hasn't answered")
		})
	}
}

func TestStalledHost_ReleaseWarningBeforeResult(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	ctx.Conn = waitedOnHost(t, "mini", "free").conn
	require.NoError(t, lockPhase(ctx, WorkflowOptions{}))
	ctx.Conn.Client = hookedClient{MockClient: ctx.Conn.Client.(*sshtesting.MockClient), onExec: blockCommand(t)}
	stderr := captureStderr(t, func() {
		ctx.pullThenRelease(nil, "", 0)
		WritePhaseEvent(PhaseEvent{Type: "result", Status: "success"})
		ctx.Close()
	})
	events := parseEvents(t, stderr)
	warnings := eventsWith(events, "lock", "warn")
	require.Len(t, warnings, 1, "release failure should warn before the result")
	assert.Equal(t, "mini", warnings[0].Host)
	assert.Equal(t, "SSH_TIMEOUT", warnings[0].Details["error"].(map[string]any)["code"])
	assert.Contains(t, warnings[0].Details["message"], "Warning: couldn't release the lock on mini: 'mini' didn't answer")
	assert.Contains(t, warnings[0].Details["message"], "If it stays locked, run 'rr unlock mini' once it answers.")
	require.Len(t, events, 2)
	assert.Equal(t, "result", events[1].Type)
}

// A release can fail while SSH still works. If another run takes over
// before Close retries it, the lock's own warning would follow the result.
func TestStalledHost_CloseAfterFailedRelease(t *testing.T) {
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	ctx.Conn = waitedOnHost(t, "mini", "free").conn
	require.NoError(t, lockPhase(ctx, WorkflowOptions{}))
	client := ctx.Conn.Client.(*sshtesting.MockClient)
	readHolder := sshtesting.LockCommandPattern("read_holder")
	client.SetCommandResponse(readHolder, sshtesting.CommandResponse{Error: context.DeadlineExceeded})
	ctx.pullThenRelease(nil, "", 0)
	client.SetCommandResponse(readHolder, sshtesting.CommandResponse{ExitCode: 1})
	assert.Empty(t, captureStderr(t, ctx.Close), "cleanup after the result must stay silent")
}

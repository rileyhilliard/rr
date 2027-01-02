package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/lock/script"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveAllLockedAction(t *testing.T) {
	sameMachine := []lockHolderDetail{{Host: "m4-mini", Pid: 46822, Command: "rr test-backend", SameMachine: true}}
	remote := []lockHolderDetail{{Host: "m4-mini", Pid: 123, Command: "rr test", SameMachine: false}}
	mixed := []lockHolderDetail{
		{Host: "m4-mini", Pid: 123, SameMachine: false},
		{Host: "m1-linux", Pid: 456, SameMachine: true},
	}

	tests := []struct {
		name     string
		mode     config.LocalFallbackMode
		holders  []lockHolderDetail
		expected allLockedAction
	}{
		{"never + remote holder", config.LocalFallbackNever, remote, actionWaitThenError},
		{"never + same machine", config.LocalFallbackNever, sameMachine, actionWaitThenError},
		{"on-unreachable + remote holder", config.LocalFallbackOnUnreachable, remote, actionWaitThenError},
		{"on-unreachable + same machine", config.LocalFallbackOnUnreachable, sameMachine, actionWaitThenError},
		{"always + remote holder", config.LocalFallbackAlways, remote, actionFallbackImmediately},
		{"always + same machine", config.LocalFallbackAlways, sameMachine, actionWaitThenFallback},
		{"always + mixed holders", config.LocalFallbackAlways, mixed, actionWaitThenFallback},
		{"always + no holder info", config.LocalFallbackAlways, nil, actionFallbackImmediately},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, resolveAllLockedAction(tt.mode, tt.holders))
		})
	}
}

func TestHolderDetails(t *testing.T) {
	started := time.Now().Add(-5 * time.Minute)
	attempts := []hostAttempt{
		{
			hostName: "m4-mini",
			wait: lock.Wait{Reason: lock.WaitHeld, Slots: 1, Wants: 1, Holders: []lock.Holding{{Info: &lock.LockInfo{
				User:     "riley",
				Hostname: "some-other-box",
				Started:  started,
				PID:      46822,
				Command:  "rr test-backend",
			}}}},
		},
		{hostName: "m1-linux", wait: lock.Wait{Reason: lock.WaitHeld, Slots: 1, Wants: 1}}, // no lock info readable
	}

	details := holderDetails(attempts)
	assert.Len(t, details, 2)

	assert.Equal(t, "m4-mini", details[0].Host)
	assert.Equal(t, "riley", details[0].User)
	assert.Equal(t, 46822, details[0].Pid)
	assert.Equal(t, "rr test-backend", details[0].Command)
	assert.InDelta(t, 300, details[0].AgeS, 5)
	assert.False(t, details[0].SameMachine)

	assert.Equal(t, "m1-linux", details[1].Host)
	assert.Zero(t, details[1].Pid)

	// In JSON, a known holder on another machine says so; an unreadable
	// holder leaves same_machine out rather than claiming false.
	raw, err := json.Marshal(details)
	require.NoError(t, err)
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, false, decoded[0]["same_machine"])
	assert.NotContains(t, decoded[1], "same_machine")
	assert.Equal(t, "m1-linux", decoded[1]["host"])
}

func TestWaitMessage(t *testing.T) {
	ours, err := lock.NewLockInfo("rr test-backend")
	require.NoError(t, err)
	ours.PID = 46822
	heldBy := func(holder lock.Holding) []lockWaitNotice {
		return []lockWaitNotice{{host: "m4-mini", wait: lock.Wait{Reason: lock.WaitHeld, Holders: []lock.Holding{holder}, Slots: 1, Wants: 1}}}
	}

	assert.Equal(t, "All hosts locked by your own runs: m4-mini: 'rr test-backend' (pid 46822, this machine); waiting up to 1m0s",
		waitMessage(heldBy(lock.Holding{Info: ours}), time.Minute))
	assert.Equal(t, "All hosts locked; waiting up to 1m0s", waitMessage(heldBy(waitingOn("pytest", "sam")), time.Minute))
}

func TestDescribeHolders(t *testing.T) {
	holders := []lockHolderDetail{
		{Host: "m4-mini", Pid: 46822, Command: "rr test-backend", SameMachine: true},
		{Host: "m1-linux", Pid: 99, SameMachine: false},
	}

	desc := describeHolders(holders)
	assert.Equal(t, "m4-mini: 'rr test-backend' (pid 46822, this machine); m1-linux (pid 99)", desc)
}

// A load-balanced fallback runs on the global config's local host when there
// is one, and bare otherwise; the warn event names where it went.
func TestFallBackLocally(t *testing.T) {
	withStructuredOutput(t)
	projectRoot := t.TempDir()
	remote := config.Host{SSH: []string{"m4-mini"}, SetupCommands: []string{"echo remote-only"}}

	tests := []struct {
		name      string
		hosts     map[string]config.Host
		wantName  string
		wantBare  bool
		wantSetup []string
	}{
		{
			name:     "no local host",
			hosts:    map[string]config.Host{"m4-mini": remote},
			wantName: "local",
			wantBare: true,
		},
		{
			name: "local host",
			hosts: map[string]config.Host{
				"m4-mini": remote,
				"dev":     {Local: true, SetupCommands: []string{"export FROM_SETUP=yes"}},
			},
			wantName:  "dev",
			wantSetup: []string{"export FROM_SETUP=yes"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &WorkflowContext{Resolved: &config.ResolvedConfig{
				Global:      &config.GlobalConfig{Hosts: tt.hosts},
				ProjectRoot: projectRoot,
			}}
			attempts := []hostAttempt{{hostName: "m4-mini"}}

			var result *findAvailableHostResult
			events := captureStderr(t, func() {
				result = fallBackLocally(ctx, fallbackDetail{Reason: host.LocalReasonAllHostsLocked}, attempts)
			})

			conn := result.conn
			assert.Equal(t, tt.wantName, conn.Name)
			assert.Equal(t, tt.wantBare, conn.IsLocal)
			assert.Equal(t, host.LocalReasonAllHostsLocked, conn.LocalReason)
			assert.Equal(t, tt.wantSetup, conn.Host.SetupCommands, "never the remote's setup")
			assert.True(t, conn.InPlace())
			if !tt.wantBare {
				assert.Equal(t, projectRoot, conn.Host.Dir)
			}
			assert.Nil(t, result.lock, "the caller locks a fallback")
			assert.Equal(t, attempts, result.hostsState)

			warn := eventsWith(parseEvents(t, events), "connect", "warn")
			require.Len(t, warn, 1)
			assert.Equal(t, tt.wantName, warn[0].Host)
			assert.Equal(t, host.LocalReasonAllHostsLocked, warn[0].Details["reason"])
		})
	}
}

func TestBuildAllHostsLockedError_NamesHoldersWithoutUnlockAdvice(t *testing.T) {
	notices := []lockWaitNotice{
		{host: "m4-mini", wait: lock.Wait{Reason: lock.WaitHeld, Holders: []lock.Holding{waitingOn("rr test-backend", "sam")}, Slots: 1, Wants: 1}},
	}

	err := buildAllHostsLockedError(notices, time.Minute)
	assert.Contains(t, err.Error(), "rr test-backend")
	assert.Contains(t, err.Error(), "rr ps")
	assert.NotContains(t, err.Error(), "unlock", "the holders are live runs, so freeing their hosts would break them")
}

// mockLockDir is where the mock hosts below keep their locks, in each mock's
// own in-memory filesystem.
const mockLockDir = "/mock-locks"

// makesLock tells the command that takes a whole host from the rest.
func makesLock(cmd string) bool { return sshtesting.LockCommand(cmd) == "claim" }

// waitedOnHost is a host the first pass found locked, as roundRobinWait gets
// it. state is what the wait then finds there: "free", "held", "full disk"
// (its lock directory can't be made) or "disconnected".
func waitedOnHost(t *testing.T, name, state string) hostAttempt {
	t.Helper()
	client := sshtesting.NewMockClient(name)
	switch state {
	case "free":
	case "held":
		client.SetCommandResponse(sshtesting.LockCommandPattern("claim"), sshtesting.CommandResponse{ExitCode: script.ExitHeld})
	case "full disk":
		client.SetCommandResponse(sshtesting.LockCommandPattern("claim"), sshtesting.CommandResponse{
			Stderr:   []byte("mkdir: No space left on device"),
			ExitCode: script.ExitFailed,
		})
	case "disconnected":
		require.NoError(t, client.Close())
	case "hung":
		return hostAttempt{hostName: name, conn: stalledHost(t, name)}
	default:
		t.Fatalf("unknown host state %q", state)
	}
	return hostAttempt{hostName: name, conn: &host.Connection{Name: name, Alias: name, Client: client}}
}

// A host whose lock directory can't be made drops out of the wait with a
// warning. The others are still waited on, and with none left the run fails
// for the reason the hosts gave.
func TestRoundRobinWait_HostThatCannotBeLocked(t *testing.T) {
	diskFull := errors.New(errors.ErrLockFailed, "Couldn't create the lock directory on zero: No space left on device", "Free some space.")
	tests := []struct {
		name        string
		states      []string // of hosts "one", "two"
		firstPass   []hostAttempt
		wantHost    string
		wantCode    string
		wantErr     string
		notInErr    string
		wantSkipped []string
	}{
		{
			name:        "another host frees up",
			states:      []string{"full disk", "free"},
			wantHost:    "two",
			wantSkipped: []string{"one"},
		},
		{
			name:        "the other host stays held",
			states:      []string{"full disk", "held"},
			wantCode:    errors.ErrLock,
			wantErr:     "two (held by",
			notInErr:    "one (held by",
			wantSkipped: []string{"one"},
		},
		{
			name:        "no host left",
			states:      []string{"full disk", "full disk"},
			wantCode:    errors.ErrLockFailed,
			wantErr:     "No space left on device",
			notInErr:    "connections lost",
			wantSkipped: []string{"one", "two"},
		},
		{
			name:        "the other host disconnects",
			states:      []string{"disconnected", "full disk"},
			wantCode:    errors.ErrLockFailed,
			wantErr:     "on two: mkdir: No space left on device",
			wantSkipped: []string{"one", "two"},
		},
		{
			name:        "the other host hangs",
			states:      []string{"hung", "full disk"},
			wantCode:    errors.ErrLockFailed,
			wantErr:     "on two: mkdir: No space left on device",
			wantSkipped: []string{"one", "two"},
		},
		{
			name:        "every host disconnects",
			states:      []string{"disconnected", "disconnected"},
			wantCode:    errors.ErrSSH,
			wantErr:     "All host connections lost while waiting",
			wantSkipped: []string{"one", "two"},
		},
		{
			name:        "every host waited on disconnects, one failed before the wait",
			states:      []string{"disconnected", "disconnected"},
			firstPass:   []hostAttempt{{hostName: "zero", lockErr: diskFull}},
			wantCode:    errors.ErrLockFailed,
			wantErr:     "on zero: No space left on device",
			wantSkipped: []string{"one", "two"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			t.Cleanup(lock.SetAnswerLimitForTesting(300 * time.Millisecond))
			lockCfg := config.LockConfig{Enabled: true, WaitTimeout: time.Second, Stale: time.Minute, Dir: mockLockDir}
			locked := []hostAttempt{waitedOnHost(t, "one", tt.states[0]), waitedOnHost(t, "two", tt.states[1])}
			attempts := slices.Concat(tt.firstPass, locked)

			var result *findAvailableHostResult
			var err error
			stderr := captureStderr(t, func() {
				result, err = roundRobinWait(&WorkflowContext{Resolved: &config.ResolvedConfig{}}, locked, lockCfg, "rr test", attempts, nil)
			})

			if tt.wantHost != "" {
				require.NoError(t, err)
				assert.Equal(t, tt.wantHost, result.conn.Name)
				require.NoError(t, result.lock.Release())
			} else {
				require.Error(t, err)
				assert.True(t, errors.IsCode(err, tt.wantCode), "want %s, got %v", tt.wantCode, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				if tt.notInErr != "" {
					assert.NotContains(t, err.Error(), tt.notInErr)
				}
			}
			var skipped []string
			for _, ev := range eventsWith(parseEvents(t, stderr), "connect", "warn") {
				skipped = append(skipped, ev.Host)
			}
			assert.Equal(t, tt.wantSkipped, skipped)
		})
	}
}

// firstHostCannotLock makes mkdir fail for the first host that tries to take
// a lock, and calls real mkdir from the second host on. onSecondHost is shell
// run as that host starts. Local hosts share one lock dir, so which host is
// asking shows only in the order: each starts with one mkdir -p.
func firstHostCannotLock(t *testing.T, onSecondHost string) {
	t.Helper()
	realPath, err := exec.LookPath("mkdir")
	require.NoError(t, err)
	bin, hostsSeen := t.TempDir(), filepath.Join(t.TempDir(), "hosts")
	script := fmt.Sprintf(`#!/bin/sh
REAL=%q
SEEN=%q
if [ "$1" = -p ]; then
  echo x >> "$SEEN"
  if [ "$(grep -c x "$SEEN")" = 2 ]; then %s; fi
elif [ "$(grep -c x "$SEEN")" = 1 ]; then
  echo "mkdir: No space left on device" >&2
  exit 1
fi
exec "$REAL" "$@"
`, realPath, hostsSeen, onSecondHost)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "mkdir"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// One host whose lock directory can't be made doesn't stop the run from
// taking, or waiting on, the next host, and stderr says it was skipped and
// why.
func TestFindAvailableHost_SkipsHostThatCannotBeLocked(t *testing.T) {
	tests := []struct {
		name       string
		secondHeld bool
	}{
		{"next host is free", false},
		{"next host is held", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			hosts := map[string]config.Host{
				"one": {Local: true, Dir: t.TempDir()},
				"two": {Local: true, Dir: t.TempDir()},
			}
			ctx, lockCfg := localHostWorkflow(t, hosts, []string{"one", "two"}, config.LocalFallbackNever)
			onSecondHost := ":"
			if tt.secondHeld {
				onSecondHost = fmt.Sprintf(`"$REAL" %q`, lock.LockDir(lockCfg))
			}
			firstHostCannotLock(t, onSecondHost)

			var result *findAvailableHostResult
			var err error
			stderr := captureStderr(t, func() {
				result, err = findAvailableHost(ctx, WorkflowOptions{Command: "rr test"})
			})

			if tt.secondHeld {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "All hosts are locked", "it waited on the held host")
			} else {
				require.NoError(t, err)
				assert.Equal(t, "two", result.conn.Name)
				require.NoError(t, result.lock.Release())
			}
			warned := eventsWith(parseEvents(t, stderr), "connect", "warn")
			require.Len(t, warned, 1)
			assert.Equal(t, "one", warned[0].Host)
			assert.Contains(t, warned[0].Details["message"], "No space left on device")
		})
	}
}

// The public code tells an agent whether waiting can help. LOCK_FAILED means
// no other run holds the lock, on the only host or on every host in the pool;
// LOCK_HELD means one does.
func TestRun_LockErrorCodes(t *testing.T) {
	tests := []struct {
		name     string
		hosts    string
		setup    func(t *testing.T, cfg config.LockConfig)
		wantCode string
	}{
		{"one host, lock dir can't be created", "[dev]", blockLockDir, "LOCK_FAILED"},
		{"several hosts, none left", "[box, dev]", blockLockDir, "LOCK_FAILED"},
		{"one host, held", "[dev]", holdMachineLock, "LOCK_HELD"},
		{"several hosts, held", "[box, dev]", holdMachineLock, "LOCK_HELD"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			projectDir, lockCfg := writeMachineLockConfigs(t, tt.hosts)
			t.Chdir(projectDir)
			tt.setup(t, lockCfg)

			marker := filepath.Join(projectDir, "ran")
			_, _, err := runQuietly(t, RunOptions{Command: "touch " + marker})
			require.Error(t, err)
			envelope := captureStderr(t, func() { reportCommandError(err) })

			var got JSONEnvelope
			require.NoError(t, json.Unmarshal([]byte(envelope), &got), envelope)
			require.NotNil(t, got.Error)
			assert.Equal(t, tt.wantCode, got.Error.Code, envelope)
			assert.NoFileExists(t, marker)
		})
	}
}

// hookedClient calls onExec before each command, and onAlive before each
// check of the connection.
type hookedClient struct {
	*sshtesting.MockClient
	onExec  func(cmd string)
	onAlive func()
}

func (c hookedClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	if c.onExec != nil {
		c.onExec(cmd)
	}
	return c.MockClient.Exec(cmd)
}

func (c hookedClient) SendRequest(name string, wantReply bool, payload []byte) (bool, []byte, error) {
	if c.onAlive != nil {
		c.onAlive()
	}
	return c.MockClient.SendRequest(name, wantReply, payload)
}

// Ctrl+C is INTERRUPTED at any point of the wait, also while a host's lock
// is failing, and the message names only the hosts still waited on.
func TestRoundRobinWait_InterruptedWhileALockFails(t *testing.T) {
	onMkdir := func(cancel func()) hookedClient {
		return hookedClient{onExec: func(cmd string) {
			if makesLock(cmd) {
				cancel()
			}
		}}
	}
	tests := []struct {
		name        string
		states      []string // of hosts "one", "two"
		hook        func(cancel func()) hookedClient
		hookedHost  int
		wantHosts   string
		wantSkipped int
	}{
		{"between tries at the lock", []string{"full disk", "full disk"}, onMkdir, 0, "on one, two\n", 0},
		{"as the last host drops out", []string{"full disk", "full disk"}, func(cancel func()) hookedClient {
			return hookedClient{onAlive: cancel}
		}, 1, "", 2},
		{"after a host dropped out", []string{"full disk", "held"}, onMkdir, 1, "on two\n", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			cancelCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			locked := []hostAttempt{waitedOnHost(t, "one", tt.states[0]), waitedOnHost(t, "two", tt.states[1])}
			hooked := tt.hook(cancel)
			hooked.MockClient = locked[tt.hookedHost].conn.Client.(*sshtesting.MockClient)
			locked[tt.hookedHost].conn.Client = hooked
			lockCfg := config.LockConfig{Enabled: true, WaitTimeout: time.Minute, Stale: time.Minute, Dir: mockLockDir}

			var err error
			stderr := captureStderr(t, func() {
				_, err = roundRobinWait(&WorkflowContext{Resolved: &config.ResolvedConfig{}, ctx: cancelCtx, cancel: cancel}, locked, lockCfg, "rr test", locked, nil)
			})

			require.Error(t, err)
			assert.True(t, errors.IsCode(err, errors.ErrInterrupted), "got %v", err)
			assert.Contains(t, err.Error(), tt.wantHosts)
			assert.Len(t, eventsWith(parseEvents(t, stderr), "connect", "warn"), tt.wantSkipped)
		})
	}
}

// blockLockDir puts a file where the lock directory goes, so it can't be
// made, even by root.
func blockLockDir(t *testing.T, cfg config.LockConfig) {
	t.Helper()
	require.NoError(t, os.MkdirAll(cfg.Dir, 0o755))
	require.NoError(t, os.WriteFile(lock.LockDir(cfg), nil, 0o644))
}

// Ctrl+C before the wait starts, while the first host's lock is failing,
// stops the run there: no warning about it and no other host tried.
func TestFindAvailableHost_InterruptedWhileALockFails(t *testing.T) {
	withStructuredOutput(t)
	hosts := map[string]config.Host{
		"one": {Local: true, Dir: t.TempDir()},
		"two": {Local: true, Dir: t.TempDir()},
	}
	ctx, lockCfg := localHostWorkflow(t, hosts, []string{"one", "two"}, config.LocalFallbackNever)
	blockLockDir(t, lockCfg)
	ctx.ctx, ctx.cancel = context.WithCancel(context.Background())
	ctx.cancel()

	var err error
	stderr := captureStderr(t, func() { _, err = findAvailableHost(ctx, WorkflowOptions{Command: "rr test"}) })

	assert.True(t, errors.IsCode(err, errors.ErrInterrupted), "got %v", err)
	assert.Empty(t, stderr)
}

// With local_fallback: always, a wait that ends because no host can create
// its lock is an error, as it is before the wait. Running here as "all hosts
// locked" would hide a problem that comes back on every run.
func TestFindAvailableHost_LockFailureInWaitDoesNotFallBack(t *testing.T) {
	withStructuredOutput(t)
	hosts := map[string]config.Host{"one": {Local: true, Dir: t.TempDir()}}
	ctx, lockCfg := localHostWorkflow(t, hosts, []string{"one"}, config.LocalFallbackAlways)
	ctx.Resolved.Project.Lock.WaitTimeout = 20 * time.Second
	// The pool stands in for remote hosts: a busy local host in the global
	// config rules a fallback out by itself.
	ctx.Resolved.Global = &config.GlobalConfig{Version: 1}

	// The lock directory is a link to one this process holds, so that taking
	// the target away turns a held lock into one that can't be made, with no
	// moment in between where it's free.
	target := filepath.Join(t.TempDir(), "held")
	require.NoError(t, os.MkdirAll(lockCfg.Dir, 0o755))
	require.NoError(t, os.Mkdir(target, 0o755))
	info, err := lock.NewLockInfo("rr test (other run)")
	require.NoError(t, err)
	data, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(target, "info.json"), data, 0o644))
	require.NoError(t, os.Symlink(target, lock.LockDir(lockCfg)))
	onPhaseEvent(t, "connect", "waiting", func() { _ = os.Rename(target, target+"-gone") })

	result, err := findAvailableHost(ctx, WorkflowOptions{Command: "rr test"})
	require.Error(t, err)
	assert.Nil(t, result)
	assert.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
}

// Ctrl+C while a parallel run's only host is failing to create its lock exits
// 130 with INTERRUPTED. No subtask ran, so it's neither a success nor a list
// of failures to retry.
func TestRunParallelTask_InterruptedWhileALockFailsExits130(t *testing.T) {
	projectDir, _ := writeMachineLockConfigs(t, "[dev]")
	realMkdir, err := exec.LookPath("mkdir")
	require.NoError(t, err)
	bin, started := t.TempDir(), filepath.Join(t.TempDir(), "started")
	require.NoError(t, os.WriteFile(filepath.Join(bin, "mkdir"), []byte(fmt.Sprintf(`#!/bin/sh
if [ "$1" != -p ]; then exec %q "$@"; fi
touch %q
sleep 1
echo "mkdir: No space left on device" >&2
exit 1
`, realMkdir, started)), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := startRR(t, projectDir, "pair", "--local", "--no-logs")
	require.Eventually(t, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "the run tries to take the lock")
	require.NoError(t, p.cmd.Process.Signal(os.Interrupt))

	err = p.wait(t, 20*time.Second)
	stderr := p.stderr.String()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, stderr)
	assert.Equal(t, 130, exitErr.ExitCode(), stderr)
	assert.Contains(t, stderr, `"code": "INTERRUPTED"`)
	assert.NotContains(t, stderr, `"type":"result"`, "no result event: no subtask ran")
}

func TestHolderWaiting(t *testing.T) {
	for _, phase := range []string{"lock", "connect"} {
		t.Run(phase, func(t *testing.T) {
			// Keep shell startup time out of the slow host timer.
			synctest.Test(t, func(t *testing.T) {
				ctx := stalledWorkflow(t, config.LocalFallbackNever)
				ctx.Resolved.Project.Lock.WaitTimeout = 50 * time.Millisecond
				ctx.Resolved.Project.Lock.Dir = t.TempDir()
				conn := host.NewLocalHostConnection("mini", config.Host{Local: true})
				owner := host.NewLocalHostConnection("mini", config.Host{Local: true})
				t.Cleanup(func() { assert.NoError(t, owner.Close()) })
				command := "make test " + strings.Repeat("x", 80)
				holder, err := lock.TryAcquire(owner, ctx.Resolved.Project.Lock, command)
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, holder.Release()) })
				stderr := captureStderr(t, func() {
					if phase == "lock" {
						ctx.Conn = conn
						err = lockPhase(ctx, WorkflowOptions{Host: "mini"})
					} else {
						_, err = tryHosts(ctx, WorkflowOptions{}, []string{"mini"}, func(string) (*host.Connection, error) { return conn, nil })
					}
				})
				require.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
				waiting := eventsWith(parseEvents(t, stderr), phase, "waiting")
				require.Len(t, waiting, 1)
				details := waiting[0].Details
				assert.Contains(t, details["message"], "make test...")
				assert.NotContains(t, details["message"], command)
				holders := details["holders"].([]any)
				require.Len(t, holders, 1)
				assert.Equal(t, command, holders[0].(map[string]any)["command"])
			})
		})
	}
}

func TestStopWaiting(t *testing.T) {
	for _, stalled := range []bool{false, true} {
		t.Run(fmt.Sprintf("stalled=%t", stalled), func(t *testing.T) {
			ctx := stalledWorkflow(t, config.LocalFallbackNever)
			ctx.ctx, ctx.cancel = context.WithCancel(t.Context())
			attempt := waitedOnHost(t, "mini", "held")
			block := blockCommand(t)
			attempt.conn.Client = hookedClient{MockClient: attempt.conn.Client.(*sshtesting.MockClient), onExec: func(cmd string) {
				if makesLock(cmd) {
					ctx.cancel()
					if stalled {
						block(cmd)
					}
				}
			}}
			_, err := roundRobinWait(ctx, []hostAttempt{attempt}, ctx.Resolved.Project.Lock, "test", nil, nil)
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, "INTERRUPTED", ErrorToJSON(err).Code)
			if stalled {
				assert.ErrorIs(t, err, sshutil.ErrNoAnswer)
				assert.Equal(t, "Stopped while waiting for 'mini' to answer", ErrorToJSON(err).Message)
			} else {
				assert.Equal(t, "Stopped waiting for the lock on mini", ErrorToJSON(err).Message)
			}
		})
	}
}

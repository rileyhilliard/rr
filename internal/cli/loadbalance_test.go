package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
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
			lockInfo: &lock.LockInfo{
				User:     "riley",
				Hostname: "some-other-box",
				Started:  started,
				PID:      46822,
				Command:  "rr test-backend",
			},
		},
		{hostName: "m1-linux"}, // no lock info readable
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
	sameMachine := []lockHolderDetail{{Host: "m4-mini", Pid: 46822, Command: "rr test-backend", SameMachine: true}}
	remote := []lockHolderDetail{{Host: "m4-mini", Pid: 123, SameMachine: false}}

	msg := waitMessage(sameMachine, time.Minute)
	assert.Contains(t, msg, "your own runs")
	assert.Contains(t, msg, "pid 46822: rr test-backend")
	assert.Contains(t, msg, "1m0s")

	msg = waitMessage(remote, time.Minute)
	assert.Contains(t, msg, "All hosts locked")
	assert.NotContains(t, msg, "your own runs")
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

func TestBuildAllHostsLockedError_NoForceUnlockMention(t *testing.T) {
	lockedHosts := []hostAttempt{
		{hostName: "m4-mini", lockHolder: "'rr test-backend' held by riley@mac (pid 46822, this machine)"},
	}

	err := buildAllHostsLockedError(lockedHosts, time.Minute)
	assert.Contains(t, err.Error(), "rr unlock --all")
	assert.Contains(t, err.Error(), "rr test-backend")
	assert.NotContains(t, err.Error(), "--force-unlock")
}

// mockLockDir is where the mock hosts below keep their locks, in each mock's
// own in-memory filesystem.
const mockLockDir = "/mock-locks"

// waitedOnHost is a host the first pass found locked, as roundRobinWait gets
// it. state is what the wait then finds there: "free", "held", "full disk"
// (its lock directory can't be made) or "disconnected".
func waitedOnHost(t *testing.T, name, state string) hostAttempt {
	t.Helper()
	client := sshtesting.NewMockClient(name)
	switch state {
	case "free":
	case "held":
		require.NoError(t, client.GetFS().MkdirAll(mockLockDir+"/rr.lock"))
	case "full disk":
		client.SetCommandResponse(fmt.Sprintf("mkdir %q", mockLockDir+"/rr.lock"), sshtesting.CommandResponse{
			Stderr:   []byte("mkdir: No space left on device"),
			ExitCode: 1,
		})
	case "disconnected":
		require.NoError(t, client.Close())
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
			lockCfg := config.LockConfig{Enabled: true, WaitTimeout: time.Second, Stale: time.Minute, Dir: mockLockDir}
			locked := []hostAttempt{waitedOnHost(t, "one", tt.states[0]), waitedOnHost(t, "two", tt.states[1])}
			attempts := slices.Concat(tt.firstPass, locked)

			var result *findAvailableHostResult
			var err error
			stderr := captureStderr(t, func() {
				result, err = roundRobinWait(&WorkflowContext{}, locked, lockCfg, "rr test", attempts, nil)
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
	lockDirBlocked := func(t *testing.T, cfg config.LockConfig) {
		// A file where the lock directory goes, so mkdir fails even for root.
		require.NoError(t, os.MkdirAll(cfg.Dir, 0o755))
		require.NoError(t, os.WriteFile(lock.LockDir(cfg), nil, 0o644))
	}
	tests := []struct {
		name     string
		hosts    string
		setup    func(t *testing.T, cfg config.LockConfig)
		wantCode string
	}{
		{"one host, lock dir can't be created", "[dev]", lockDirBlocked, "LOCK_FAILED"},
		{"several hosts, none left", "[box, dev]", lockDirBlocked, "LOCK_FAILED"},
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

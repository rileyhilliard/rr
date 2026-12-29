//go:build !windows

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/logins"
	"github.com/rileyhilliard/rr/internal/monitor"
)

func TestLoginLookCommands(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	hosts := map[string]config.Host{
		"x":     {SSH: []string{"shared", "fallback"}},
		"other": {SSH: []string{"shared"}},
		"new":   {SSH: []string{"new"}},
		"local": {Local: true},
	}
	synctest.Test(t, func(t *testing.T) {
		for range 18 {
			require.NoError(t, checkLooks("rr monitor --once", []string{"x", "local"}, hosts))
		}
		for range 2 {
			require.NoError(t, checkLooks("rr ps", []string{"other", "local"}, hosts))
		}
		start := time.Now()
		err := checkLooks("rr status", []string{"new", "x"}, hosts)
		require.True(t, errors.IsCode(err, errors.ErrRateLimited))
		assert.Equal(t, time.Second, time.Since(start))
		detail := ErrorToJSON(err)
		assert.Equal(t, "RATE_LIMITED", detail.Code)
		assert.Equal(t, "rr commands on this machine have checked 'x' 20 times in the last minute, 18 of them with 'rr monitor --once'. Each check logs in to the host again.", detail.Message)
		assert.Equal(t, map[string]int{"retry_after_seconds": 59}, detail.Details)
		for _, text := range []string{"CPU, RAM and lock holders", "rr monitor --json --interval 5s --for 10m", "logs in once per host", "details.timing", "details.load", "start the run", "first free host or queues"} {
			assert.Contains(t, detail.Suggestion, text)
		}
		for range 20 {
			require.NoError(t, checkLooks("rr status", []string{"new", "local"}, hosts), "no partial charge or local limit")
		}
		time.Sleep(59 * time.Second) // advance the virtual clock to the minute boundary
		require.NoError(t, checkLooks("rr ps", []string{"x"}, hosts))
	})
}

func lookServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var connections atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return // listener closed during cleanup
			}
			connections.Add(1)
			_ = conn.Close() // a refused look shouldn't get here
		}
	}()
	t.Cleanup(func() {
		require.NoError(t, ln.Close())
		<-done
		assert.Zero(t, connections.Load(), "a refused command must not dial any host")
	})
	return ln.Addr().String()
}

func TestLoginLookOutput(t *testing.T) {
	addr := lookServer(t)
	writePsGlobalConfig(t, fmt.Sprintf("version: 1\nhosts:\n  y: {ssh: ['%s'], dir: ~/app}\n  x: {ssh: ['%s'], dir: ~/app}\n", addr, "user@"+addr))
	inProject(t, "version: 1\nhosts: [y, x]\n")
	for range 20 {
		require.Empty(t, logins.Default.Look("rr ps", []string{"user@" + addr}))
	}
	got := runPsProcess(t, "monitor", "--once", "--json")
	require.Equal(t, 1, got.code)
	require.JSONEq(t, got.stdout, got.stderr, "the pipeline must leave the same error visible on stderr")
	assert.Equal(t, 1, strings.Count(got.stderr, "\n"))
	var env JSONEnvelope
	require.NoError(t, json.Unmarshal([]byte(got.stdout), &env))
	require.False(t, env.Success)
	require.NotNil(t, env.Error)
	assert.Equal(t, "RATE_LIMITED", env.Error.Code)
	assert.Contains(t, env.Error.Message, "checked 'x' 20 times")
	assert.Contains(t, env.Error.Suggestion, "rr monitor --json --interval 5s --for 10m")
	assert.Equal(t, map[string]any{"hosts": []any{}}, env.Data)
	if jq, err := exec.LookPath("jq"); err == nil { // jq is optional on CI runners
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		filter := exec.CommandContext(ctx, jq, ".data.hosts[]")
		filter.Stdin = strings.NewReader(got.stdout)
		out, err := filter.CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Empty(t, out)
	}
	pretty := runPsProcess(t, "ps", "--pretty")
	require.Equal(t, 1, pretty.code)
	assert.Empty(t, pretty.stdout)
	assert.Contains(t, pretty.stderr, env.Error.Message)
	assert.Contains(t, pretty.stderr, env.Error.Suggestion)
}

func TestLoginRunAndWatchAfterLooks(t *testing.T) {
	statusProject(t, "free")
	for range 20 {
		require.Empty(t, logins.Default.Look("rr status", []string{"free-ssh"}))
	}
	hosts := map[string]config.Host{"free": {SSH: []string{"free-ssh"}}}
	ctx := stalledWorkflow(t, config.LocalFallbackNever)
	ctx.selector = host.NewSelector(hosts)
	result, err := findAvailableHost(ctx, WorkflowOptions{SkipLock: true})
	require.NoError(t, err)
	ctx.Conn = result.conn
	assert.Equal(t, "free", ctx.Conn.Name)
	pool := monitor.NewPool(hosts, 5*time.Second)
	t.Cleanup(pool.Close)
	client, err := pool.Get(t.Context(), "free")
	require.NoError(t, err)
	assert.Equal(t, "free-ssh", client.Host)
}

// Each command that only looks counts its own looks, and is refused for them.
// The watch logs in once per host, so it's neither.
func TestLoginLooksByCommand(t *testing.T) {
	for command, args := range map[logins.LookCommand][]string{
		logins.Ps:          {"ps"},
		logins.Status:      {"status"},
		logins.MonitorOnce: {"monitor", "--once", "--json"},
	} {
		t.Run(string(command), func(t *testing.T) {
			statusProject(t, "free")
			got := runPsProcess(t, args...)
			require.Equal(t, 0, got.code, got.stderr)
			require.Len(t, loginRecords(t, string(command)), 1)
			for range 19 {
				require.Empty(t, logins.Default.Look(command, []string{"free-ssh"}))
			}
			logged := loginRecords(t, "login")

			got = runPsProcess(t, args...)
			require.Equal(t, 1, got.code)
			assert.Contains(t, got.stdout, `"RATE_LIMITED"`)
			assert.Equal(t, logged, loginRecords(t, "login"), "no login for a refused look")
			assert.Len(t, loginRecords(t, string(command)), 20)

			watch := runPsProcess(t, "monitor", "--json", "--interval", "2s", "--for", "2s")
			assert.Contains(t, watch.stdout, `"type":"reading"`)
			assert.NotContains(t, watch.stdout+watch.stderr, "RATE_LIMITED")
			assert.Len(t, loginRecords(t, string(command)), 20)
		})
	}
}

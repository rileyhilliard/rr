package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/monitor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWatchReading(t *testing.T) {
	data, err := json.Marshal(watchReading(snapshotAt, []monitor.WatchSample{
		{HostResult: fullHostResult()},
		{HostResult: monitor.HostResult{Alias: "slow"}, Late: true},
	}))
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"type":"reading","timestamp":"2026-01-12T15:04:05Z","hosts":[
			{"name":"builder","alias":"builder-tailscale","online":true,"latency_ms":12.5,"platform":"linux",
			 "cpu":{"percent":42.57,"cores":8,"load":[1.5,1.25,1],"temp_c":61.5},
			 "ram":{"used_bytes":8589934592,"total_bytes":34359738368,"percent":25},
			 "gpu":{"name":"NVIDIA RTX 4090","percent":88,"memory_used_bytes":4294967296,"memory_total_bytes":25769803776,"temp_c":71,"power_watts":320},
			 "disk":{"used_bytes":214748364800,"total_bytes":536870912000,"percent":40,"read_bytes_per_sec":1024,"write_bytes_per_sec":2048},
			 "net":{"rx_bytes_per_sec":3000,"tx_bytes_per_sec":4000},
			 "lock":{"holder":"riley@laptop","command":"go test ./...","started":"2026-01-12T15:00:00Z"}},
			{"name":"slow","late":true}
		]}`, string(data))
}

func TestMonitorWatchFlags(t *testing.T) {
	for _, tt := range []struct {
		args       string
		suggestion string
	}{
		{"--once --json --interval 5s", "rr monitor --json --interval 5s --for 10m"},
		{"--once --for 30m", "rr monitor --json --interval 5s --for 10m"},
		{"--for 1m", "rr monitor --json"},
		{"--json --interval 1999ms", "--interval to 2s"},
		{"--json --interval bad", "--interval 5s"},
		{"--json --for bad", "--for 10m"},
		{"--json --for 0s", "--for 10m"},
		{"--json --for -5s", "--for 10m"},
	} {
		t.Run(tt.args, func(t *testing.T) {
			resetMonitorFlags()
			t.Cleanup(resetMonitorFlags)
			require.NoError(t, monitorCmd.ParseFlags(strings.Fields(tt.args)))
			err := monitorCmd.RunE(monitorCmd, nil)
			require.True(t, errors.IsCode(err, errors.ErrConfig), "got %v", err)
			assert.Contains(t, ErrorToJSON(err).Suggestion, tt.suggestion)
		})
	}
}

func TestMonitorWatchHelp(t *testing.T) {
	_, examples, ok := strings.Cut(monitorCmd.Long, "Examples:\n")
	require.True(t, ok)
	assert.True(t, strings.HasPrefix(strings.TrimSpace(examples), "rr monitor --json --interval 5s --for 10m"))
	assert.Contains(t, monitorCmd.Long, "instead of a loop around --once")
	assert.Contains(t, monitorCmd.Long, "finished run")
	assert.Equal(t, "30m", monitorCmd.Flags().Lookup("for").DefValue)
}

// Run the real CLI in a child with a local host and a shell that returns
// fixture output. No metrics commands run on the test machine.
func watchChild(t *testing.T, args ...string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(home, ".rr"), 0o755))
	global := "version: 1\nhosts:\n  box:\n    local: true\n"
	require.NoError(t, os.WriteFile(filepath.Join(home, ".rr", "config.yaml"), []byte(global), 0o600))
	project := "version: 1\nhosts: [box]\nmonitor:\n  interval: 1s\n"
	require.NoError(t, os.WriteFile(filepath.Join(home, ".rr.yaml"), []byte(project), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "sh"), []byte("#!/bin/sh\necho Linux\n"), 0o700))

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, exe, append([]string{"monitor"}, args...)...)
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+home, runCLIEnv+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	t.Cleanup(func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd, &stderr
}

func TestWatchCLI(t *testing.T) {
	t.Run("SIGTERM", func(t *testing.T) { testWatchSignal(t, syscall.SIGTERM) })
	t.Run("SIGINT", func(t *testing.T) { testWatchSignal(t, os.Interrupt) })
	t.Run("no terminal", func(t *testing.T) {
		t.Parallel()
		cmd, stderr := watchChild(t)
		out, err := cmd.Output()
		require.Error(t, err)
		assert.Equal(t, 1, cmd.ProcessState.ExitCode())
		assert.Empty(t, out)
		assert.Contains(t, stderr.String(), "rr monitor --json")
		assert.Contains(t, stderr.String(), "rr monitor --once --json")
	})
}

func testWatchSignal(t *testing.T, sig os.Signal) {
	t.Helper()
	t.Parallel()
	cmd, stderr := watchChild(t, "--json", "--interval", "2s")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	reader := bufio.NewReader(stdout)
	first, err := reader.ReadBytes('\n')
	require.NoError(t, err)
	require.NoError(t, cmd.Process.Signal(sig))
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Error(t, cmd.Wait())
	assert.Empty(t, stderr.String())
	assert.Equal(t, 130, cmd.ProcessState.ExitCode())
	assert.Contains(t, string(first), `"type":"reading"`)
	assert.JSONEq(t, `{"type":"end","reason":"stopped","readings":1}`, string(rest))
}

func TestWatchDuration(t *testing.T) {
	for _, tc := range []struct {
		reason string
		exit   int
	}{
		{"time_up", 0},
		{"no_hosts", 1},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			t.Parallel()
			cmd, stderr := watchChild(t, "--json", "--for", "2s", "--hosts", "box")
			if tc.exit == 1 {
				require.NoError(t, os.Remove(filepath.Join(cmd.Dir, "sh")))
			}
			out, err := cmd.Output()
			require.Equal(t, tc.exit, cmd.ProcessState.ExitCode(), "%v: %s", err, stderr)
			assert.Empty(t, stderr.String())
			lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
			require.Len(t, lines, 2, "dashboard interval must not apply to a watch")
			var line MonitorOutput
			require.NoError(t, json.Unmarshal([]byte(lines[0]), &line))
			require.Len(t, line.Hosts, 1)
			assert.Equal(t, "box", line.Hosts[0].Name)
			assert.Equal(t, tc.exit == 0, line.Hosts[0].Online)
			var end watchEnd
			require.NoError(t, json.Unmarshal([]byte(lines[1]), &end))
			assert.Equal(t, "end", end.Type)
			assert.Equal(t, tc.reason, end.Reason)
			assert.Equal(t, 1, end.Readings)
			if tc.exit == 1 {
				assert.NotEmpty(t, line.Hosts[0].Error)
				require.NotNil(t, end.Error)
				assert.NotEmpty(t, end.Error.Suggestion)
			} else {
				assert.Nil(t, end.Error)
			}
		})
	}
}

func TestWatchClosedOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		require.NoError(t, r.Close())
		defer w.Close()
		c := monitor.NewCollector(nil)
		defer c.Close()
		start := time.Now()
		err := writeWatch(t.Context(), w, c, 2*time.Second, time.Minute)
		require.ErrorIs(t, err, io.ErrClosedPipe)
		assert.Equal(t, 2*time.Second, time.Since(start), "stop after the first failed write")
	})
}

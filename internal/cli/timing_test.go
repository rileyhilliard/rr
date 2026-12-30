package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rileyhilliard/rr/internal/load"
	"github.com/rileyhilliard/rr/internal/parallel"
	"github.com/rileyhilliard/rr/internal/parallel/logs"
)

func TestTimingLockWait(t *testing.T) {
	for _, tc := range []struct {
		name, phase string
		args        []string
	}{
		{"pinned", "lock", []string{"run", "--host", "dev", "true"}},
		{"balanced", "connect", []string{"run", "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, cfg := writeMachineLockConfigs(t, "[box, dev]")
			project := "version: 1\nhosts: [box, dev]\nlock: {timeout: 15s, wait_timeout: 15s, dir: " + cfg.Dir + "}\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".rr.yaml"), []byte(project), 0o600))
			held := holdLocalHostLock(t, cfg)
			p := startRR(t, dir, tc.args...)
			require.Eventually(t, func() bool {
				return strings.Contains(p.stderr.String(), `"phase":"`+tc.phase+`","status":"waiting"`)
			}, 10*time.Second, 20*time.Millisecond, "run never queued")
			require.NoError(t, held.Release())
			require.NoError(t, p.wait(t, 20*time.Second), p.stderr.String())

			events := parseEvents(t, p.stderr.String())
			result := resultEvent(t, events)
			assert.Equal(t, "dev", result.Host)
			timing := result.Details["timing"].(map[string]any)
			queue := timing["queue_s"].(float64)
			assert.Positive(t, queue)
			// The result includes work outside these phases. Allow half a
			// millisecond of rounding per field, even on a busy machine.
			used := timing["connect_s"].(float64) + queue + timing["exec_s"].(float64)
			assert.LessOrEqual(t, used, result.Duration+0.0015, "connect and queue must count the wait once")
		})
	}
}

func TestTimingWithoutPhases(t *testing.T) {
	writeGlobalConfig(t, "version: 1\n")
	dir := inProject(t, `version: 1
tasks:
  prepare:
    setup: sleep 0.01
    run: sleep 0.01
  suite:
    depends: [prepare]
    run: sleep 0.01
  broken:
    setup: sleep 0.01
    run: sleep 0.005 && exit 7
  blocked:
    setup: sleep 0.005 && exit 8
    run: exit 9
`)
	for _, tc := range []struct {
		name    string
		args    []string
		code    int
		setup   bool
		minExec float64
	}{
		{"failed command", []string{"run", "sleep 0.005 && exit 3"}, 3, false, 0.005},
		{"failed task", []string{"broken"}, 7, true, 0.005},
		{"failed setup", []string{"blocked"}, 8, true, 0},
		{"dependencies", []string{"suite"}, 0, true, 0.02},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := runRR(t, dir, "", append([]string{tc.args[0], "--no-phases", "--local"}, tc.args[1:]...)...)
			require.Equal(t, tc.code, out.code, out.stderr)
			events := parseEvents(t, out.stderr)
			require.Len(t, events, 1)
			result := resultEvent(t, events)
			require.Contains(t, result.Details, "timing")
			timing := result.Details["timing"].(map[string]any)
			require.Len(t, timing, 5)
			for _, field := range []string{"connect_s", "queue_s", "sync_s"} {
				assert.Equal(t, 0.0, timing[field], field)
			}
			setup, exec := timing["setup_s"].(float64), timing["exec_s"].(float64)
			assert.Equal(t, tc.setup, setup > 0)
			if tc.minExec == 0 {
				assert.Zero(t, exec)
			} else {
				assert.GreaterOrEqual(t, exec, tc.minExec)
			}
			assert.LessOrEqual(t, setup+exec, result.Details["exec_duration_s"].(float64)+0.001)
		})
	}
}

func TestTimingMilliseconds(t *testing.T) {
	d := parallel.PhaseDurations{Sync: 5 * time.Millisecond, Exec: 1500 * time.Microsecond}
	data, err := json.Marshal(d.Seconds())
	require.NoError(t, err)
	assert.JSONEq(t, `{"connect_s":0,"queue_s":0,"sync_s":0.005,"setup_s":0,"exec_s":0.002}`, string(data))
}

func TestTimingRepeatSummary(t *testing.T) {
	writeGlobalConfig(t, "version: 1\n")
	dir := inProject(t, "version: 1\ntasks:\n  check: {setup: 'sleep 0.01', run: 'exit 4'}\n")
	for _, args := range [][]string{{"check"}, {"run", "exit 4"}} {
		t.Run(args[0], func(t *testing.T) {
			out := runRR(t, dir, "", append([]string{args[0], "--no-phases", "--local", "--repeat", "2"}, args[1:]...)...)
			require.Equal(t, 1, out.code, out.stderr)
			result := resultEvent(t, parseEvents(t, out.stderr))
			require.Positive(t, result.Duration)
			require.Contains(t, result.Details, "timing")
			data, err := os.ReadFile(filepath.Join(result.Details["log_dir"].(string), "summary.json"))
			require.NoError(t, err)
			var summary struct {
				Duration float64               `json:"duration_s"`
				Timing   map[string]any        `json:"timing"`
				Tasks    []logs.TaskResultJSON `json:"task_results"`
			}
			require.NoError(t, json.Unmarshal(data, &summary))
			assert.Equal(t, result.Duration, summary.Duration)
			require.Equal(t, result.Details["timing"], summary.Timing)
			require.Len(t, summary.Tasks, 2)
			host := summary.Timing["hosts"].(map[string]any)["local"].(map[string]any)
			assert.Equal(t, args[0] == "check", host["setup_s"].(float64) > 0)
			assert.Equal(t, summary.Timing["exec_s"], host["exec_s"])
			for _, task := range summary.Tasks {
				d, err := time.ParseDuration(task.Duration)
				require.NoError(t, err)
				assert.Positive(t, task.DurationS)
				assert.Equal(t, d.Seconds(), task.DurationS)
			}
		})
	}
}

func TestTimingLegacySummary(t *testing.T) {
	writeGlobalConfig(t, "version: 1\n")
	dir := inProject(t, "version: 1\n")
	const name = "suite-20250101-120000"
	path := filepath.Join(os.Getenv("HOME"), ".rr", "logs", name)
	require.NoError(t, os.MkdirAll(path, 0o700))
	old := []byte(`{"task_name":"suite","duration":"2s","task_results":[{"task_name":"one","duration":"1s"}]}`)
	require.NoError(t, os.WriteFile(filepath.Join(path, "summary.json"), old, 0o600))
	out := runRR(t, dir, "", "logs")
	require.Zero(t, out.code, out.stderr)
	assert.Contains(t, out.stdout, name)
	var summary logs.SummaryJSON
	require.NoError(t, json.Unmarshal(old, &summary))
	assert.Equal(t, "2s", summary.Duration)
	require.Len(t, summary.TaskResults, 1)
	assert.Equal(t, "1s", summary.TaskResults[0].Duration)
}

func init() {
	if os.Getenv(runCLIEnv) == "1" && os.Getenv("RR_TEST_LOAD") == "1" {
		load.SetIntervalForTesting(100 * time.Millisecond)
	}
}

// A command waits for two complete samples, then finishes while the third
// session is open. The login count includes every connection to this host.
type loadHost struct {
	logins   atomic.Int32
	readings atomic.Int32
	next     chan struct{}
}

func (h *loadHost) serve(conn net.Conn, cfg *ssh.ServerConfig) {
	defer conn.Close()
	_, channels, requests, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	h.logins.Add(1)
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { ssh.DiscardRequests(requests) })
	for session := range channels {
		ch, reqs, err := session.Accept()
		if err != nil {
			return
		}
		wg.Go(func() { h.answer(ch, reqs) })
	}
}

func (h *loadHost) answer(ch ssh.Channel, requests <-chan *ssh.Request) {
	defer ch.Close()
	for r := range requests {
		var p struct{ Command string }
		if r.Type != "exec" || ssh.Unmarshal(r.Payload, &p) != nil {
			_ = r.Reply(false, nil)
			continue
		}
		_ = r.Reply(true, nil)
		switch {
		case strings.Contains(p.Command, "/proc/stat"):
			n := h.readings.Add(1)
			if n%3 == 0 {
				select {
				case h.next <- struct{}{}:
				case <-time.After(5 * time.Second):
				}
				ssh.DiscardRequests(requests)
				return
			}
			_, _ = fmt.Fprintf(ch, "cpu %d 0 0 %d\ncpu0 1 0 0 1\n---\nMemTotal: 100 kB\nMemFree: 20 kB\nCached: 10 kB\n", n, 3*n)
		case strings.Contains(p.Command, "wait-for-load"):
			select {
			case <-h.next:
			case <-time.After(5 * time.Second):
				return
			}
		}
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
		return
	}
}

func loadProject(t *testing.T, h *loadHost) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { h.serve(conn, cfg) })
		}
	})
	writeGlobalConfig(t, fmt.Sprintf("version: 1\nhosts:\n  box: {ssh: ['%s'], dir: ~/app}\n", ln.Addr()))
	home := os.Getenv("HOME")
	block, err := ssh.MarshalPrivateKey(key, "")
	require.NoError(t, err)
	t.Setenv("RR_TEST_SSH_KEY", filepath.Join(home, "key"))
	require.NoError(t, os.WriteFile(os.Getenv("RR_TEST_SSH_KEY"), pem.EncodeToMemory(block), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".ssh"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte("Host *\n  StrictHostKeyChecking no\n  UserKnownHostsFile /dev/null\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "rsync"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", home+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("RR_TEST_LOAD", "1")
	return inProject(t, `version: 1
hosts: [box]
lock: {enabled: false}
tasks:
  prep: {run: "true"}
  test: {run: wait-for-load}
  suite: {depends: [prep], run: wait-for-load}
`)
}

func TestLoadOnOneLogin(t *testing.T) {
	for _, args := range [][]string{
		{"run", "wait-for-load"}, {"exec", "wait-for-load"}, {"test"}, {"suite"},
		{"test", "--repeat", "2"}, {"run", "--repeat", "2", "wait-for-load"},
	} {
		name := args[0]
		if slices.Contains(args, "--repeat") {
			name += " repeat"
		}
		t.Run(name, func(t *testing.T) {
			h := &loadHost{next: make(chan struct{})}
			out := runRR(t, loadProject(t, h), "", args...)
			require.Zero(t, out.code, out.stderr)
			result := resultEvent(t, parseEvents(t, out.stderr))
			assert.EqualValues(t, 1, h.logins.Load())
			if !slices.Contains(args, "--repeat") {
				checkLoad(t, result.Details)
				return
			}
			data, err := os.ReadFile(filepath.Join(result.Details["log_dir"].(string), "summary.json"))
			require.NoError(t, err)
			var summary struct{ Timing map[string]any }
			require.NoError(t, json.Unmarshal(data, &summary))
			require.Equal(t, result.Details["timing"], summary.Timing)
			tasks := summary.Timing["tasks"].([]any)
			require.Len(t, tasks, 2)
			for _, task := range tasks {
				checkLoad(t, task.(map[string]any))
			}
		})
	}
}

func checkLoad(t *testing.T, details map[string]any) {
	t.Helper()
	assert.Equal(t, map[string]any{"cores": 1.0, "cpu_avg_pct": 25.0, "cpu_peak_pct": 25.0, "mem_peak_pct": 70.0, "samples": 2.0}, details["load"])
}

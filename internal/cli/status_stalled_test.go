//go:build !windows

package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

// Keep the subprocess's total budget at two seconds, including the dial.
func init() {
	if os.Getenv(runCLIEnv) == "1" && os.Getenv("RR_TEST_SHORT_PS") == "1" {
		psReadTimeout = time.Second
	}
}

// statusProject gives each host its own SSH server. A down host has no listener.
func statusProject(t *testing.T, names ...string) {
	t.Helper()
	t.Setenv("RR_TEST_SHORT_PS", "1")
	global := "version: 1\ndefaults: {probe_timeout: 1s}\nhosts:\n"
	sshConfig := "Host *\n  StrictHostKeyChecking no\n  UserKnownHostsFile /dev/null\n"
	for _, name := range names {
		port := 1
		if name != "down" {
			port = statusServer(t, name)
		}
		alias := name + "-ssh"
		sshConfig += fmt.Sprintf("Host %s\n  HostName 127.0.0.1\n  Port %d\n", alias, port)
		global += fmt.Sprintf("  %s: {ssh: [%s], dir: ~/rr/app}\n", name, alias)
	}
	writePsGlobalConfig(t, global)
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), ".ssh", "config"), []byte(sshConfig), 0o600))
	inProject(t, "version: 1\nhosts: ["+strings.Join(names, ", ")+"]\nmonitor: {timeout: 1s}\n")
}

// statusServer accepts TCP connections but never starts SSH on a silent host.
func statusServer(t *testing.T, name string) int {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	if name == "silent" {
		return ln.Addr().(*net.TCPAddr).Port
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveStatusHost(conn, cfg, name)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// Only the busy hosts have a lock directory. The hung host accepts every
// command and leaves the session open until rr closes the connection.
func serveStatusHost(conn net.Conn, cfg *ssh.ServerConfig, name string) {
	defer conn.Close()
	_, channels, requests, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for session := range channels {
		ch, reqs, err := session.Accept()
		if err != nil {
			return
		}
		for req := range reqs {
			if req.Type != "exec" {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			if name == "hung" {
				continue
			}
			var payload struct{ Command string }
			if ssh.Unmarshal(req.Payload, &payload) != nil {
				return
			}
			if name != "free" && strings.Contains(payload.Command, "print_lock") {
				_, _ = ch.Write([]byte("whole 1 i\n")) // a lock that doesn't say whose it is
			}
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			_ = ch.Close()
			break
		}
	}
}

func TestStatus_HungHost(t *testing.T) {
	statusProject(t, "hung", "free", "down")
	start := time.Now()
	got := runPsProcess(t, "status")
	assert.Less(t, time.Since(start), 4*time.Second, "status waited for two full budgets")
	require.Equal(t, 0, got.code, got.stderr)
	assert.Empty(t, got.stderr)
	want := []string{"hung not_answering", "free free", "down unreachable"}
	assert.Equal(t, want, psHostStates(t, got.stdout))
	hosts := psHostsJSON(t, got.stdout)
	require.Len(t, hosts, 3)
	assert.Equal(t, false, hosts[0]["healthy"])
	assert.Contains(t, hosts[0]["error"], "'hung' didn't answer within 2s")
	assert.Equal(t, true, hosts[1]["healthy"])
	assert.NotContains(t, hosts[1], "error")
	assert.Equal(t, false, hosts[2]["healthy"])
	assert.NotEmpty(t, hosts[2]["error"])
	var env struct{ Data StatusOutput }
	require.NoError(t, json.Unmarshal([]byte(got.stdout), &env))
	require.Len(t, env.Data.Hosts[0].Aliases, 1)
	assert.Equal(t, "connected", env.Data.Hosts[0].Aliases[0].Status)
	assert.Equal(t, &Selected{Host: "free", Alias: "free-ssh"}, env.Data.Selected)

	ps := runPsProcess(t, "ps")
	require.Equal(t, 0, ps.code, ps.stderr)
	assert.Empty(t, ps.stderr)
	assert.Equal(t, want, psHostStates(t, ps.stdout))
}

// The alias probes and the lock question have to agree on how long a host
// gets. Otherwise a slow host can be free with every alias failed, and rr
// status wouldn't select a host that rr run would use.
func TestCheckStatus_AliasProbesUseTheConfiguredTimeout(t *testing.T) {
	writePsGlobalConfig(t, "version: 1\n") // for its SSH key: without one, rr fails before it dials
	hosts := map[string]config.Host{"silent": {SSH: []string{fmt.Sprintf("127.0.0.1:%d", statusServer(t, "silent"))}}}
	resolved := &config.ResolvedConfig{
		Global:  &config.GlobalConfig{Defaults: config.GlobalDefaults{ProbeTimeout: 200 * time.Millisecond}},
		Project: config.DefaultConfig(),
	}
	start := time.Now()
	results := checkStatus([]string{"silent"}, hosts, resolved)
	assert.Less(t, time.Since(start), host.DefaultProbeTimeout/2)
	require.Len(t, results, 1)
	require.Len(t, results[0].Aliases, 1)
	var probe *host.ProbeError
	require.ErrorAs(t, results[0].Aliases[0].Error, &probe)
	assert.Equal(t, host.ProbeFailTimeout, probe.Reason)
}

func TestStatus_BusyHosts(t *testing.T) {
	for _, tt := range []struct{ second, wantStatus, selected string }{
		{"free", "free", "free"},
		{"other", "busy", "busy"},
	} {
		t.Run(tt.wantStatus, func(t *testing.T) {
			statusProject(t, "busy", tt.second)
			want := []string{"busy busy", tt.second + " " + tt.wantStatus}
			got := runPsProcess(t, "status")
			require.Equal(t, 0, got.code, got.stderr)
			assert.Empty(t, got.stderr)
			assert.Equal(t, want, psHostStates(t, got.stdout))
			for _, h := range psHostsJSON(t, got.stdout) {
				assert.Equal(t, true, h["healthy"])
				assert.NotContains(t, h, "error")
			}
			var env struct{ Data StatusOutput }
			require.NoError(t, json.Unmarshal([]byte(got.stdout), &env))
			assert.Equal(t, &Selected{Host: tt.selected, Alias: tt.selected + "-ssh"}, env.Data.Selected)
			ps := runPsProcess(t, "ps")
			require.Equal(t, 0, ps.code, ps.stderr)
			assert.Equal(t, want, psHostStates(t, ps.stdout))
		})
	}
}

func TestStatus_OnlyHungHost(t *testing.T) {
	statusProject(t, "hung")
	got := runPsProcess(t, "status")
	require.Equal(t, 0, got.code, got.stderr)
	assert.Equal(t, []string{"hung not_answering"}, psHostStates(t, got.stdout))
	assert.NotContains(t, got.stdout, `"selected"`)
}

func TestStatus_PrettyHostStates(t *testing.T) {
	statusProject(t, "hung", "other")
	for _, cmd := range []string{"status", "ps"} {
		got := runPsProcess(t, cmd, "--pretty")
		require.Equal(t, 0, got.code, got.stderr)
		assert.Empty(t, got.stderr)
		assert.Regexp(t, "hung.*connected, but not answering", got.stdout)
		assert.Contains(t, got.stdout, "busy")
		assert.NotContains(t, got.stdout, "can't tell who is waiting")
	}
}

func TestNoHostAnswers(t *testing.T) {
	for _, tt := range []struct {
		name, code string
		hosts      []string
	}{
		{"timeout", "SSH_TIMEOUT", []string{"hung", "silent"}},
		{"mixed", "SSH_CONNECTION_FAILED", []string{"hung", "down"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			statusProject(t, tt.hosts...)
			for _, args := range [][]string{{"ps"}, {"monitor", "--once", "--json"}} {
				t.Run(args[0], func(t *testing.T) {
					got := runPsProcess(t, args...)
					hosts := failedHostsJSON(t, got, tt.code)
					require.Len(t, hosts, len(tt.hosts))
					var names []string
					for _, h := range hosts {
						names = append(names, fmt.Sprint(h["name"]))
						assert.NotEmpty(t, h["error"])
						if h["name"] != "hung" {
							assert.NotContains(t, h["error"], "connected, but")
							if args[0] == "ps" {
								assert.Equal(t, "unreachable", h["status"])
							}
						}
						if args[0] == "ps" && h["name"] == "hung" {
							assert.Equal(t, "not_answering", h["status"])
						}
						if args[0] == "monitor" && h["name"] == "hung" {
							assert.Contains(t, h["error"], "connected, but not answering")
						}
					}
					assert.ElementsMatch(t, tt.hosts, names)
				})
			}
		})
	}
}

func TestMonitorOnce_PrettyFailure(t *testing.T) {
	statusProject(t, "hung")
	for _, args := range [][]string{{"monitor", "--once", "--pretty"}, {"monitor", "--once", "--pretty", "--json"}} {
		got := runPsProcess(t, args...)
		assert.Equal(t, 1, got.code)
		assert.Contains(t, got.stderr, "rr doctor")
		assert.NotContains(t, got.stderr, "rr status")
		if len(args) == 3 {
			assert.Contains(t, got.stdout, "offline")
			assert.Contains(t, got.stdout, "connected, but not answering")
			continue
		}
		var bare map[string]any
		require.NoError(t, json.Unmarshal([]byte(got.stdout), &bare))
		assert.Contains(t, bare, "hosts")
		assert.NotContains(t, bare, "success")
	}
}

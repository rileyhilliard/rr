package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
)

// psReport is the part of the rr ps envelope these tests check.
type psReport struct {
	Success bool `json:"success"`
	Data    struct {
		Hosts []psReportHost `json:"hosts"`
	} `json:"data"`
}

type psReportHost struct {
	Name    string        `json:"name"`
	Status  string        `json:"status"`
	Holder  *psReportRun  `json:"holder"`
	Waiting []psReportRun `json:"waiting"`
	Error   string        `json:"error"`
}

type psReportRun struct {
	Command     string `json:"command"`
	Dir         string `json:"dir"`
	PID         int    `json:"pid"`
	SameMachine bool   `json:"same_machine"`
}

// TestPs_OverSSH asks a real host, held by one run with another waiting, next
// to a host that is down.
func TestPs_OverSSH(t *testing.T) {
	// Build before setupParallelSSHHome points HOME at a temp dir, or go
	// build fills that dir with a read-only module cache.
	RequireSSH(t)
	bin := buildRRBinary(t)
	conn := GetSSHConnection(t)
	home := setupParallelSSHHome(t)

	lockBase := conn.Host.Dir + "-locks"
	t.Cleanup(func() { CleanupRemoteDir(t, conn, lockBase) })
	lockCfg := config.LockConfig{Enabled: true, Timeout: time.Second, Stale: 10 * time.Minute, Dir: lockBase}

	projectDir := t.TempDir()
	writeConfigs := func(probeTimeout string) {
		global := fmt.Sprintf(`version: 1
defaults:
  probe_timeout: %s
hosts:
  down: {ssh: ["127.0.0.1:1"], dir: /srv/rr/app}
  up: {ssh: [%s], dir: /srv/rr/app}
`, probeTimeout, parallelTestAlias)
		require.NoError(t, os.MkdirAll(filepath.Join(home, ".rr"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(home, ".rr", "config.yaml"), []byte(global), 0o644))
	}
	project := fmt.Sprintf("version: 1\nhosts: [up, down]\nlock:\n  dir: %s\n", lockBase)
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), []byte(project), 0o644))

	// The host key check is skipped rather than seeded with ssh-keyscan: its
	// bare connections add up, and sshd then refuses this machine for a while.
	const skipHostKeyCheck = "--no-strict-host-key-checking"
	ps := func(t *testing.T) ([]psReportHost, int) {
		t.Helper()
		stdout, stderr, code := runRRBinary(t, bin, projectDir, home, "ps", skipHostKeyCheck)
		var report psReport
		require.NoError(t, json.Unmarshal([]byte(stdout), &report), "stdout:\n%s\nstderr:\n%s", stdout, stderr)
		require.True(t, report.Success)
		require.Len(t, report.Data.Hosts, 2)
		assert.Contains(t, report.Data.Hosts[1].Error, "connection refused")
		report.Data.Hosts[1].Error = ""
		return report.Data.Hosts, code
	}
	down := psReportHost{Name: "down", Status: "unreachable", Waiting: []psReportRun{}}

	writeConfigs("10s")
	hosts, code := ps(t)
	assert.Equal(t, 0, code)
	assert.Equal(t, []psReportHost{{Name: "up", Status: "free", Waiting: []psReportRun{}}, down}, hosts)

	inDir := func(dir string) *host.Connection {
		other := &host.Connection{Name: conn.Name, Alias: conn.Alias, Client: conn.Client, Host: conn.Host}
		other.Host.Dir = dir
		return other
	}
	held, err := lock.TryAcquire(inDir("/srv/rr/app"), lockCfg, "rr test")
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Release() })
	ticket := lock.JoinQueue(t.Context(), inDir("/srv/rr/web"), lockCfg, "rr lint", nil)
	t.Cleanup(func() { ticket.Leave(context.Background()) })

	hosts, code = ps(t)
	assert.Equal(t, 0, code)
	assert.Equal(t, []psReportHost{{
		Name:    "up",
		Status:  "busy",
		Holder:  &psReportRun{Command: "rr test", Dir: "/srv/rr/app", PID: os.Getpid(), SameMachine: true},
		Waiting: []psReportRun{{Command: "rr lint", Dir: "/srv/rr/web", PID: os.Getpid(), SameMachine: true}},
	}, down}, hosts)
	assert.True(t, RemoteFileExists(t, conn, lockBase+"/rr.lock/info.json"), "the holder keeps its lock")
	assert.Len(t, ListRemoteDir(t, conn, lockBase+"/rr.queue"), 1, "the waiting run keeps its place")

	// No handshake finishes in a nanosecond, so the host is only unreachable
	// if the configured timeout is the one used.
	writeConfigs("1ns")
	stdout, _, code := runRRBinary(t, bin, projectDir, home, "ps", "--host", "up", skipHostKeyCheck)
	assert.Equal(t, 1, code)
	assert.Contains(t, stdout, `"status": "unreachable"`)
}

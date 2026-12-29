package monitor

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock"
)

func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("local metrics run under sh")
	}
}

// A local command that outlives its deadline is stopped with everything it
// started, and the error is the deadline, not "signal: killed".
func TestRunLocal_TimeoutStopsTheCommandTree(t *testing.T) {
	skipOnWindows(t)
	t.Parallel()
	c := NewCollector(map[string]config.Host{"dev": {Local: true}})
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, _, err := c.runLocal(ctx, func(Platform, string) string { return "sleep 3; echo late" })
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 1500*time.Millisecond, "doesn't wait for the grandchild")
}

// writeLockInfo writes a held lock's info.json under lockBase.
func writeLockInfo(t *testing.T, lockBase, command string) {
	t.Helper()
	lockDir := filepath.Join(lockBase, "rr.lock")
	require.NoError(t, os.MkdirAll(lockDir, 0o755))
	info, err := lock.NewLockInfo(command)
	require.NoError(t, err)
	data, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(lockDir, "info.json"), data, 0o644))
}

// The lock section, run by a real shell, reports a lock by its heartbeat.
func TestLockSection_ReadsTheHeartbeat(t *testing.T) {
	skipOnWindows(t)
	t.Parallel()
	tests := []struct {
		name         string
		heartbeatAge time.Duration
		wantLocked   bool
	}{
		{name: "long run, still beating", wantLocked: true},
		{name: "holder gone", heartbeatAge: 30 * time.Minute},
	}
	t.Run("no lock", func(t *testing.T) {
		c := NewCollector(map[string]config.Host{"dev": {Local: true}})
		c.SetLockConfig(config.LockConfig{Dir: t.TempDir()})
		_, out, err := c.runLocal(t.Context(), func(_ Platform, lockDir string) string { return buildLockSection(lockDir) })
		require.NoError(t, err, "a missing lock can't fail the batched command")
		assert.Empty(t, out)
	})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewCollector(map[string]config.Host{"dev": {Local: true}})
			c.SetLockConfig(config.LockConfig{Dir: filepath.Join(t.TempDir(), "it's a dir"), Stale: 5 * time.Minute})
			require.NoError(t, os.MkdirAll(c.lockDir(), 0o755))
			infoFile := filepath.Join(c.lockDir(), "info.json")
			payload := lockInfoJSON(t, time.Now().Add(-time.Hour), "rr test")
			require.NoError(t, os.WriteFile(infoFile, []byte(payload), 0o644))
			touched := time.Now().Add(-tt.heartbeatAge)
			require.NoError(t, os.Chtimes(infoFile, touched, touched))

			_, out, err := c.runLocal(t.Context(), func(_ Platform, lockDir string) string { return buildLockSection(lockDir) })
			require.NoError(t, err)
			assert.True(t, strings.HasPrefix(out, idleLine+"\n"+heartbeatPrefix), "no heartbeat line in %q", out)
			assert.Equal(t, tt.wantLocked, c.parseLockSection(out) != nil)
		})
	}
}

// cannedCommand writes payload to a file and returns a builder whose command
// prints it, then the real lock section for the lock dir it's given. It
// records the platform and lock dir it was called with.
func cannedCommand(t *testing.T, payload string, gotPlatform *Platform, gotLockDir *string) func(Platform, string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "payload")
	require.NoError(t, os.WriteFile(file, []byte(payload), 0o644))
	return func(p Platform, lockDir string) string {
		*gotPlatform, *gotLockDir = p, lockDir
		return "cat '" + file + "'; " + buildLockSection(lockDir)
	}
}

// A streaming round on a local host runs this machine's metrics command
// locally, through the collector's lock dir, and reports it as local.
func TestCollector_LocalHost(t *testing.T) {
	skipOnWindows(t)
	t.Parallel()
	lockBase := t.TempDir()
	writeLockInfo(t, lockBase, "rr test")

	c := NewCollector(map[string]config.Host{"dev": {Local: true}})
	c.SetLockConfig(config.LockConfig{Dir: lockBase, Stale: time.Minute})
	defer c.Close()

	// The regular Linux sections of the snapshot fixture, with the lock
	// section left to the real command.
	sep := "\n" + OutputSeparator + "\n"
	sections := strings.Split(buildLinuxSnapshotFixture(), sep)
	regular := sections[SnapshotPrimeSections(PlatformLinux) : len(sections)-1]
	var platform Platform
	var lockDir string
	c.localPlatform = PlatformLinux
	c.buildMetrics = cannedCommand(t, strings.Join(regular, sep)+sep, &platform, &lockDir)

	var results []HostResult
	for r := range c.CollectStreaming(context.Background()) {
		results = append(results, r)
	}

	require.Len(t, results, 1)
	r := results[0]
	require.NoError(t, r.Error)
	assert.Equal(t, PlatformLinux, platform)
	assert.Equal(t, filepath.Join(lockBase, "rr.lock"), lockDir)
	require.NotNil(t, r.Metrics)
	assert.Equal(t, int64(16000000*1024), r.Metrics.RAM.TotalBytes)
	assert.Equal(t, "local", r.ConnectedVia)
	require.NotNil(t, r.LockInfo)
	assert.True(t, r.LockInfo.IsLocked)
	assert.Equal(t, "rr test", r.LockInfo.Command)
}

func TestCollector_SnapshotLocalHost(t *testing.T) {
	skipOnWindows(t)
	t.Parallel()
	c := NewCollector(map[string]config.Host{"dev": {Local: true}})
	c.SetLockConfig(config.LockConfig{Dir: t.TempDir(), Stale: time.Minute})
	defer c.Close()

	sep := "\n" + OutputSeparator + "\n"
	sections := strings.Split(buildLinuxSnapshotFixture(), sep)
	var platform Platform
	var lockDir string
	c.localPlatform = PlatformLinux
	c.buildSnapshot = cannedCommand(t, strings.Join(sections[:len(sections)-1], sep)+sep, &platform, &lockDir)

	results := c.CollectSnapshot(context.Background())

	require.Len(t, results, 1)
	require.NoError(t, results[0].Error)
	assert.Equal(t, PlatformLinux, results[0].Platform)
	require.NotNil(t, results[0].Metrics)
	assert.InDelta(t, 50.0, results[0].Metrics.CPU.Percent, 0.01, "both samples parsed")
	assert.Equal(t, "local", results[0].ConnectedVia)
	assert.Nil(t, results[0].LockInfo, "no lock held")
}

// A snapshot takes its two samples a second apart, so a host gets that second
// on top of the collection timeout.
func TestCollector_SnapshotAllowsForTheSamplingGap(t *testing.T) {
	skipOnWindows(t)
	t.Parallel()
	c := NewCollector(map[string]config.Host{"dev": {Local: true}})
	c.SetTimeout(100 * time.Millisecond)
	defer c.Close()
	c.buildSnapshot = func(Platform, string) string { return "sleep 0.2" }

	results := c.CollectSnapshot(t.Context())
	require.Len(t, results, 1)
	assert.NoError(t, results[0].Error)
}

// The real metrics commands on this machine. They take seconds, so this
// only runs with RR_TEST_REAL_METRICS=1.
func TestCollector_SnapshotLocalHostRealCommands(t *testing.T) {
	skipOnWindows(t)
	if os.Getenv("RR_TEST_REAL_METRICS") == "" {
		t.Skip("set RR_TEST_REAL_METRICS=1 to run the real metrics commands")
	}
	c := NewCollector(map[string]config.Host{"dev": {Local: true}})
	c.SetLockConfig(config.LockConfig{Dir: t.TempDir(), Stale: time.Minute})
	c.SetTimeout(10 * time.Second)
	defer c.Close()

	results := c.CollectSnapshot(context.Background())
	require.Len(t, results, 1)
	require.NoError(t, results[0].Error)
	require.NotNil(t, results[0].Metrics)
	assert.Positive(t, results[0].Metrics.RAM.TotalBytes)
}

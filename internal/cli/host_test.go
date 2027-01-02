package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostAddOptions_Defaults(t *testing.T) {
	opts := HostAddOptions{}

	assert.Empty(t, opts.Host)
	assert.Empty(t, opts.Name)
	assert.Empty(t, opts.Dir)
	assert.False(t, opts.SkipProbe)
}

func TestHostAddOptions_WithValues(t *testing.T) {
	opts := HostAddOptions{
		Host:      "user@example.com",
		Name:      "myhost",
		Dir:       "/remote/dir",
		SkipProbe: true,
	}

	assert.Equal(t, "user@example.com", opts.Host)
	assert.Equal(t, "myhost", opts.Name)
	assert.Equal(t, "/remote/dir", opts.Dir)
	assert.True(t, opts.SkipProbe)
}

func TestLoadGlobalConfig_NoConfig(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	cfg, path, err := loadGlobalConfig()
	// Should succeed with empty hosts (global config is created if not exists)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.NotEmpty(t, path)
	assert.Empty(t, cfg.Hosts)
}

func TestLoadGlobalConfig_ValidConfig(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create .rr directory and config
	rrDir := filepath.Join(tmpDir, ".rr")
	err := os.MkdirAll(rrDir, 0755)
	require.NoError(t, err)

	// Write valid global config
	configContent := `
hosts:
  dev:
    ssh:
      - dev.example.com
    dir: /home/user/project
`
	err = os.WriteFile(filepath.Join(rrDir, "config.yaml"), []byte(configContent), 0644)
	require.NoError(t, err)

	cfg, path, err := loadGlobalConfig()
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.NotEmpty(t, path)
	assert.Contains(t, cfg.Hosts, "dev")
}

func TestLoadGlobalConfig_InvalidYAML(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create .rr directory and config
	rrDir := filepath.Join(tmpDir, ".rr")
	err := os.MkdirAll(rrDir, 0755)
	require.NoError(t, err)

	// Write invalid YAML
	err = os.WriteFile(filepath.Join(rrDir, "config.yaml"), []byte("invalid: yaml: content:"), 0644)
	require.NoError(t, err)

	cfg, path, err := loadGlobalConfig()
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.Empty(t, path)
}

func TestSaveGlobalConfig_ValidConfig(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create initial global config
	cfg := &config.GlobalConfig{
		Hosts: map[string]config.Host{
			"test": testHost(),
		},
	}

	err := saveGlobalConfig(cfg)
	require.NoError(t, err)

	// Verify file exists
	configPath := filepath.Join(tmpDir, ".rr", "config.yaml")
	_, err = os.Stat(configPath)
	require.NoError(t, err)

	// Read and verify content
	content, err := os.ReadFile(configPath)
	require.NoError(t, err)
	assert.Contains(t, string(content), "test.example.com")
}

func TestHostList_NoConfig(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// hostList now uses global config which auto-creates
	err := hostList()
	// Should not error, just print "No hosts configured"
	require.NoError(t, err)
}

func TestHostList_EmptyHosts(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create .rr directory and empty config
	rrDir := filepath.Join(tmpDir, ".rr")
	err := os.MkdirAll(rrDir, 0755)
	require.NoError(t, err)

	configContent := `
hosts: {}
`
	err = os.WriteFile(filepath.Join(rrDir, "config.yaml"), []byte(configContent), 0644)
	require.NoError(t, err)

	// Should not error, just print "No hosts configured"
	err = hostList()
	require.NoError(t, err)
}

func TestHostList_WithHosts(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create .rr directory and config
	rrDir := filepath.Join(tmpDir, ".rr")
	err := os.MkdirAll(rrDir, 0755)
	require.NoError(t, err)

	configContent := `
hosts:
  dev:
    ssh:
      - dev.example.com
    dir: /home/user/project
  prod:
    ssh:
      - prod.example.com
    dir: /home/user/project
`
	err = os.WriteFile(filepath.Join(rrDir, "config.yaml"), []byte(configContent), 0644)
	require.NoError(t, err)

	err = hostList()
	require.NoError(t, err)
}

func TestHostRemove_EmptyHosts(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create .rr directory with empty hosts
	rrDir := filepath.Join(tmpDir, ".rr")
	err := os.MkdirAll(rrDir, 0755)
	require.NoError(t, err)

	configContent := `hosts: {}`
	err = os.WriteFile(filepath.Join(rrDir, "config.yaml"), []byte(configContent), 0644)
	require.NoError(t, err)

	err = hostRemove("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "No hosts")
}

func TestHostRemove_HostNotFound(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create .rr directory and config
	rrDir := filepath.Join(tmpDir, ".rr")
	err := os.MkdirAll(rrDir, 0755)
	require.NoError(t, err)

	configContent := `
hosts:
  dev:
    ssh:
      - dev.example.com
    dir: /home/user/project
`
	err = os.WriteFile(filepath.Join(rrDir, "config.yaml"), []byte(configContent), 0644)
	require.NoError(t, err)

	// Try to remove a host that doesn't exist
	err = hostRemove("nonexistent")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestHostList_MultipleSSHAliases(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create .rr directory and config
	rrDir := filepath.Join(tmpDir, ".rr")
	err := os.MkdirAll(rrDir, 0755)
	require.NoError(t, err)

	configContent := `
hosts:
  dev:
    ssh:
      - dev.example.com
      - dev-lan.local
      - dev-vpn.example.com
    dir: /home/user/project
`
	err = os.WriteFile(filepath.Join(rrDir, "config.yaml"), []byte(configContent), 0644)
	require.NoError(t, err)

	err = hostList()
	require.NoError(t, err)
}

func TestHostList_NoDir(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create .rr directory and config
	rrDir := filepath.Join(tmpDir, ".rr")
	err := os.MkdirAll(rrDir, 0755)
	require.NoError(t, err)

	configContent := `
hosts:
  dev:
    ssh:
      - dev.example.com
`
	err = os.WriteFile(filepath.Join(rrDir, "config.yaml"), []byte(configContent), 0644)
	require.NoError(t, err)

	err = hostList()
	require.NoError(t, err)
}

func TestHostList_SortedOutput(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create .rr directory and config
	rrDir := filepath.Join(tmpDir, ".rr")
	err := os.MkdirAll(rrDir, 0755)
	require.NoError(t, err)

	configContent := `
hosts:
  zebra:
    ssh:
      - zebra.example.com
  alpha:
    ssh:
      - alpha.example.com
  middle:
    ssh:
      - middle.example.com
`
	err = os.WriteFile(filepath.Join(rrDir, "config.yaml"), []byte(configContent), 0644)
	require.NoError(t, err)

	err = hostList()
	require.NoError(t, err)
}

func TestSaveGlobalConfig_OverwritesExisting(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create .rr directory and initial config
	rrDir := filepath.Join(tmpDir, ".rr")
	err := os.MkdirAll(rrDir, 0755)
	require.NoError(t, err)

	initialContent := "hosts: {}\n"
	err = os.WriteFile(filepath.Join(rrDir, "config.yaml"), []byte(initialContent), 0644)
	require.NoError(t, err)

	// Create new config
	cfg := &config.GlobalConfig{
		Hosts: map[string]config.Host{
			"new": {SSH: []string{"new.example.com"}, Dir: "/new/dir"},
		},
	}

	err = saveGlobalConfig(cfg)
	require.NoError(t, err)

	// Verify overwritten content
	content, err := os.ReadFile(filepath.Join(rrDir, "config.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(content), "new.example.com")
	assert.Contains(t, string(content), "new")
}

func TestHostAddOptions_AllFieldsCombined(t *testing.T) {
	opts := HostAddOptions{
		Host:      "admin@server.example.com",
		Name:      "prod-server",
		Dir:       "/var/www/app",
		SkipProbe: true,
	}

	assert.Equal(t, "admin@server.example.com", opts.Host)
	assert.Equal(t, "prod-server", opts.Name)
	assert.Equal(t, "/var/www/app", opts.Dir)
	assert.True(t, opts.SkipProbe)
}

func TestLoadGlobalConfig_MultipleHosts(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Create .rr directory and config
	rrDir := filepath.Join(tmpDir, ".rr")
	err := os.MkdirAll(rrDir, 0755)
	require.NoError(t, err)

	configContent := `
hosts:
  dev:
    ssh:
      - dev.example.com
    dir: /home/user/dev
  staging:
    ssh:
      - staging.example.com
    dir: /home/user/staging
  prod:
    ssh:
      - prod.example.com
    dir: /home/user/prod
`
	err = os.WriteFile(filepath.Join(rrDir, "config.yaml"), []byte(configContent), 0644)
	require.NoError(t, err)

	cfg, path, err := loadGlobalConfig()
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.NotEmpty(t, path)
	assert.Len(t, cfg.Hosts, 3)
	assert.Contains(t, cfg.Hosts, "dev")
	assert.Contains(t, cfg.Hosts, "staging")
	assert.Contains(t, cfg.Hosts, "prod")
}

func TestSaveGlobalConfig_PreservesAllHosts(t *testing.T) {
	// Save and restore home directory
	origHome := os.Getenv("HOME")
	tmpDir := t.TempDir()
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	cfg := &config.GlobalConfig{
		Hosts: map[string]config.Host{
			"host1": {SSH: []string{"h1.example.com"}, Dir: "/dir1"},
			"host2": {SSH: []string{"h2.example.com"}, Dir: "/dir2"},
			"host3": {SSH: []string{"h3.example.com"}, Dir: "/dir3"},
		},
	}

	err := saveGlobalConfig(cfg)
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(tmpDir, ".rr", "config.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(content), "h1.example.com")
	assert.Contains(t, string(content), "h2.example.com")
	assert.Contains(t, string(content), "h3.example.com")
}

// Helper functions for tests

func testHost() config.Host {
	return config.Host{
		SSH: []string{"test.example.com"},
		Dir: "/home/user/project",
	}
}

// Note: Shell quoting functions (ShellQuote, ShellQuotePreserveTilde) were moved
// to internal/util/shell.go. Tests are now in internal/util/shell_test.go.

func TestCleanupRemoteArtifacts_NoSSHAliases(t *testing.T) {
	// Should return early without error if no SSH aliases configured
	hostConfig := config.Host{
		SSH: []string{},
		Dir: "/some/dir",
	}

	// This should not panic or error - it just returns early
	require.NoError(t, cleanupRemoteArtifacts("test", hostConfig))
}

func TestCleanupRemoteArtifacts_NoDir(t *testing.T) {
	// Should return early without error if no Dir configured
	hostConfig := config.Host{
		SSH: []string{"example.com"},
		Dir: "",
	}

	// This should not panic or error - it just returns early
	require.NoError(t, cleanupRemoteArtifacts("test", hostConfig))
}

// noDeleteClient runs commands in a real shell on this machine, except rm,
// which it only records. Tests using it set HOME to a temp dir.
type noDeleteClient struct {
	sshutil.SSHClient
	deletes  []string
	onDelete func()
}

func (c *noDeleteClient) ExecStreamContext(ctx context.Context, cmd string, stdout, stderr io.Writer) (int, error) {
	if strings.HasPrefix(cmd, "rm ") {
		c.deletes = append(c.deletes, cmd)
		if c.onDelete != nil {
			c.onDelete()
		}
		return 0, ctx.Err()
	}
	return c.SSHClient.ExecStreamContext(ctx, cmd, stdout, stderr)
}

func removeFrom(t *testing.T, client sshutil.SSHClient, dir string, lockCfg config.LockConfig) {
	t.Helper()
	conn := &host.Connection{Name: "box", Client: client}
	require.NoError(t, removeSyncedFiles(context.Background(), conn, dir, lockCfg))
}

// cleanupLockConfig keeps a test off this machine's real lock, which a run of
// these tests through rr holds.
func cleanupLockConfig(t *testing.T) config.LockConfig {
	t.Helper()
	return config.LockConfig{Enabled: true, Timeout: time.Second, Stale: time.Minute, Dir: filepath.Join(t.TempDir(), "locks")}
}

// Another run may be using the files.
func TestRemoveSyncedFiles_LeavesABusyHostAlone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, "rr", "app"), 0o755))
	lockCfg := cleanupLockConfig(t)
	holdMachineLock(t, lockCfg)
	client := &noDeleteClient{SSHClient: host.NewLocalClient()}

	out := captureStdout(t, func() {
		removeFrom(t, client, "~/rr/app", lockCfg)
	})

	assert.Empty(t, client.deletes)
	assert.Contains(t, out, "nothing was deleted on 'box'")
	assert.Contains(t, out, "rr test (other run)")
	assert.Contains(t, out, "Synced files remain at: ~/rr/app")
}

// So may one that shares the host.
func TestRemoveSyncedFiles_NeedsAllOfASharedHost(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, "rr", "app"), 0o755))
	lockCfg := cleanupLockConfig(t)
	slots := 2
	client := &noDeleteClient{SSHClient: host.NewLocalClient()}
	conn := &host.Connection{Name: "box", Client: client, Host: config.Host{Dir: "~/rr/app", Slots: &slots}}
	elsewhere := &host.Connection{Name: "box", Client: client, Host: config.Host{Dir: "~/rr/other", Slots: &slots}}
	held, err := lock.TryAcquire(elsewhere, lockCfg, "rr test")
	require.NoError(t, err)

	out := captureStdout(t, func() {
		require.NoError(t, removeSyncedFiles(context.Background(), conn, "~/rr/app", lockCfg))
	})
	assert.Empty(t, client.deletes)
	assert.Contains(t, out, "nothing was deleted on 'box'")

	require.NoError(t, held.Release())
	captureStdout(t, func() {
		require.NoError(t, removeSyncedFiles(context.Background(), conn, "~/rr/app", lockCfg))
	})
	assert.Len(t, client.deletes, 1)
}

// With lock.enabled: false, a lock that's there doesn't count.
func TestRemoveSyncedFiles_DeletesWithLockingOff(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, "rr", "app"), 0o755))
	client := &noDeleteClient{SSHClient: host.NewLocalClient()}
	lockCfg := cleanupLockConfig(t)
	holdMachineLock(t, lockCfg) // from before locking was turned off
	lockCfg.Enabled = false

	captureStdout(t, func() { removeFrom(t, client, "~/rr/app", lockCfg) })

	assert.Equal(t, []string{"rm -rf ~/'rr/app'"}, client.deletes)
}

// Ctrl+C during the delete must give the host back.
func TestRemoveSyncedFiles_Interrupted(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, "rr", "app"), 0o755))
	lockCfg := cleanupLockConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &noDeleteClient{SSHClient: host.NewLocalClient(), onDelete: cancel}
	conn := &host.Connection{Name: "box", Client: client}

	var err error
	captureStdout(t, func() { err = removeSyncedFiles(ctx, conn, "~/rr/app", lockCfg) })

	require.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
	assert.Len(t, client.deletes, 1)
	assert.NoDirExists(t, filepath.Join(lockCfg.Dir, "rr.lock"))
}

// cancelOnReleaseClient cancels once the files are gone and the lock is next.
type cancelOnReleaseClient struct {
	*noDeleteClient
	cancel context.CancelFunc
}

func (c *cancelOnReleaseClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	if len(c.deletes) > 0 {
		c.cancel()
	}
	return c.noDeleteClient.Exec(cmd)
}

func TestRemoveSyncedFiles_InterruptedDuringTheRelease(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, "rr", "app"), 0o755))
	lockCfg := cleanupLockConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &cancelOnReleaseClient{noDeleteClient: &noDeleteClient{SSHClient: host.NewLocalClient()}, cancel: cancel}

	var err error
	captureStdout(t, func() {
		err = removeSyncedFiles(ctx, &host.Connection{Name: "box", Client: client}, "~/rr/app", lockCfg)
	})

	require.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
	assert.NoDirExists(t, filepath.Join(lockCfg.Dir, "rr.lock"))
}

// A host that fails while rr is being stopped isn't one rr gave up on: it stays
// in the config.
func TestRemoveSyncedFiles_InterruptedDuringTheCheck(t *testing.T) {
	broken := sshtesting.NewMockClient("box")
	require.NoError(t, broken.Close())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := removeSyncedFiles(ctx, &host.Connection{Name: "box", Client: broken}, "~/rr/app", cleanupLockConfig(t))

	require.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
}

// A project config that doesn't load can't say where the host's lock is.
func TestCleanupRemoteArtifacts_BrokenProjectConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".rr.yaml"), []byte("version: 1\nlock: [\n"), 0o600))

	out := captureStdout(t, func() {
		require.NoError(t, cleanupRemoteArtifacts("box", config.Host{SSH: []string{"host.invalid"}, Dir: "~/rr/app"}))
	})

	assert.Contains(t, out, "nothing was deleted on 'box'")
	assert.Contains(t, out, "Synced files remain at: ~/rr/app")
	assert.NotContains(t, out, "unreachable", "stops before it connects")
}

func TestRemoveSyncedFiles(t *testing.T) {
	const skipped = "nothing was deleted on 'box'"
	tests := []struct {
		name        string
		dir         string // HOME is replaced with the temp home
		wantDeletes []string
		wantOutput  string // empty when no warning may be printed
	}{
		{name: "project dir", dir: "~/rr/app", wantDeletes: []string{"rm -rf ~/'rr/app'"}},
		{name: "dir that doesn't exist", dir: "~/rr/gone", wantDeletes: []string{"rm -rf ~/'rr/gone'"}},
		{name: "home", dir: "~", wantOutput: skipped},
		{name: "absolute home", dir: "HOME", wantOutput: skipped},
		{name: "parent of home", dir: "HOME/..", wantOutput: skipped},
		{name: "filesystem root", dir: "/", wantOutput: skipped},
		{name: "home and newline", dir: "~\n", wantOutput: skipped},
		{name: "named home", dir: "~me@corp.com", wantOutput: skipped},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			require.NoError(t, os.MkdirAll(filepath.Join(home, "rr", "app"), 0755))
			client := &noDeleteClient{SSHClient: host.NewLocalClient()}

			out := captureStdout(t, func() {
				removeFrom(t, client, strings.ReplaceAll(tt.dir, "HOME", home), cleanupLockConfig(t))
			})

			assert.Equal(t, tt.wantDeletes, client.deletes)
			assert.NoDirExists(t, filepath.Join(home, "rr", "gone"), "checking must not create the dir")
			assert.NotContains(t, out, "remove manually", "a refused dir must not come with an rm to paste")
			if tt.wantOutput == "" {
				assert.NotContains(t, out, skipped)
				return
			}
			assert.Contains(t, out, tt.wantOutput)
		})
	}
}

// When the host can't say whether the dir is safe, rr must not delete it.
func TestRemoveSyncedFiles_KeepsFilesWhenCheckFails(t *testing.T) {
	broken := sshtesting.NewMockClient("box")
	require.NoError(t, broken.Close())
	client := &noDeleteClient{SSHClient: broken}

	out := captureStdout(t, func() {
		removeFrom(t, client, "~/rr/app", cleanupLockConfig(t))
	})

	assert.Empty(t, client.deletes)
	assert.Contains(t, out, "nothing was deleted on 'box'")
	assert.Contains(t, out, "connection closed")
}

package integration

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/parallel"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
)

// TestParallelRunLetsAWaitingRunIn checks on a real host that a run waiting
// from another directory gets the host between two subtasks, and that the
// parallel run syncs and sets up again only when its directory was synced to
// in the meantime.
func TestParallelRunLetsAWaitingRunIn(t *testing.T) {
	conn := GetSSHConnection(t)
	RequireRemoteRsync(t, conn)
	setupParallelSSHHome(t)
	t.Cleanup(lock.SetRetryIntervalForTesting(50 * time.Millisecond))

	for _, tt := range []struct {
		name  string
		use   func(t *testing.T, projectDir string) // what the other run does with the host
		syncs int
	}{
		{"which leaves the project alone", func(*testing.T, string) {}, 1},
		{"while somebody syncs the project", func(t *testing.T, projectDir string) {
			remoteExec(t, conn, fmt.Sprintf("echo '{}' > %s/.rr-source; echo changed > %s/a.txt", projectDir, projectDir))
		}, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			projectDir := fmt.Sprintf("/tmp/rr-yield-%d", time.Now().UnixNano())
			lockDir := projectDir + "-locks"
			journal := projectDir + "-journal"
			t.Cleanup(func() { remoteExec(t, conn, "rm -rf "+projectDir+"*") })

			proj := projectConfig(config.DefaultConfig().Sync)
			proj.Lock.Enabled, proj.Lock.Dir = true, lockDir
			resolved := &config.ResolvedConfig{Project: proj, ProjectRoot: TempSyncDirWithFiles(t, map[string]string{"a.txt": "synced"})}

			other := &host.Connection{Name: "test-host", Alias: conn.Alias, Client: conn.Client, Host: config.Host{Dir: projectDir + "-other"}}
			otherIsDone := make(chan struct{})
			startOther := func() {
				defer close(otherIsDone)
				held, err := lock.Acquire(other, proj.Lock, "short run", lock.WithContext(t.Context()))
				if !assert.NoError(t, err) {
					return
				}
				remoteExec(t, conn, "echo short >> "+journal)
				tt.use(t, projectDir)
				assert.NoError(t, held.Release())
			}

			syncs := 0
			yields := 0
			started := false
			untilQueued := fmt.Sprintf("until ls %s/rr.queue 2>/dev/null | grep -q .; do sleep 0.05; done; ", lockDir)
			result := runOrchestrator(t, []parallel.TaskInfo{
				{Name: "one", Index: 0, Command: untilQueued + "echo one >> " + journal},
				{Name: "two", Index: 1, Command: "echo two-$(cat a.txt) >> " + journal},
			}, config.Host{SSH: []string{parallelTestAlias}, Dir: projectDir}, resolved, parallel.Config{
				OutputMode:  parallel.OutputQuiet,
				Setup:       "echo setup >> " + journal,
				SyncOptions: func(string) *rrsync.SyncOptions { syncs++; return nil },
				OnYield:     func(string, *lock.LockInfo) { yields++ },
				CheckTask: func(context.Context, *host.Connection, parallel.TaskInfo) error {
					if !started { // the host is locked by now, so the other run has to wait
						started = true
						go startOther()
					}
					return nil
				},
			})
			<-otherIsDone

			require.Equal(t, 2, result.Passed)
			assert.Equal(t, 1, yields)
			assert.Equal(t, tt.syncs, syncs)
			want := []string{"setup", "one", "short", "two-synced"}
			if tt.syncs == 2 {
				want = []string{"setup", "one", "short", "setup", "two-synced"}
			}
			assert.Equal(t, want, strings.Fields(remoteExec(t, conn, "cat "+journal)))
			assert.False(t, lock.IsLocked(other, proj.Lock), "unlocked after the run")
		})
	}
}

// remoteExec runs a command on the test host and returns its output.
func remoteExec(t *testing.T, conn *host.Connection, command string) string {
	t.Helper()
	stdout, stderr, exitCode, err := conn.Client.Exec(command)
	assert.NoError(t, err)
	assert.Zero(t, exitCode, "%s: %s", command, stderr)
	return string(stdout)
}

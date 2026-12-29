package deps

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// A dependency cut off by a dropped connection comes back with its stage
// recorded and its exit code kept, so the caller can still report the run.
func TestExecutor_ConnectionLostKeepsResult(t *testing.T) {
	tasks := map[string]config.TaskConfig{
		"a": {Run: "echo a"},
		"b": {Run: "echo b", Depends: []config.DependencyItem{{Task: "a"}}},
	}
	plan, err := NewResolver(tasks).Resolve("b", ResolveOptions{})
	require.NoError(t, err)

	client := sshtesting.NewMockClient("test-host")
	client.SetCommandResponse("echo a", sshtesting.CommandResponse{
		Error: rrerrors.WrapWithCode(&ssh.ExitMissingError{}, rrerrors.ErrSSH, "Lost the connection", ""),
	})
	resolved := &config.ResolvedConfig{
		Global:  &config.GlobalConfig{},
		Project: &config.Config{Tasks: tasks},
	}
	var out bytes.Buffer
	executor := NewExecutor(resolved, &host.Connection{Name: "test-host", Client: client},
		ExecutorOptions{Stdout: &out, Stderr: &out})

	result, err := executor.Execute(context.Background(), plan)

	require.Error(t, err)
	assert.True(t, sshutil.IsConnectionLost(err))
	require.NotNil(t, result)
	assert.Equal(t, 0, result.FailedStage)
	require.Len(t, result.StageResults, 1)
	assert.Equal(t, -1, result.ExitCode())
}

// FailedStage stays the first failed stage when a later one loses the
// connection.
func TestExecutor_ConnectionLostAfterEarlierFailure(t *testing.T) {
	tasks := map[string]config.TaskConfig{
		"a": {Run: "exit 3"},
		"b": {Run: "echo b", Depends: []config.DependencyItem{{Task: "a"}}},
		"c": {Run: "echo c", Depends: []config.DependencyItem{{Task: "b"}}},
	}
	plan, err := NewResolver(tasks).Resolve("c", ResolveOptions{})
	require.NoError(t, err)

	client := sshtesting.NewMockClient("test-host")
	client.SetCommandResponse("exit 3", sshtesting.CommandResponse{ExitCode: 3})
	client.SetCommandResponse("echo b", sshtesting.CommandResponse{
		Error: rrerrors.WrapWithCode(&ssh.ExitMissingError{}, rrerrors.ErrSSH, "Lost the connection", ""),
	})
	resolved := &config.ResolvedConfig{
		Global:  &config.GlobalConfig{},
		Project: &config.Config{Tasks: tasks},
	}
	var out bytes.Buffer
	executor := NewExecutor(resolved, &host.Connection{Name: "test-host", Client: client},
		ExecutorOptions{Stdout: &out, Stderr: &out})

	result, err := executor.Execute(context.Background(), plan)

	require.Error(t, err)
	assert.Equal(t, 0, result.FailedStage)
	require.Len(t, result.StageResults, 2)
	assert.Equal(t, 3, result.ExitCode())
}

// busyClient runs every command for a second and notes how many ran at once.
type busyClient struct {
	*sshtesting.MockClient
	mu            sync.Mutex
	running, most int
}

func (c *busyClient) ExecStreamContext(context.Context, string, io.Writer, io.Writer) (int, error) {
	c.count(1)
	time.Sleep(time.Second)
	c.count(-1)
	return 0, nil
}

func (c *busyClient) count(change int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.running += change
	c.most = max(c.most, c.running)
}

// An SSH connection has room for 10 sessions. With all of them running tasks,
// the lock's heartbeat was turned away until another run took the lock as stale.
func TestExecutor_LeavesSessionsForTheHeartbeat(t *testing.T) {
	tasks := map[string]config.TaskConfig{}
	var all []string
	for i := range 12 {
		all = append(all, fmt.Sprintf("dep%d", i))
		tasks[all[i]] = config.TaskConfig{Run: "make " + all[i]}
	}
	tasks["ci"] = config.TaskConfig{Depends: []config.DependencyItem{{Parallel: all}}}
	plan, err := NewResolver(tasks).Resolve("ci", ResolveOptions{})
	require.NoError(t, err)
	resolved := &config.ResolvedConfig{Global: &config.GlobalConfig{}, Project: &config.Config{Tasks: tasks}}

	for name, tt := range map[string]struct {
		host config.Host
		want int
	}{
		"SSH host":   {config.Host{SSH: []string{"box"}}, 7},
		"local host": {config.Host{Local: true}, 12},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &busyClient{MockClient: sshtesting.NewMockClient("box")}
				conn := &host.Connection{Name: "box", Client: client, Host: tt.host}
				result, err := NewExecutor(resolved, conn, ExecutorOptions{Stdout: io.Discard, Stderr: io.Discard}).Execute(t.Context(), plan)
				require.NoError(t, err)
				assert.True(t, result.Success())
				assert.Len(t, result.StageResults[0].TaskResults, len(all))
				assert.Equal(t, tt.want, client.most)
			})
		})
	}
}

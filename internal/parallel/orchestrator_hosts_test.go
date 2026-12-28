package parallel

import (
	"context"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTaskInfo_AllowsHost(t *testing.T) {
	assert.True(t, TaskInfo{}.AllowsHost("any"))
	pinned := TaskInfo{AllowedHosts: []string{"m4-mini"}}
	assert.True(t, pinned.AllowsHost("m4-mini"))
	assert.False(t, pinned.AllowsHost("m1-linux"))
}

func TestOrchestrator_RestrictedTask_NeverRunsOnDisallowedHost(t *testing.T) {
	// Both hosts are unreachable. The pinned task must not be attempted on
	// host-a, and it fails with the restriction named in the error rather
	// than a generic host failure.
	tasks := []TaskInfo{
		{Name: "unit", Index: 0, Command: "echo unit"},
		{Name: "e2e", Index: 1, Command: "echo e2e", AllowedHosts: []string{"host-b"}},
	}
	hosts := map[string]config.Host{
		"host-a": {SSH: []string{"nonexistent-host-a-xxxx"}, Dir: "~"},
		"host-b": {SSH: []string{"nonexistent-host-b-xxxx"}, Dir: "~"},
	}
	orch := NewOrchestrator(tasks, hosts, []string{"host-a", "host-b"}, nil, Config{})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := orch.Run(ctx)
	require.NoError(t, err)
	require.NoError(t, ctx.Err(), "run did not finish")
	require.Len(t, result.TaskResults, 2)

	for _, tr := range result.TaskResults {
		assert.False(t, tr.Success())
		if tr.TaskName == "e2e" {
			assert.NotEqual(t, "host-a", tr.Host, "pinned task landed on a disallowed host")
			if tr.Host == "none" {
				require.Error(t, tr.Error)
				assert.Contains(t, tr.Error.Error(), "host-b")
			}
		}
	}
}

// TestOrchestrator_OnRequeueReportsCause - a host that was never reached is
// re-queued with its connect error, not reported as a lost connection.
func TestOrchestrator_OnRequeueReportsCause(t *testing.T) {
	hosts := map[string]config.Host{
		"host-a": {SSH: []string{"nonexistent-host-a-xxxx"}, Dir: "~"},
	}
	var causes []error
	cfg := Config{OnRequeue: func(taskName, hostName string, reason RequeueReason, cause error) {
		assert.Equal(t, ConnectFailed, reason)
		assert.Equal(t, "t1", taskName)
		assert.Equal(t, "host-a", hostName)
		causes = append(causes, cause)
	}}
	orch := NewOrchestrator([]TaskInfo{{Name: "t1", Command: "true"}}, hosts, []string{"host-a"}, nil, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := orch.Run(ctx)
	require.NoError(t, err)

	require.Len(t, causes, 1)
	require.Error(t, causes[0])
	assert.False(t, sshutil.IsConnectionLost(causes[0]))
}

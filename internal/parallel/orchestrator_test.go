package parallel

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewOrchestrator(t *testing.T) {
	tasks := []TaskInfo{
		{Name: "test", Command: "go test ./..."},
		{Name: "lint", Command: "golangci-lint run"},
	}
	hosts := map[string]config.Host{
		"dev":  {SSH: []string{"dev"}, Dir: "~/projects"},
		"prod": {SSH: []string{"prod"}, Dir: "~/projects"},
	}
	cfg := Config{MaxParallel: 2, FailFast: true}

	orch := NewOrchestrator(tasks, hosts, nil, nil, cfg)

	assert.NotNil(t, orch)
	assert.Len(t, orch.tasks, 2)
	assert.Len(t, orch.hosts, 2)
	assert.Len(t, orch.hostList, 2)
	assert.Equal(t, cfg.MaxParallel, orch.config.MaxParallel)
	assert.True(t, orch.config.FailFast)
	assert.NotNil(t, orch.results)
}

func TestOrchestrator_HostPriorityOrder(t *testing.T) {
	tasks := []TaskInfo{
		{Name: "test", Command: "echo test"},
	}
	hosts := map[string]config.Host{
		"host-a": {SSH: []string{"a"}, Dir: "~/projects"},
		"host-b": {SSH: []string{"b"}, Dir: "~/projects"},
		"host-c": {SSH: []string{"c"}, Dir: "~/projects"},
	}

	t.Run("hostOrder is preserved when provided", func(t *testing.T) {
		// Provide explicit order: c, a, b
		hostOrder := []string{"host-c", "host-a", "host-b"}
		orch := NewOrchestrator(tasks, hosts, hostOrder, nil, Config{})

		assert.Equal(t, []string{"host-c", "host-a", "host-b"}, orch.hostList)
	})

	t.Run("hostOrder nil falls back to map iteration", func(t *testing.T) {
		orch := NewOrchestrator(tasks, hosts, nil, nil, Config{})

		// Should have all 3 hosts (order may vary since map iteration is undefined)
		assert.Len(t, orch.hostList, 3)
		assert.Contains(t, orch.hostList, "host-a")
		assert.Contains(t, orch.hostList, "host-b")
		assert.Contains(t, orch.hostList, "host-c")
	})

	t.Run("empty hostOrder falls back to map iteration", func(t *testing.T) {
		orch := NewOrchestrator(tasks, hosts, []string{}, nil, Config{})

		// Should have all 3 hosts
		assert.Len(t, orch.hostList, 3)
	})

	t.Run("first host in order is used first for workers", func(t *testing.T) {
		// When we have 3 hosts in order: preferred, secondary, tertiary
		// The first worker should use 'preferred'
		hostOrder := []string{"preferred", "secondary", "tertiary"}
		hostsMap := map[string]config.Host{
			"preferred": {SSH: []string{"p"}, Dir: "~"},
			"secondary": {SSH: []string{"s"}, Dir: "~"},
			"tertiary":  {SSH: []string{"t"}, Dir: "~"},
		}
		orch := NewOrchestrator(tasks, hostsMap, hostOrder, nil, Config{})

		// Verify order is preserved
		assert.Equal(t, "preferred", orch.hostList[0])
		assert.Equal(t, "secondary", orch.hostList[1])
		assert.Equal(t, "tertiary", orch.hostList[2])
	})
}

func TestOrchestrator_EmptyTasks(t *testing.T) {
	orch := NewOrchestrator(nil, map[string]config.Host{
		"dev": {SSH: []string{"dev"}, Dir: "~/projects"},
	}, nil, nil, Config{})

	result, err := orch.Run(context.Background())

	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.Empty(t, result.TaskResults)
	assert.Equal(t, 0, result.Passed)
	assert.Equal(t, 0, result.Failed)
}

func TestOrchestrator_NoHosts_RunsLocally(t *testing.T) {
	tasks := []TaskInfo{{Name: "test", Command: "echo hello"}}
	orch := NewOrchestrator(tasks, nil, nil, nil, Config{})

	result, err := orch.Run(context.Background())

	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, 1, result.Passed)
	assert.Equal(t, 0, result.Failed)
	assert.Contains(t, result.HostsUsed, "local")
}

func TestOrchestrator_EmptyHostMap_RunsLocally(t *testing.T) {
	tasks := []TaskInfo{{Name: "test", Command: "echo hello"}}
	orch := NewOrchestrator(tasks, map[string]config.Host{}, nil, nil, Config{})

	result, err := orch.Run(context.Background())

	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, 1, result.Passed)
	assert.Equal(t, 0, result.Failed)
	assert.Contains(t, result.HostsUsed, "local")
}

func TestOrchestrator_LocalExecution_FailedTask(t *testing.T) {
	tasks := []TaskInfo{{Name: "fail", Command: "exit 1"}}
	orch := NewOrchestrator(tasks, nil, nil, nil, Config{})

	result, err := orch.Run(context.Background())

	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, 0, result.Passed)
	assert.Equal(t, 1, result.Failed)
	assert.False(t, result.Success())
}

func TestOrchestrator_LocalExecution_FailFast(t *testing.T) {
	tasks := []TaskInfo{
		{Name: "fail", Command: "exit 1"},
		{Name: "skip", Command: "echo should not run"},
	}
	orch := NewOrchestrator(tasks, nil, nil, nil, Config{FailFast: true})

	result, err := orch.Run(context.Background())

	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, 1, result.Skipped)
	assert.Equal(t, 1, len(result.TaskResults))
	assert.Equal(t, 0, result.Passed)
	assert.Equal(t, 1, result.Failed)
}

func TestOrchestrator_LocalExecution_WithSetup(t *testing.T) {
	// Create a temp file to track setup execution
	tmpDir := t.TempDir()
	setupFile := tmpDir + "/setup_ran"

	tasks := []TaskInfo{
		{Name: "task1", Command: "cat " + setupFile},
		{Name: "task2", Command: "cat " + setupFile},
	}

	// Setup command creates a marker file
	cfg := Config{Setup: "echo setup_complete > " + setupFile}
	orch := NewOrchestrator(tasks, nil, nil, nil, cfg)

	result, err := orch.Run(context.Background())

	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, 2, result.Passed)
	assert.Equal(t, 0, result.Failed)

	// Both tasks should have read from the setup file
	for _, tr := range result.TaskResults {
		assert.Contains(t, string(tr.Output), "setup_complete")
	}
}

func TestOrchestrator_LocalExecution_SetupRunsOnce(t *testing.T) {
	// Create a temp file that counts setup invocations
	tmpDir := t.TempDir()
	counterFile := tmpDir + "/counter"

	tasks := []TaskInfo{
		{Name: "task1", Command: "cat " + counterFile},
		{Name: "task2", Command: "cat " + counterFile},
		{Name: "task3", Command: "cat " + counterFile},
	}

	// Setup command appends a line each time it runs
	cfg := Config{Setup: "echo x >> " + counterFile}
	orch := NewOrchestrator(tasks, nil, nil, nil, cfg)

	result, err := orch.Run(context.Background())

	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, 3, result.Passed)

	// Each task should see exactly one "x" (setup ran only once)
	for _, tr := range result.TaskResults {
		// Output should contain exactly one "x" followed by newline
		assert.Equal(t, "x\n", string(tr.Output), "Task %s should see setup ran exactly once", tr.TaskName)
	}
}

func TestOrchestrator_LocalExecution_SetupFailure_AbortsAllTasks(t *testing.T) {
	tasks := []TaskInfo{
		{Name: "task1", Command: "echo task1"},
		{Name: "task2", Command: "echo task2"},
		{Name: "task3", Command: "echo task3"},
	}

	// Setup command that fails
	cfg := Config{Setup: "exit 1"}
	orch := NewOrchestrator(tasks, nil, nil, nil, cfg)

	result, err := orch.Run(context.Background())

	require.NoError(t, err)
	assert.NotNil(t, result)
	// All tasks should fail because setup failed
	assert.Equal(t, 0, result.Passed)
	assert.Equal(t, 3, result.Failed)

	// Each task should have the setup failure error
	for _, tr := range result.TaskResults {
		assert.NotNil(t, tr.Error)
		assert.Contains(t, tr.Error.Error(), "setup command failed")
	}
}

func TestOrchestrator_ContextCancellation(t *testing.T) {
	tasks := []TaskInfo{{Name: "test", Command: "sleep 10"}}
	hosts := map[string]config.Host{
		"dev": {SSH: []string{"dev"}, Dir: "~/projects"},
	}

	orch := NewOrchestrator(tasks, hosts, nil, nil, Config{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	// Should return quickly without error since context is cancelled
	result, err := orch.Run(ctx)

	// Context cancellation is handled gracefully
	assert.NoError(t, err)
	assert.NotNil(t, result)
}

func TestTaskResult_Success(t *testing.T) {
	tests := []struct {
		name   string
		result TaskResult
		want   bool
	}{
		{
			name:   "exit code 0 no error",
			result: TaskResult{ExitCode: 0, Error: nil},
			want:   true,
		},
		{
			name:   "exit code 1",
			result: TaskResult{ExitCode: 1, Error: nil},
			want:   false,
		},
		{
			name:   "exit code 0 with error",
			result: TaskResult{ExitCode: 0, Error: context.DeadlineExceeded},
			want:   false,
		},
		{
			name:   "both exit code and error",
			result: TaskResult{ExitCode: 1, Error: context.Canceled},
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.result.Success())
		})
	}
}

func TestResult_Success(t *testing.T) {
	tests := []struct {
		name   string
		result Result
		want   bool
	}{
		{
			name:   "no failures",
			result: Result{Passed: 5, Failed: 0},
			want:   true,
		},
		{
			name:   "one failure",
			result: Result{Passed: 4, Failed: 1},
			want:   false,
		},
		{
			name:   "skipped task",
			result: Result{Passed: 1, Skipped: 1},
			want:   false,
		},
		{
			name:   "all failures",
			result: Result{Passed: 0, Failed: 5},
			want:   false,
		},
		{
			name:   "empty result",
			result: Result{},
			want:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.result.Success())
		})
	}
}

func TestConfig_Defaults(t *testing.T) {
	cfg := DefaultConfig()

	assert.Equal(t, 0, cfg.MaxParallel)
	assert.False(t, cfg.FailFast)
	assert.Equal(t, time.Duration(0), cfg.Timeout)
	assert.Equal(t, OutputProgress, cfg.OutputMode)
	assert.False(t, cfg.SaveLogs)
	assert.Empty(t, cfg.LogDir)
}

func TestTaskStatus_String(t *testing.T) {
	tests := []struct {
		status TaskStatus
		want   string
	}{
		{TaskPending, "pending"},
		{TaskSyncing, "syncing"},
		{TaskRunning, "running"},
		{TaskPassed, "passed"},
		{TaskFailed, "failed"},
		{TaskStatus(99), "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.status.String())
		})
	}
}

func TestBuildResult(t *testing.T) {
	orch := &Orchestrator{
		results: []TaskResult{
			{TaskName: "test1", Host: "host1", ExitCode: 0},
			{TaskName: "test2", Host: "host2", ExitCode: 0},
			{TaskName: "test3", Host: "host1", ExitCode: 1},
			{TaskName: "test4", Host: NoHost, ExitCode: 1},
		},
	}

	duration := 5 * time.Second

	result := orch.buildResult(duration)

	assert.Equal(t, 4, len(result.TaskResults))
	assert.Equal(t, 2, result.Passed)
	assert.Equal(t, 2, result.Failed)
	assert.Equal(t, duration, result.Duration)
	assert.Equal(t, []string{"host1", "host2"}, result.HostsUsed)
}

// TestOrchestrator_LocalExecution_MultipleTasks verifies that local execution
// processes all tasks sequentially when no remote hosts are configured.
// This is the fallback behavior when hosts are unavailable.
func TestOrchestrator_LocalExecution_MultipleTasks(t *testing.T) {
	tasks := []TaskInfo{
		{Name: "task1", Index: 0, Command: "echo task1"},
		{Name: "task2", Index: 1, Command: "echo task2"},
		{Name: "task3", Index: 2, Command: "echo task3"},
		{Name: "task4", Index: 3, Command: "echo task4"},
		{Name: "task5", Index: 4, Command: "echo task5"},
		{Name: "task6", Index: 5, Command: "echo task6"},
	}

	// No hosts configured - runs locally via runLocal()
	orch := NewOrchestrator(tasks, nil, nil, nil, Config{})

	result, err := orch.Run(context.Background())

	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, 6, result.Passed)
	assert.Equal(t, 0, result.Failed)
	assert.True(t, result.Success())

	// Verify all tasks completed
	assert.Len(t, result.TaskResults, 6)

	// All should be on "local" since no remote hosts
	for _, tr := range result.TaskResults {
		assert.Equal(t, "local", tr.Host)
		assert.Equal(t, 0, tr.ExitCode)
	}
}

// TestOrchestrator_LocalExecution_ManyTasks verifies local execution handles
// larger task counts correctly.
func TestOrchestrator_LocalExecution_ManyTasks(t *testing.T) {
	tasks := make([]TaskInfo, 10)
	for i := 0; i < 10; i++ {
		tasks[i] = TaskInfo{
			Name:    fmt.Sprintf("task%d", i+1),
			Index:   i,
			Command: fmt.Sprintf("echo task%d", i+1),
		}
	}

	// No hosts means local execution
	orch := NewOrchestrator(tasks, nil, nil, nil, Config{})

	result, err := orch.Run(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 10, result.Passed)
	assert.Equal(t, 0, result.Failed)
	assert.True(t, result.Success())
}

// TestOrchestrator_RemotePath_CompletesWithoutDeadlock is a regression test for
// issue #177: the run hung once all tasks had completed. Unreachable hosts
// exercise the workers and the schedule without needing SSH.
func TestOrchestrator_RemotePath_CompletesWithoutDeadlock(t *testing.T) {
	tests := []struct {
		name  string
		tasks []TaskInfo
		hosts map[string]config.Host
	}{
		{
			name:  "single task single host",
			tasks: []TaskInfo{{Name: "test", Index: 0, Command: "echo test"}},
			hosts: map[string]config.Host{
				"fake": {SSH: []string{"nonexistent-host-xxxx"}, Dir: "~/proj"},
			},
		},
		{
			name: "multiple tasks single host",
			tasks: []TaskInfo{
				{Name: "vet", Index: 0, Command: "go vet"},
				{Name: "lint", Index: 1, Command: "golangci-lint run"},
			},
			hosts: map[string]config.Host{
				"fake": {SSH: []string{"nonexistent-host-xxxx"}, Dir: "~/proj"},
			},
		},
		{
			name: "multiple tasks multiple hosts",
			tasks: []TaskInfo{
				{Name: "test", Index: 0, Command: "go test"},
				{Name: "vet", Index: 1, Command: "go vet"},
				{Name: "lint", Index: 2, Command: "golangci-lint run"},
			},
			hosts: map[string]config.Host{
				"host-a": {SSH: []string{"fake-a"}, Dir: "~"},
				"host-b": {SSH: []string{"fake-b"}, Dir: "~"},
			},
		},
		{
			name: "more tasks than hosts",
			tasks: []TaskInfo{
				{Name: "t1", Index: 0, Command: "echo 1"},
				{Name: "t2", Index: 1, Command: "echo 2"},
				{Name: "t3", Index: 2, Command: "echo 3"},
				{Name: "t4", Index: 3, Command: "echo 4"},
				{Name: "t5", Index: 4, Command: "echo 5"},
			},
			hosts: map[string]config.Host{
				"h1": {SSH: []string{"fake1"}, Dir: "~"},
				"h2": {SSH: []string{"fake2"}, Dir: "~"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orch := NewOrchestrator(tt.tasks, tt.hosts, nil, nil, Config{})

			// 5-second timeout acts as a deadlock detector. Run() should complete
			// well within this window since all hosts are unreachable.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			result, err := orch.Run(ctx)

			require.NoError(t, err, "Run() should not return an error")
			require.NotNil(t, result, "Run() should return a result")

			// The key assertion: Run() returned before the deadline, meaning no deadlock.
			// Before the fix, Run() would hang indefinitely here.
			require.NoError(t, ctx.Err(),
				"context timed out — likely deadlock in orchestrator shutdown")

			// Every task should produce a result (hosts are unreachable, so all fail)
			require.Equal(t, len(tt.tasks), len(result.TaskResults),
				"expected one result per task")
			for _, tr := range result.TaskResults {
				assert.False(t, tr.Success(), "task %s should have failed", tr.TaskName)
			}
		})
	}
}

//go:build unix

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/parallel"
	"github.com/rileyhilliard/rr/internal/parallel/logs"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

func TestParallelStalledRelease(t *testing.T) {
	if mode := os.Getenv("RR_TEST_STALLED_RELEASE"); mode != "" {
		require.Zero(t, runStalledRelease(t, mode == "signal"))
		return
	}
	t.Run("result last", func(t *testing.T) {
		exit := stalledReleaseProcess(t, "finish")
		require.Equal(t, 0, exit.code, exit.stderr)
		assert.Regexp(t, `^PASS\n(coverage: .*\n)?$`, exit.stdout, "only the test runner writes to stdout")
		events := parsePhaseEvents(t, exit.stderr)
		require.NotEmpty(t, events)
		result := events[len(events)-1]
		require.Equal(t, "result", result.Type, exit.stderr)
		assert.Equal(t, "success", result.Status)
		require.NotNil(t, result.ExitCode)
		assert.Zero(t, *result.ExitCode)
		var warnings, waiting []string
		for _, ev := range events {
			if ev.Phase == "lock" && ev.Status == "waiting" {
				assert.Contains(t, ev.Details["message"], "'mini' hasn't answered")
				waiting = append(waiting, ev.Host)
			}
			if ev.Phase == "lock" && ev.Status == "warn" {
				assert.Contains(t, ev.Details["message"], "couldn't release the lock on mini")
				warnings = append(warnings, ev.Host)
			}
		}
		assert.Equal(t, []string{"mini"}, waiting)
		assert.Equal(t, []string{"mini"}, warnings)
		dir, ok := result.Details["log_dir"].(string)
		require.True(t, ok)
		data, err := os.ReadFile(filepath.Join(dir, "summary.json"))
		require.NoError(t, err)
		var summary logs.SummaryJSON
		require.NoError(t, json.Unmarshal(data, &summary))
		assert.Equal(t, 2, summary.Passed)
		assert.Zero(t, summary.Failed)
	})
	t.Run("second SIGTERM", func(t *testing.T) {
		exit := stalledReleaseProcess(t, "signal")
		assert.Equal(t, 130, exit.code, exit.stderr)
		assert.NotContains(t, exit.stderr, `"type":"result"`)
	})
}

// stalledReleaseProcess isolates signals and captures everything printed up
// to process exit, including anything written after the result.
func stalledReleaseProcess(t *testing.T, mode string) rrExit {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestParallelStalledRelease$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "RR_TEST_STALLED_RELEASE="+mode, "TMPDIR="+cmd.Dir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	err := cmd.Wait()
	require.NoError(t, ctx.Err(), stderr.String())
	if err != nil {
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, stderr.String())
	}
	return rrExit{stdout: stdout.String(), stderr: stderr.String(), code: cmd.ProcessState.ExitCode()}
}

// runStalledRelease runs two shards on a local host that stops answering
// after the second shard. The child uses its parent's temporary directory.
func runStalledRelease(t *testing.T, signal bool) int {
	dir, err := os.Getwd()
	require.NoError(t, err)
	defer lock.SetAnswerLimitForTesting(time.Second)()
	writer, err := logs.NewLogWriter(dir, "test")
	require.NoError(t, err)
	cfg := parallel.Config{OutputMode: parallel.OutputProgress}
	setParallelEventHooks(&cfg, time.Minute)
	tasks, err := shardInfos("test", &config.TaskConfig{Run: "true"}, 2, nil, 0)
	require.NoError(t, err)
	unstarted := reportTasks(&cfg, writer, len(tasks), dir)
	stallAfterLastShard(t, &cfg, signal)
	project := config.DefaultConfig()
	project.Lock.Dir = filepath.Join(dir, "locks")
	hosts := map[string]config.Host{"mini": {Local: true, Dir: dir}}
	orch := parallel.NewOrchestrator(tasks, hosts, nil, &config.ResolvedConfig{Project: project}, cfg)
	result, _, err := executeParallel(orch, &parallelSyncNotices{}, writer, "test")
	require.NoError(t, err)
	unstarted()
	return renderParallelResult(result, dir, writer, "test", "", true)
}

// stallAfterLastShard delays the yield until rr reports the wait, then
// blocks the release after the second shard.
func stallAfterLastShard(t *testing.T, cfg *parallel.Config, signal bool) {
	noticed := make(chan struct{})
	resume := sync.OnceFunc(func() { close(noticed) })
	slow := cfg.OnHostSlow
	cfg.OnHostSlow = func(name string) {
		slow(name)
		resume()
	}
	client := &stalledReleaseClient{signal: signal, noticed: noticed, ctx: t.Context()}
	cfg.CheckTask = func(_ context.Context, conn *host.Connection, task parallel.TaskInfo) error {
		if task.Index == 0 {
			client.SSHClient, conn.Client = conn.Client, client
		}
		return nil
	}
	cfg.AfterTask = func(ctx context.Context, _ parallel.TaskInfo, _ parallel.TaskResult) {
		if client.finished.Add(1) != 2 {
			return
		}
		if signal {
			assert.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
			<-ctx.Done()               // the first signal reached rr before the second
			time.Sleep(2 * stopRepeat) // and the second is one of its own
		}
	}
}

type stalledReleaseClient struct {
	sshutil.SSHClient
	finished atomic.Int32
	noticed  <-chan struct{}
	signal   bool
	ctx      context.Context
}

func (c *stalledReleaseClient) Exec(cmd string) ([]byte, []byte, int, error) {
	switch c.finished.Load() {
	case 0:
		return c.SSHClient.Exec(cmd)
	case 1:
		<-c.noticed
		return c.SSHClient.Exec(cmd)
	}
	if c.signal {
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			return nil, nil, -1, err
		}
	}
	<-c.ctx.Done()
	return nil, nil, -1, c.ctx.Err()
}

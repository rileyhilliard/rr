package cli

import (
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

// A parallel or repeated run that lets a waiting run have its host says so in
// one lock/yielded event, and still ends as a success.
func TestParallelRuns_YieldedEvent(t *testing.T) {
	tests := []struct {
		name string
		run  func() (int, error)
	}{
		{name: "parallel task", run: func() (int, error) {
			return RunParallelTask(ParallelTaskOptions{TaskName: "pair", Local: true, NoLogs: true})
		}},
		{name: "rr <task> --repeat", run: func() (int, error) { return runTaskRepeated("one", nil, 2, "", "", nil, true, nil) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			projectDir, lockCfg := writeMachineLockConfigs(t, "[box]")
			t.Chdir(projectDir)
			t.Cleanup(lock.SetRetryIntervalForTesting(20 * time.Millisecond))
			lockCfg.Timeout = time.Minute
			queued := filepath.Join(t.TempDir(), "queued-once")
			project := `version: 1
hosts: [box]
lock: {timeout: 1m, dir: ` + lockCfg.Dir + `}
tasks:
  pair: {parallel: [one, one-more]}
  one:
    run: until [ -e ` + queued + ` ] || ls ` + filepath.Join(lockCfg.Dir, "rr.queue") + ` 2>/dev/null | grep -q .; do sleep 0.02; done; touch ` + queued + `
  one-more: {run: echo two}
`
			require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), []byte(project), 0o644))

			other := host.NewLocalHostConnection("dev", config.Host{Local: true, Dir: t.TempDir()})
			otherIsDone := make(chan struct{})
			go func() {
				defer close(otherIsDone)
				for !lock.IsLocked(other, lockCfg) && t.Context().Err() == nil {
					time.Sleep(5 * time.Millisecond)
				}
				held, err := lock.Acquire(other, lockCfg, "rr test (other run)", lock.WithContext(t.Context()))
				if assert.NoError(t, err) {
					time.Sleep(time.Second) // a run that's over before this one looks isn't reported
					assert.NoError(t, held.Release())
				}
			}()

			var code int
			var err error
			_, events := runCaptured(t, func() { code, err = tt.run() })
			<-otherIsDone
			require.NoError(t, err, events)
			assert.Zero(t, code, events)

			yielded := phaseEvents(t, events, "lock", "yielded")
			require.Len(t, yielded, 1, events)
			assert.Equal(t, "dev", yielded[0].Host)
			assert.Equal(t, "Other runs were waiting for dev, so they go first. This run carries on there after them.", yielded[0].Details["message"])
			holders, ok := yielded[0].Details["holders"].([]interface{})
			require.True(t, ok, events)
			assert.Equal(t, "dev", holders[0].(map[string]interface{})["host"])
			assert.Empty(t, phaseEvents(t, events, "lock", "waiting"), events)
		})
	}
}

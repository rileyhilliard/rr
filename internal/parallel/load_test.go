package parallel

import (
	"context"
	"fmt"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/load"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// Each command ends when the test lets it. Only the load sampler opens
// sessions while it runs.
type loadClient struct {
	*host.LocalClient
	finish   chan struct{}
	idle     int
	sessions int
}

func (c *loadClient) ExecStreamContext(ctx context.Context, _ string, _, _ io.Writer) (int, error) {
	select {
	case <-ctx.Done():
		return 130, ctx.Err()
	case <-c.finish:
		return 0, nil
	}
}

func (c *loadClient) NewSession() (sshutil.Session, error) {
	c.sessions++
	return loadSession{c.idle}, nil
}

type loadSession struct{ idle int }

func (s loadSession) Close() error { return nil }
func (s loadSession) Output(string) ([]byte, error) {
	return fmt.Appendf(nil, "CPU usage: 0%% user, 0%% sys, %d%% idle\n---\nPages active: 1.\nhw.memsize: 32768\n---\n4\n", s.idle), nil
}

func TestLoadBetweenSubtasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &loadClient{LocalClient: host.NewLocalClient(), finish: make(chan struct{})}
		tasks := []TaskInfo{{Name: "test", Index: 0}, {Name: "test", Index: 1}}
		o := NewOrchestrator(tasks, nil, nil, nil, Config{OutputMode: OutputNone})
		o.outputMgr.InitTasks(tasks)
		defer o.outputMgr.Close()
		w := &hostWorker{orchestrator: o, conn: &host.Connection{Client: client}, hostName: "box"}
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for i, task := range tasks {
			client.idle = []int{10, 75}[i]
			done := make(chan TaskResult, 1)
			go func() { done <- w.runCommand(ctx, task, uncoordinated) }()
			<-time.After(11 * time.Second)
			if i == 0 {
				close(client.finish)
			} else {
				cancel()
			}
			select {
			case result := <-done:
				o.results = append(o.results, result)
			case <-time.After(time.Second):
				t.Fatal("command didn't return")
			}
			count := client.sessions
			<-time.After(15 * time.Second)
			synctest.Wait()
			assert.Equal(t, count, client.sessions, "sampled after command ended")
			client.finish = make(chan struct{})
		}
		timing := o.timing(start)
		for i, pct := range []float64{90, 25} {
			require.NotNil(t, timing.Tasks[i].Load)
			assert.Equal(t, &load.Summary{Cores: 4, CPUAvg: pct, CPUPeak: pct, MemPeak: 50, Samples: 2}, timing.Tasks[i].Load)
		}
		assert.Equal(t, 130, o.results[1].ExitCode)
	})
}

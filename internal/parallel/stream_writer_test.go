package parallel

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

// screen is what the user sees: a buffer the test reads while a task writes.
type screen struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *screen) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// streamWorker is a way to run one task in stream mode.
type streamWorker struct {
	name string
	host string // as the prefix names it
	run  func(o *Orchestrator, ctx context.Context, task TaskInfo) TaskResult
}

// streamWorkers returns both workers. The host worker gets a host on this
// machine, whose client writes stdout and stderr separately as SSH does.
func streamWorkers(t *testing.T) []streamWorker {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the commands need a POSIX shell")
	}
	return []streamWorker{
		{name: "local worker", host: "local", run: func(o *Orchestrator, ctx context.Context, task TaskInfo) TaskResult {
			result := (&localWorker{orchestrator: o}).executeTask(ctx, task)
			o.record(result)
			return result
		}},
		{name: "host worker", host: "dev", run: func(o *Orchestrator, ctx context.Context, task TaskInfo) TaskResult {
			h := config.Host{Local: true, Dir: t.TempDir()}
			o.schedule = newSchedule([]TaskInfo{task}, []string{"dev"}, 0, nil)
			w := &hostWorker{
				orchestrator: o, hostName: "dev", host: h, conn: host.NewLocalHostConnection("dev", h),
				synced: true, // there's nothing to sync
			}
			w.runTask(ctx, o.schedule.take("dev", holdWhole))
			return o.results[0]
		}},
	}
}

// newStreamOrchestrator returns an orchestrator in stream mode that prints to
// the returned screen.
func newStreamOrchestrator() (*Orchestrator, *screen) {
	out := &screen{}
	o := NewOrchestrator(nil, nil, nil, &config.ResolvedConfig{Project: &config.Config{}}, Config{})
	o.callerCtx = context.Background()
	o.outputMgr = NewOutputManager(OutputStream, false)
	o.outputMgr.SetWriter(out)
	return o, out
}

// --stream shows each line of stdout and stderr while the task is still
// running, and shows none of them again when it ends.
func TestStream_ShowsLinesWhileTheTaskRuns(t *testing.T) {
	for _, worker := range streamWorkers(t) {
		t.Run(worker.name, func(t *testing.T) {
			o, out := newStreamOrchestrator()
			gate := filepath.Join(t.TempDir(), "gate")
			// Waits for the test to have seen the first lines, for 20s at most.
			command := fmt.Sprintf(`echo first; echo warning >&2
i=0; while [ ! -e '%s' ] && [ $i -lt 400 ]; do sleep 0.05; i=$((i+1)); done
printf last`, gate)

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan TaskResult, 1)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				done <- worker.run(o, ctx, TaskInfo{Name: "task", Command: command})
			}()
			t.Cleanup(func() { // stops the command if the test gave up on it
				cancel()
				<-finished
			})

			prefix := "[" + worker.host + ":task] "
			require.Eventually(t, func() bool {
				shown := out.String()
				return strings.Contains(shown, prefix+"first\n") && strings.Contains(shown, prefix+"warning\n")
			}, 10*time.Second, 10*time.Millisecond, "both lines show before the task ends")
			assert.NotContains(t, out.String(), "last")

			require.NoError(t, os.WriteFile(gate, nil, 0o600))
			result := <-done
			require.True(t, result.Success(), "exit %d err %v", result.ExitCode, result.Error)

			lines := strings.Split(out.String(), "\n")
			require.Len(t, lines, 7, "syncing, running, three lines, the result, and the final newline: %q", lines)
			assert.ElementsMatch(t, []string{prefix + "first", prefix + "warning"}, lines[2:4])
			assert.Equal(t, prefix+"last", lines[4], "a last line without a newline shows before the result")
			assert.True(t, strings.HasSuffix(string(result.Output), "\nlast"),
				"the output keeps the order in which the lines came: %q", result.Output)
		})
	}
}

// What a task's result, log and failure parsing get is the task's whole
// output. The local worker has one stream. A host worker has two, so lines
// written at the same moment can swap places, but only between the streams.
func TestStream_KeepsTheFullOutput(t *testing.T) {
	const command = `i=0; while [ $i -lt 100 ]; do echo "out $i"; echo "err $i" >&2; i=$((i+1)); done; echo; printf end`
	var written, stdout, stderr strings.Builder
	for i := range 100 {
		fmt.Fprintf(&written, "out %d\nerr %d\n", i, i)
		fmt.Fprintf(&stdout, "out %d\n", i)
		fmt.Fprintf(&stderr, "err %d\n", i)
	}
	for _, worker := range streamWorkers(t) {
		t.Run(worker.name, func(t *testing.T) {
			o, _ := newStreamOrchestrator()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			t.Cleanup(cancel)
			result := worker.run(o, ctx, TaskInfo{Name: "task", Command: command})
			require.True(t, result.Success(), "exit %d err %v", result.ExitCode, result.Error)
			if worker.name == "local worker" {
				assert.Equal(t, written.String()+"\nend", string(result.Output))
				return
			}
			var fromStdout, fromStderr strings.Builder
			for line := range strings.Lines(string(result.Output)) {
				if strings.HasPrefix(line, "err ") {
					fromStderr.WriteString(line)
				} else {
					fromStdout.WriteString(line)
				}
			}
			assert.Equal(t, stdout.String()+"\nend", fromStdout.String())
			assert.Equal(t, stderr.String(), fromStderr.String())
		})
	}
}

// A line is shown once, when it's complete, however the writes cut it up.
func TestStreamWriter_ShowsWholeLines(t *testing.T) {
	tests := []struct {
		name      string
		writes    []string
		shown     []string // the lines on screen after each write
		finalLine string   // what finish adds
	}{
		{name: "a line in pieces", writes: []string{"he", "llo", "\n"}, shown: []string{"", "", "hello\n"}},
		{name: "several lines and the start of another", writes: []string{"a\nb\nc", "d\n"}, shown: []string{"a\nb\n", "a\nb\ncd\n"}},
		{name: "no newline at the end", writes: []string{"a\nb"}, shown: []string{"a\n"}, finalLine: "b\n"},
		{name: "blank lines aren't shown", writes: []string{"a\n\n", "\nb\n"}, shown: []string{"a\n", "a\nb\n"}},
		{name: "no output"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, out := newStreamOrchestrator()
			w := newStreamWriter(o.outputMgr, TaskInfo{Name: "task"}, false, nil)
			onScreen := func() string { return strings.ReplaceAll(out.String(), "[:task] ", "") }

			last := ""
			for i, p := range tt.writes {
				n, err := w.Write([]byte(p))
				require.NoError(t, err)
				require.Equal(t, len(p), n)
				last = tt.shown[i]
				assert.Equal(t, last, onScreen(), "after write %d", i)
			}
			assert.Equal(t, strings.Join(tt.writes, ""), string(w.finish()))
			assert.Equal(t, last+tt.finalLine, onScreen())
		})
	}
}

// A command rr stopped waiting for can keep writing. That changes neither the
// result rr already has nor the screen, and the command gets no write error.
func TestStreamWriter_DropsWritesAfterFinish(t *testing.T) {
	o, out := newStreamOrchestrator()
	w := newStreamWriter(o.outputMgr, TaskInfo{Name: "task"}, false, nil)

	// Keeps writing across finish, for the race detector.
	started, stop, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			_, _ = w.Write([]byte("tick\n"))
			if i == 0 {
				close(started)
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	<-started
	output := w.finish()
	result, shown := string(output), out.String()
	n, err := w.Write([]byte("late\n"))
	close(stop)
	<-stopped

	require.NoError(t, err)
	assert.Equal(t, len("late\n"), n)
	assert.Contains(t, result, "tick\n")
	assert.Equal(t, result, string(output))
	assert.Equal(t, result, string(w.finish()))
	assert.Equal(t, shown, out.String())
}

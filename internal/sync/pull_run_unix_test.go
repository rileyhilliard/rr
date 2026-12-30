//go:build !windows

package sync

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// putOnPath puts a shell script called name first on PATH.
func putOnPath(t *testing.T, name, body string) {
	t.Helper()
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// pidIn returns the pid a script wrote to path, or 0 if it hasn't yet.
func pidIn(path string) int {
	data, err := os.ReadFile(path)
	if err != nil || !strings.HasSuffix(string(data), "\n") {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid
}

// killAtEnd kills the process whose pid is in path when the test ends, in
// case the code under test left it running.
func killAtEnd(t *testing.T, path string) {
	t.Helper()
	t.Cleanup(func() {
		if pid := pidIn(path); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
}

func pullConn(dir string) *host.Connection {
	return &host.Connection{Name: "box", Alias: "box-lan", Host: config.Host{Dir: dir}}
}

// A file rewritten with the same size and mtime looks unchanged to rsync's
// quick check, and has to be pulled anyway. The "remote" is this machine: an
// ssh that drops its options and host and runs the command here.
func TestPull_FetchesChangeWithSameSizeAndMtime(t *testing.T) {
	if err := exec.Command("rsync", "--info=help").Run(); err != nil {
		t.Skipf("needs an rsync with --info: %v", err)
	}
	putOnPath(t, "ssh", `while [ "${1#-}" != "$1" ]; do shift 2; done
shift
exec sh -c "$*"`)
	pulls := map[string]func(srcDir string, opts PullOptions) error{
		"from a remote": func(srcDir string, opts PullOptions) error {
			return Pull(context.Background(), pullConn(srcDir), opts, nil)
		},
		"in place": func(srcDir string, opts PullOptions) error {
			_, err := PullInPlace(context.Background(), srcDir, opts, nil)
			return err
		},
	}
	for name, pull := range pulls {
		t.Run(name, func(t *testing.T) {
			src, dest := t.TempDir(), t.TempDir()
			mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			for dir, content := range map[string]string{src: "new\n", dest: "old\n"} {
				path := filepath.Join(dir, "report.txt")
				require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
				require.NoError(t, os.Chtimes(path, mtime, mtime))
			}

			require.NoError(t, pull(src, PullOptions{
				Patterns:    []config.PullItem{{Src: "report.txt"}},
				DefaultDest: dest,
			}))

			got, err := os.ReadFile(filepath.Join(dest, "report.txt"))
			require.NoError(t, err)
			assert.Equal(t, "new\n", string(got))
		})
	}
}

// Cancelling a sync or a pull stops an rsync that hangs, including one that
// ignores the interrupt or leaves its ssh behind with its output open, and says
// it was interrupted. The scripts give up on their own after about 30 seconds.
func TestCancelStopsRsync(t *testing.T) {
	const hang = `echo $$ > "$PID_FILE"; i=0; while [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done`
	const leaveChild = `sleep 30 & echo $! > "$PID_FILE.child"; ` + hang
	f := newPruneHost(t)
	operations := map[string]func(ctx context.Context, progress io.Writer) error{
		"pull": func(ctx context.Context, progress io.Writer) error {
			return Pull(ctx, pullConn("/srv/app"), PullOptions{Patterns: []config.PullItem{{Src: "a"}}}, progress)
		},
		"sync": func(ctx context.Context, progress io.Writer) error {
			return SyncWithOptions(ctx, f.conn, f.localDir, config.SyncConfig{}, progress, nil)
		},
	}
	tests := []struct {
		name     string
		onInt    string
		script   string
		progress io.Writer
	}{
		{name: "stops when interrupted", onInt: "exit 20", script: hang},
		{name: "ignores the interrupt, with progress", script: hang, progress: io.Discard},
		{name: "leaves its output open, with progress", onInt: "exit 20", script: leaveChild, progress: io.Discard},
	}
	for operation, start := range operations {
		for _, tt := range tests {
			t.Run(operation+"/"+tt.name, func(t *testing.T) {
				pidFile := filepath.Join(t.TempDir(), "pid")
				killAtEnd(t, pidFile)
				killAtEnd(t, pidFile+".child")
				putOnPath(t, "rsync", fmt.Sprintf("PID_FILE='%s'\ntrap '%s' INT\n%s", pidFile, tt.onInt, tt.script))
				t.Chdir(t.TempDir())

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ended := make(chan error, 1)
				go func() { ended <- start(ctx, tt.progress) }()
				require.Eventually(t, func() bool { return pidIn(pidFile) > 0 },
					10*time.Second, 10*time.Millisecond, "rsync never started")
				cancel()

				select {
				case err := <-ended:
					require.Error(t, err)
					assert.True(t, errors.IsCode(err, errors.ErrInterrupted), "got %v", err)
					assert.ErrorIs(t, err, context.Canceled)
				case <-time.After(15 * time.Second):
					t.Fatal("it didn't stop")
				}
				assert.Error(t, syscall.Kill(pidIn(pidFile), 0), "rsync is gone")
			})
		}
	}
}

// Both outputs arrive complete, whole lines at a time, and stderr is returned
// too, for the error message.
func TestRunRsync_StreamsBothOutputs(t *testing.T) {
	putOnPath(t, "rsync", `i=0; while [ $i -lt 2000 ]; do echo "out $i"; printf 'err %d\r' $i >&2; i=$((i+1)); done; exit 23`)
	rsyncPath, err := FindRsync()
	require.NoError(t, err)
	var out, errOut []string
	progress := &lockedLines{}

	stderr, err := runRsync(t.Context(), rsyncPath, nil, progress)

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 23, exitErr.ExitCode())
	var wantOut, wantErr []string
	for i := range 2000 {
		wantOut = append(wantOut, fmt.Sprintf("out %d", i))
		wantErr = append(wantErr, fmt.Sprintf("err %d", i))
	}
	for _, line := range progress.lines() {
		if strings.HasPrefix(line, "out") {
			out = append(out, line)
		} else {
			errOut = append(errOut, line)
		}
	}
	assert.Equal(t, wantOut, out)
	assert.Equal(t, wantErr, errOut)
	assert.Equal(t, strings.Join(wantErr, "\n")+"\n", stderr)
}

// lockedLines collects what two goroutines write.
type lockedLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLines) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Split(strings.TrimSuffix(l.buf.String(), "\n"), "\n")
}

// A process rsync leaves behind holding its output open (ssh's connection
// sharing master, say) doesn't fail a pull that worked.
func TestPull_SucceedsWithOutputHeldOpen(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	killAtEnd(t, pidFile)
	putOnPath(t, "rsync", fmt.Sprintf("sleep 20 &\necho $! > '%s'\nexit 0", pidFile))
	t.Chdir(t.TempDir())

	err := Pull(context.Background(), pullConn("/srv/app"), PullOptions{Patterns: []config.PullItem{{Src: "a"}}}, nil)

	assert.NoError(t, err)
}

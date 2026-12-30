//go:build !windows

package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stalledRsync stands in for a transfer that makes no progress. It writes its
// pid to $RSYNC_PID and gives up by itself after a minute.
const stalledRsync = `#!/bin/sh
echo $$ > "$RSYNC_PID"
i=0; while [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done
`

// A SIGTERM that only rr gets, as from an agent or a timeout, also stops the
// transfer and frees the host (#373).
func TestStoppedTransfer_StopsRsyncAndFreesTheHost(t *testing.T) {
	RequireSSH(t)
	bin := buildRRBinary(t) // before HOME changes, or go build fills the new one
	observer := GetSSHConnection(t)
	home := setupParallelSSHHome(t)
	seedKnownHosts(t, home)

	dir := observer.Host.Dir
	t.Cleanup(func() {
		CleanupRemoteDir(t, observer, dir)
		CleanupRemoteDir(t, observer, dir+"-locks")
	})
	globalCfg := fmt.Sprintf("version: 1\nhosts:\n  h:\n    ssh: [%s]\n    dir: %s\n", parallelTestAlias, dir)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".rr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".rr", "config.yaml"), []byte(globalCfg), 0o644))
	project := TempSyncDirWithFiles(t, map[string]string{
		".rr.yaml": fmt.Sprintf("version: 1\nhost: h\nlock:\n  dir: %s-locks\ntasks:\n  both:\n    parallel: [one]\n  one:\n    run: 'true'\n", dir),
	})
	stubs := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stubs, "rsync"), []byte(stalledRsync), 0o755))

	for _, args := range [][]string{{"sync"}, {"pull", "a.txt"}, {"run", "true"}, {"run", "true", "--pretty"}, {"both"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			output := &lockedBuffer{}
			rr := exec.Command(bin, args...)
			rr.Dir = project
			rr.Env = append(os.Environ(), "HOME="+home, "RSYNC_PID="+pidFile,
				"PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"))
			rr.Stdout, rr.Stderr = output, output
			require.NoError(t, rr.Start())
			ended := make(chan error, 1)
			go func() { ended <- rr.Wait() }()

			var rsync int
			t.Cleanup(func() {
				_ = rr.Process.Kill()
				if rsync > 0 {
					_ = syscall.Kill(rsync, syscall.SIGKILL)
				}
			})
			require.Eventually(t, func() bool {
				pid, _ := os.ReadFile(pidFile)
				rsync, _ = strconv.Atoi(strings.TrimSpace(string(pid)))
				return rsync > 0
			}, 20*time.Second, 20*time.Millisecond, "rsync never started")

			require.NoError(t, rr.Process.Signal(syscall.SIGTERM))

			select {
			case <-ended:
			case <-time.After(20 * time.Second):
				t.Fatalf("rr didn't end: %s", output.String())
			}
			assert.Equal(t, 130, rr.ProcessState.ExitCode(), output.String())
			assert.ErrorIs(t, syscall.Kill(rsync, 0), syscall.ESRCH, "rsync outlived rr")
			_, _, held, err := observer.Client.Exec(fmt.Sprintf("test -d %s-locks/rr.lock", dir))
			require.NoError(t, err)
			assert.NotZero(t, held, "the host is still locked")
		})
	}
}

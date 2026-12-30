//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// signalingClient sends this process a SIGTERM twice, as GNU timeout does, when
// the first command that touches the lock runs.
type signalingClient struct {
	sshutil.SSHClient
	once sync.Once
}

func (c *signalingClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	if strings.Contains(cmd, "rr.lock") {
		c.once.Do(func() {
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
			time.Sleep(5 * time.Millisecond)
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM) // would end the test binary
			time.Sleep(100 * time.Millisecond)             // the signal is delivered while the command runs
		})
	}
	return c.SSHClient.Exec(cmd)
}

// A signal stops the run and leaves neither a lock nor a place in the queue,
// whether it comes while another run holds the lock or while taking a free one.
func TestAcquireSyncLock_Interrupted(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(map[bool]string{false: "lock is free", true: "lock is held"}[held], func(t *testing.T) {
			cfg := config.LockConfig{
				Enabled: true, Timeout: 20 * time.Second, Stale: 10 * time.Minute,
				Dir: filepath.Join(t.TempDir(), "locks"),
			}
			conn := host.NewLocalHostConnection("dev", config.Host{Local: true})
			if held {
				holder, err := lock.Acquire(conn, cfg, "other")
				require.NoError(t, err)
				defer holder.Release()
			}
			waiting := host.NewLocalHostConnection("dev", config.Host{Local: true})
			waiting.Client = &signalingClient{SSHClient: conn.Client}

			ctx, release := stopContext()
			defer release()
			_, err := acquireSyncLock(ctx, waiting, cfg, nil)

			require.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
			var left []string
			require.NoError(t, filepath.WalkDir(cfg.Dir, func(path string, entry os.DirEntry, err error) error {
				if err == nil && !entry.IsDir() {
					left = append(left, filepath.Base(path))
				}
				return err
			}))
			if held {
				assert.Equal(t, []string{"info.json"}, left)
			} else {
				assert.Empty(t, left)
			}
		})
	}
}

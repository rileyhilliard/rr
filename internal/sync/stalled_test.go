package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// hungClient never answers.
type hungClient struct{ sshutil.SSHClient }

func (hungClient) Exec(string) (stdout, stderr []byte, exitCode int, err error) { select {} }
func (hungClient) Close() error                                                 { return nil }

// A sync asks the host a few things itself. A host that hangs ends each of
// them, with an error that names it.
func TestHungHostEndsShortCommands(t *testing.T) {
	defer func(answer, remove time.Duration) { answerLimit, deleteLimit = answer, remove }(answerLimit, deleteLimit)
	answerLimit, deleteLimit = 20*time.Millisecond, 20*time.Millisecond

	for name, ask := range map[string]func(*host.Connection) error{
		"read the marker": func(c *host.Connection) error { _, err := MarkerStamp(c); return err },
		"read a directory's age": func(c *host.Connection) error {
			_, _, err := remoteDirMtime(c, "~/app/node_modules", "node_modules", "bun.lock")
			return err
		},
		"create the directory": ensureRemoteDir,
		"write the marker":     func(c *host.Connection) error { return writeSourceMarker(c, t.TempDir(), true, false) },
		"move a directory to the trash": func(c *host.Connection) error {
			return moveToTrash(c, "~/rr", "app", "old")
		},
		"list the directories": func(c *host.Connection) error { _, _, err := listRemoteDirs(c, "~/rr"); return err },
	} {
		t.Run(name, func(t *testing.T) {
			err := ask(&host.Connection{Name: "mini", Client: hungClient{}, Host: config.Host{Dir: "~/app"}})

			require.ErrorIs(t, err, sshutil.ErrNoAnswer)
			assert.True(t, errors.IsCode(err, errors.ErrSSH), "got %v", err)
			assert.Contains(t, err.Error(), "'mini' didn't answer")
		})
	}
}

// staleDirClient says every directory is old, and hangs at the first rm.
type staleDirClient struct{ hungClient }

func (c staleDirClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	if strings.Contains(cmd, "stat -c") {
		return []byte("1"), nil, 0, nil
	}
	return c.hungClient.Exec(cmd)
}

func TestHungHostEndsTheDeletionOfAStaleDirectory(t *testing.T) {
	defer func(old time.Duration) { deleteLimit = old }(deleteLimit)
	deleteLimit = 20 * time.Millisecond
	project := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(project, "bun.lock"), nil, 0o600))

	err := invalidateStaleDirectories(&host.Connection{Name: "mini", Client: staleDirClient{}, Host: config.Host{Dir: "~/app"}}, project,
		[]config.LockfileInvalidation{{Lockfile: "bun.lock", Dirs: []string{"node_modules"}}}, nil, false)

	require.ErrorIs(t, err, sshutil.ErrNoAnswer)
	assert.True(t, errors.IsCode(err, errors.ErrSSH), "got %v", err)
}

// rsync runs its own ssh, which has to notice by itself that the host is gone.
func TestBuildSSHCmd_ChecksThatTheHostIsStillThere(t *testing.T) {
	cmd := buildSSHCmd("mini")
	assert.Contains(t, cmd, "-o ServerAliveInterval=15")
	assert.Contains(t, cmd, "-o ServerAliveCountMax=4")
}

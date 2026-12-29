package sync

import (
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
	defer func(old time.Duration) { answerLimit = old }(answerLimit)
	answerLimit = 20 * time.Millisecond

	for name, ask := range map[string]func(*host.Connection) error{
		"read the marker": func(c *host.Connection) error { _, err := MarkerStamp(c); return err },
		"read a directory's age": func(c *host.Connection) error {
			_, _, err := remoteDirMtime(c, "~/app/node_modules", "node_modules", "bun.lock")
			return err
		},
		"create the directory": ensureRemoteDir,
	} {
		t.Run(name, func(t *testing.T) {
			err := ask(&host.Connection{Name: "mini", Client: hungClient{}, Host: config.Host{Dir: "~/app"}})

			require.ErrorIs(t, err, sshutil.ErrNoAnswer)
			assert.True(t, errors.IsCode(err, errors.ErrSSH), "got %v", err)
			assert.Contains(t, err.Error(), "'mini' didn't answer")
		})
	}
}

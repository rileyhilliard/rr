package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// syncProject is a project on disk and the remote directory it syncs to.
type syncProject struct {
	root      string // project root, holds .rr.yaml and root.txt
	docs      string // root/docs, holds docs.txt
	remoteDir string
	client    *sshutil.Client
}

// newSyncProject builds a project with root.txt and docs/docs.txt, points a
// host at a fresh remote directory on the SSH test server, and leaves the
// test's current directory at the project root. Skips without the server.
func newSyncProject(t *testing.T) syncProject {
	t.Helper()
	withStructuredOutput(t)
	home, client := withTestSSHHost(t)

	remoteDir := fmt.Sprintf("/tmp/rr-cli-sync-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _, _, _ = client.Exec("rm -rf " + util.ShellQuote(remoteDir)) })

	require.NoError(t, os.MkdirAll(filepath.Join(home, ".rr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".rr", "config.yaml"), []byte(fmt.Sprintf(`version: 1
hosts:
  box:
    ssh: [%s]
    dir: %s
`, repeatSSHAlias, remoteDir)), 0o644))

	root := inProject(t, "version: 1\nhosts: [box]\nlock:\n  enabled: false\n")
	docs := filepath.Join(root, "docs")
	require.NoError(t, os.Mkdir(docs, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "root.txt"), []byte("root"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(docs, "docs.txt"), []byte("docs"), 0o644))
	return syncProject{root: root, docs: docs, remoteDir: remoteDir, client: client}
}

// remoteHas reports whether path (relative to the remote project dir) exists.
func (p syncProject) remoteHas(t *testing.T, path string) bool {
	t.Helper()
	_, _, code, err := p.client.Exec("test -e " + util.ShellQuote(p.remoteDir+"/"+path))
	require.NoError(t, err)
	return code == 0
}

// syncFrom runs Sync with the current directory at dir and returns its events.
func syncFrom(t *testing.T, dir string, opts SyncOptions) []PhaseEvent {
	t.Helper()
	t.Chdir(dir)
	var err error
	stdout, stderr := runCaptured(t, func() { err = Sync(opts) })
	require.NoError(t, err)
	assert.Empty(t, stdout)
	return parseEvents(t, stderr)
}

// TestSync_SSHSendsProjectRoot runs rr sync against the SSH test server to
// check the directory it sends, which no unit test of the helper can show.
func TestSync_SSHSendsProjectRoot(t *testing.T) {
	t.Run("from a subdirectory the remote gets the whole project", func(t *testing.T) {
		p := newSyncProject(t)

		syncFrom(t, p.docs, SyncOptions{})

		assert.True(t, p.remoteHas(t, "root.txt"))
		assert.True(t, p.remoteHas(t, "docs/docs.txt"))
		assert.False(t, p.remoteHas(t, "docs.txt"), "docs/ must not become the remote root")
	})

	t.Run("a dry run from a subdirectory finds nothing to change after a sync", func(t *testing.T) {
		p := newSyncProject(t)
		syncFrom(t, p.root, SyncOptions{})

		events := syncFrom(t, p.docs, SyncOptions{DryRun: true})

		result := resultEvent(t, events)
		assert.Equal(t, true, result.Details["dry_run"])
		assert.Empty(t, result.Details["transfer"])
		assert.Empty(t, result.Details["delete"])
	})

	t.Run("an explicit working dir overrides the project root", func(t *testing.T) {
		p := newSyncProject(t)
		other := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(other, "other.txt"), []byte("other"), 0o644))

		syncFrom(t, p.docs, SyncOptions{WorkingDir: other})

		assert.True(t, p.remoteHas(t, "other.txt"))
		assert.False(t, p.remoteHas(t, "root.txt"))
		assert.False(t, p.remoteHas(t, "docs/docs.txt"))
	})
}

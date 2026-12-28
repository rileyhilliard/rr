package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/sync"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const idleLimit = 14 * 24 * time.Hour

// pruneHost is the test server with this project's synced directory in a
// parent of its own.
type pruneHost struct {
	*testing.T
	conn   *host.Connection
	parent string
}

func newPruneHost(t *testing.T) *pruneHost {
	t.Helper()
	conn := GetSSHConnection(t)
	require.NotEmpty(t, util.MachineID(), "without a machine ID rr can't tell its own directories, and removes none")
	parent := conn.Host.Dir + " prune"
	conn.Host.Dir = parent + "/" + config.ProjectName()
	h := &pruneHost{T: t, conn: conn, parent: parent}
	h.exec("mkdir -p " + util.ShellQuote(conn.Host.Dir))
	t.Cleanup(func() {
		quoted := util.ShellQuote(parent)
		_, _, _, _ = conn.Client.Exec("chmod -R u+rwx " + quoted + "; rm -rf " + quoted)
	})
	return h
}

func (h *pruneHost) exec(command string) {
	h.Helper()
	_, stderr, exitCode, err := h.conn.Client.Exec(command)
	require.NoError(h, err)
	require.Zero(h, exitCode, "%s: %s", command, stderr)
}

// addDir adds a directory synced from source that long ago by this machine.
// change adjusts the marker first.
func (h *pruneHost) addDir(name, source string, age time.Duration, change func(*sync.SourceMarker)) {
	h.Helper()
	hostname, err := os.Hostname()
	require.NoError(h, err)
	marker := sync.SourceMarker{
		SourcePath: source,
		Hostname:   hostname,
		MachineID:  util.MachineID(),
		SyncedAt:   time.Now().Add(-age),
	}
	if change != nil {
		change(&marker)
	}
	data, err := json.Marshal(marker)
	require.NoError(h, err)
	CreateRemoteFile(h.T, h.conn, h.parent+"/"+name+"/.rr-source", string(data))
}

// names lists what is in the parent, hidden entries included.
func (h *pruneHost) names() []string {
	h.Helper()
	stdout, _, _, err := h.conn.Client.Exec("ls -1A " + util.ShellQuote(h.parent))
	require.NoError(h, err)
	return strings.Split(strings.TrimSpace(string(stdout)), "\n")
}

// waitForEmptyTrash waits for the host to finish deleting. It asks over a new
// session, so it also shows that the delete outlives the one that started it.
func (h *pruneHost) waitForEmptyTrash() {
	h.Helper()
	require.EventuallyWithT(h, func(c *assert.CollectT) {
		stdout, _, _, err := h.conn.Client.Exec("ls -A " + util.ShellQuote(h.parent+"/.rr-trash"))
		assert.NoError(c, err)
		assert.Empty(c, strings.TrimSpace(string(stdout)))
	}, 30*time.Second, 100*time.Millisecond)
}

func allowPrune(m *sync.SourceMarker)  { allowed := true; m.AutoPrune = &allowed }
func rejectPrune(m *sync.SourceMarker) { allowed := false; m.AutoPrune = &allowed }

// reasons maps each directory's name to why it went.
func reasons(dirs []sync.PrunedDir) map[string]sync.PruneReason {
	got := map[string]sync.PruneReason{}
	for _, dir := range dirs {
		got[filepath.Base(dir.Dir)] = dir.Reason
	}
	return got
}

// project makes a local project directory with the given .rr.yaml.
func project(t *testing.T, content string) string {
	t.Helper()
	return TempSyncDirWithFiles(t, map[string]string{".rr.yaml": content})
}

func TestPruneSSH_RemovesWhatNothingNeeds(t *testing.T) {
	h := newPruneHost(t)
	gone := filepath.Join(t.TempDir(), "deleted")
	live := project(t, "version: 1\n")
	keeps := project(t, "version: 1\nsync:\n  prune_worktrees: false\n")
	month := 30 * 24 * time.Hour

	h.addDir("source gone", gone, 2*time.Hour, allowPrune)
	h.addDir("source-gone-old-rr", gone, 2*time.Hour, nil)
	h.addDir("source-gone-just-now", gone, time.Minute, allowPrune)
	h.addDir("source-gone-opted-out", gone, month, rejectPrune)
	h.addDir("source-gone-elsewhere", gone, month, func(m *sync.SourceMarker) { allowPrune(m); m.MachineID = "another" })
	h.addDir("it's idle", live, month, nil)
	h.addDir("in-use", live, time.Hour, allowPrune)
	h.addDir("idle-opted-out", keeps, month, allowPrune)
	h.exec("mkdir " + util.ShellQuote(h.parent+"/not-ours"))
	h.addDir(config.ProjectName(), live, month, allowPrune)

	automatic := sync.PruneOptions{IdleAfter: idleLimit}
	want := map[string]sync.PruneReason{"source gone": sync.PruneSourceGone, "it's idle": sync.PruneIdle}
	before := h.names()

	preview, err := sync.Prune(h.conn, live, sync.PruneOptions{IdleAfter: idleLimit, DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, want, reasons(preview))
	assert.Equal(t, before, h.names(), "a dry run changes nothing")

	pruned, err := sync.Prune(h.conn, live, automatic)
	require.NoError(t, err)
	assert.Equal(t, want, reasons(pruned))
	h.waitForEmptyTrash()

	pruned, err = sync.Prune(h.conn, live, sync.PruneOptions{Requested: true})
	require.NoError(t, err)
	assert.Equal(t, map[string]sync.PruneReason{"source-gone-old-rr": sync.PruneSourceGone}, reasons(pruned))
	h.waitForEmptyTrash()

	assert.ElementsMatch(t, []string{
		".rr-trash", config.ProjectName(), "not-ours", "in-use", "idle-opted-out",
		"source-gone-just-now", "source-gone-opted-out", "source-gone-elsewhere",
	}, h.names())
}

func TestPruneSSH_DeletesBigAndReadOnlyTrees(t *testing.T) {
	h := newPruneHost(t)
	gone := filepath.Join(t.TempDir(), "deleted")
	h.addDir("many files", gone, 2*time.Hour, allowPrune)
	h.addDir("read-only", gone, 2*time.Hour, allowPrune)
	h.exec("cd " + util.ShellQuote(h.parent) + ` &&
mkdir "many files/node_modules" && cd "many files/node_modules" && seq 1 2000 | xargs touch && cd ../.. &&
mkdir -p read-only/mod/pkg && touch read-only/mod/pkg/file && chmod -R a-w read-only`)

	pruned, err := sync.Prune(h.conn, t.TempDir(), sync.PruneOptions{})
	require.NoError(t, err)
	assert.Len(t, pruned, 2)
	assert.ElementsMatch(t, []string{".rr-trash", config.ProjectName()}, h.names(), "both are out of the way at once")
	h.waitForEmptyTrash()
}

func TestSyncSSH_PrunesAfterwards(t *testing.T) {
	h := newPruneHost(t)
	RequireRemoteRsync(t, h.conn)
	localDir := TempSyncDirWithFiles(t, map[string]string{"file.txt": "x"})
	gone := filepath.Join(t.TempDir(), "deleted")
	h.addDir("orphan", gone, 2*time.Hour, allowPrune)
	stuck := fmt.Sprintf("stuck-%d.1", time.Now().Add(-48*time.Hour).Unix())

	syncWith := func(prune bool) (pruned []sync.PrunedDir, warnings []sync.SyncWarning) {
		t.Helper()
		err := sync.SyncWithOptions(h.conn, localDir, config.SyncConfig{PruneWorktrees: &prune}, nil, &sync.SyncOptions{
			PruneIdleAfter: idleLimit,
			Pruned:         func(p sync.PrunedDir) { pruned = append(pruned, p) },
			Warn:           func(w sync.SyncWarning) { warnings = append(warnings, w) },
		})
		require.NoError(t, err)
		return pruned, warnings
	}
	recordedChoice := func() any {
		t.Helper()
		stamp, err := sync.MarkerStamp(h.conn)
		require.NoError(t, err)
		var marker map[string]any
		require.NoError(t, json.Unmarshal([]byte(stamp), &marker))
		return marker["auto_prune"]
	}

	pruned, warnings := syncWith(false)
	assert.Empty(t, pruned)
	assert.Empty(t, warnings)
	assert.Equal(t, false, recordedChoice())
	assert.Contains(t, h.names(), "orphan")

	h.exec("mkdir -p " + util.ShellQuote(h.parent+"/.rr-trash/"+stuck))
	pruned, warnings = syncWith(true)
	assert.Equal(t, map[string]sync.PruneReason{"orphan": sync.PruneSourceGone}, reasons(pruned))
	assert.Equal(t, true, recordedChoice())
	require.Len(t, warnings, 1, "a failed cleanup is a warning, never a failed sync")
	assert.Equal(t, "prune_failed", warnings[0].Code)
	assert.Contains(t, warnings[0].Message, stuck)
	h.waitForEmptyTrash()

	pruned, warnings = syncWith(true)
	assert.Empty(t, pruned)
	assert.Empty(t, warnings)
	assert.FileExists(t, filepath.Join(localDir, "file.txt"))
	assert.True(t, RemoteFileExists(t, h.conn, h.conn.Host.Dir+"/file.txt"))
}

// The whole command: hosts and the idle limit from the config, JSON out.
func TestPruneCommandSSH(t *testing.T) {
	RequireSSH(t)
	bin := buildRRBinary(t)
	h := newPruneHost(t)
	home := setupParallelSSHHome(t)
	seedKnownHosts(t, home)
	projectDir := project(t, "version: 1\nhost: h\n")
	h.exec("mkdir " + util.ShellQuote(h.parent+"/"+filepath.Base(projectDir)))
	h.addDir("orphan", filepath.Join(t.TempDir(), "deleted"), 2*time.Hour, nil)
	h.addDir("idle", projectDir, 4*24*time.Hour, nil)

	runPrune := func(idleDays int, args ...string) map[string]sync.PruneReason {
		t.Helper()
		globalCfg := fmt.Sprintf("version: 1\ndefaults:\n  prune_idle_days: %d\nhosts:\n  h:\n    ssh: [%s]\n    dir: %q\n",
			idleDays, parallelTestAlias, h.parent+"/${PROJECT}")
		require.NoError(t, os.MkdirAll(filepath.Join(home, ".rr"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(home, ".rr", "config.yaml"), []byte(globalCfg), 0o644))
		stdout, stderr, code := runRRBinary(t, bin, projectDir, home, append([]string{"prune"}, args...)...)
		require.Zero(t, code, stderr)
		var envelope struct {
			Data struct {
				Hosts []struct {
					Status  string           `json:"status"`
					Removed []sync.PrunedDir `json:"removed"`
				} `json:"hosts"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &envelope), stdout)
		require.Len(t, envelope.Data.Hosts, 1)
		return reasons(envelope.Data.Hosts[0].Removed)
	}

	both := map[string]sync.PruneReason{"orphan": sync.PruneSourceGone, "idle": sync.PruneIdle}
	assert.Equal(t, both, runPrune(3, "--dry-run"))
	assert.Equal(t, map[string]sync.PruneReason{"orphan": sync.PruneSourceGone}, runPrune(0))
	h.waitForEmptyTrash()
	assert.Equal(t, map[string]sync.PruneReason{"idle": sync.PruneIdle}, runPrune(3))
	h.waitForEmptyTrash()
}

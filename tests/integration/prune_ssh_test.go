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
	"github.com/rileyhilliard/rr/internal/lock"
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
		RemoteDir:  name,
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

// trash is the name of the trash directory of the user on the host.
func (h *pruneHost) trash() string {
	h.Helper()
	stdout, _, _, err := h.conn.Client.Exec("id -u")
	require.NoError(h, err)
	return ".rr-trash-" + strings.TrimSpace(string(stdout))
}

// waitForEmptyTrash waits for the host to finish deleting. It asks over a new
// session, so it also shows that the delete outlives the one that started it.
func (h *pruneHost) waitForEmptyTrash() {
	h.Helper()
	trash := h.trash()
	require.EventuallyWithT(h, func(c *assert.CollectT) {
		stdout, _, _, err := h.conn.Client.Exec("ls -A " + util.ShellQuote(h.parent+"/"+trash))
		assert.NoError(c, err)
		assert.Empty(c, strings.TrimSpace(string(stdout)))
	}, 30*time.Second, 100*time.Millisecond)
}

func allowPrune(m *sync.SourceMarker)  { allowed := true; m.AutoPrune = &allowed }
func rejectPrune(m *sync.SourceMarker) { allowed := false; m.AutoPrune = &allowed }

// olderRR drops what an rr from before automatic cleanup didn't write.
func olderRR(m *sync.SourceMarker) { m.AutoPrune, m.RemoteDir = nil, "" }

// reasons maps each directory's name to why it went.
func reasons(dirs []sync.PrunedDir) map[string]sync.PruneReason {
	got := map[string]sync.PruneReason{}
	for _, dir := range dirs {
		got[filepath.Base(dir.Dir)] = dir.Reason
	}
	return got
}

// deletedProject is the path of a project that was deleted from a folder with
// others in it.
func deletedProject(t *testing.T) string {
	t.Helper()
	return filepath.Join(filepath.Dir(project(t, "version: 1\n")), "deleted", "app")
}

// project makes a local project directory with the given .rr.yaml.
func project(t *testing.T, content string) string {
	t.Helper()
	return TempSyncDirWithFiles(t, map[string]string{".rr.yaml": content})
}

func TestPruneSSH_RemovesWhatNothingNeeds(t *testing.T) {
	h := newPruneHost(t)
	gone := deletedProject(t)
	live := project(t, "version: 1\n")
	keeps := project(t, "version: 1\nsync:\n  prune_worktrees: false\n")
	month := 30 * 24 * time.Hour

	h.addDir("source gone", gone, 2*time.Hour, allowPrune)
	h.addDir("source-gone-old-rr", gone, 2*time.Hour, olderRR)
	h.addDir("source-gone-just-now", gone, time.Minute, allowPrune)
	h.addDir("source-gone-opted-out", gone, month, rejectPrune)
	h.addDir("source-gone-elsewhere", gone, month, func(m *sync.SourceMarker) { allowPrune(m); m.MachineID = "another" })
	h.addDir("it's idle", live, month, allowPrune)
	h.exec("cd " + util.ShellQuote(h.parent) + ` && cp -R "it's idle" idle-copy`)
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
		h.trash(), config.ProjectName(), "not-ours", "in-use", "idle-opted-out", "idle-copy",
		"source-gone-just-now", "source-gone-opted-out", "source-gone-elsewhere",
	}, h.names())
}

func TestPruneSSH_DeletesBigAndReadOnlyTrees(t *testing.T) {
	h := newPruneHost(t)
	gone := deletedProject(t)
	h.addDir("many files", gone, 2*time.Hour, allowPrune)
	h.addDir("read-only", gone, 2*time.Hour, allowPrune)
	h.exec("cd " + util.ShellQuote(h.parent) + ` &&
mkdir "many files/node_modules" && cd "many files/node_modules" && seq 1 2000 | xargs touch && cd ../.. &&
mkdir -p read-only/mod/pkg && touch read-only/mod/pkg/file && chmod -R a-w read-only`)

	pruned, err := sync.Prune(h.conn, t.TempDir(), sync.PruneOptions{})
	require.NoError(t, err)
	assert.Len(t, pruned, 2)
	assert.ElementsMatch(t, []string{h.trash(), config.ProjectName()}, h.names(), "both are out of the way at once")
	h.waitForEmptyTrash()
}

func TestSyncSSH_PrunesAfterwards(t *testing.T) {
	h := newPruneHost(t)
	RequireRemoteRsync(t, h.conn)
	localDir := TempSyncDirWithFiles(t, map[string]string{"file.txt": "x"})
	gone := deletedProject(t)
	h.addDir("orphan", gone, 2*time.Hour, allowPrune)
	h.addDir("unused", project(t, "version: 1\n"), 15*24*time.Hour, allowPrune)
	stuck := fmt.Sprintf("stuck-%d.1", time.Now().Add(-48*time.Hour).Unix())

	syncWith := func(prune bool) (pruned []sync.PrunedDir, warnings []sync.SyncWarning) {
		t.Helper()
		err := sync.SyncWithOptions(t.Context(), h.conn, localDir, config.SyncConfig{PruneWorktrees: &prune}, nil, &sync.SyncOptions{
			GuardRemoval:   func(_, script string, _ int) string { return script },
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

	h.exec("mkdir -p " + util.ShellQuote(h.parent+"/"+h.trash()+"/"+stuck))
	pruned, warnings = syncWith(true)
	assert.Equal(t, map[string]sync.PruneReason{"orphan": sync.PruneSourceGone, "unused": sync.PruneIdle}, reasons(pruned))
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

// pruneCommand runs the built rr prune in a project of its own against h.
type pruneCommand struct {
	*pruneHost
	bin, home, projectDir, lockDir string
}

// prunedHost is one host in rr prune's JSON.
type prunedHost struct {
	Host    string           `json:"host"`
	Status  string           `json:"status"`
	Reason  string           `json:"reason"`
	Removed []sync.PrunedDir `json:"removed"`
}

// pruneReport is rr prune's JSON, which has the error too.
type pruneReport struct {
	Success bool `json:"success"`
	Data    struct {
		Hosts []prunedHost `json:"hosts"`
	} `json:"data"`
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// newPruneCommand sets up a project whose .rr.yaml has hosts and its own lock
// dir. The server is the host "h"; "down" doesn't exist.
func newPruneCommand(t *testing.T, hosts string) *pruneCommand {
	t.Helper()
	RequireSSH(t)
	// Built first, because the setup points HOME at a temp dir.
	bin := buildRRBinary(t)
	h := newPruneHost(t)
	home := setupParallelSSHHome(t)
	lockDir := h.parent + "/.locks"
	projectDir := project(t, fmt.Sprintf("version: 1\nhosts: %s\nlock:\n  dir: %q\n", hosts, lockDir))
	h.exec("mkdir " + util.ShellQuote(h.parent+"/"+filepath.Base(projectDir)))
	return &pruneCommand{pruneHost: h, bin: bin, home: home, projectDir: projectDir, lockDir: lockDir}
}

// writeGlobalConfig sets the hosts and the idle limit.
func (c *pruneCommand) writeGlobalConfig(idleDays int) {
	c.Helper()
	globalCfg := fmt.Sprintf("version: 1\ndefaults:\n  prune_idle_days: %d\nhosts:\n"+
		"  h:\n    ssh: [%s]\n    dir: %q\n  down:\n    ssh: [rr-test-unreachable.invalid]\n    dir: ~/rr/${PROJECT}\n",
		idleDays, parallelTestAlias, c.parent+"/${PROJECT}")
	require.NoError(c, os.MkdirAll(filepath.Join(c.home, ".rr"), 0o755))
	require.NoError(c, os.WriteFile(filepath.Join(c.home, ".rr", "config.yaml"), []byte(globalCfg), 0o644))
}

func (c *pruneCommand) run(idleDays int, args ...string) (report pruneReport, exitCode int) {
	c.Helper()
	c.writeGlobalConfig(idleDays)
	// Reading the server's host key first would take a connection that never
	// logs in, and sshd shuts out an address that makes a few of those.
	args = append([]string{"prune", "--no-strict-host-key-checking"}, args...)
	stdout, stderr, exitCode := runRRBinary(c.T, c.bin, c.projectDir, c.home, args...)
	require.NoError(c, json.Unmarshal([]byte(stdout), &report), stdout+stderr)
	assert.Empty(c, stderr)
	assert.Equal(c, exitCode == 0, report.Success)
	return report, exitCode
}

// A sync cleans up only while its run holds the host's lock, however it was
// started (#374).
func TestSyncCommandsSSH_PruneOnlyWithTheLock(t *testing.T) {
	for _, locking := range []bool{false, true} {
		for _, args := range [][]string{{"sync"}, {"run", "true"}, {"both"}} {
			t.Run(fmt.Sprintf("%s/locking=%t", args[0], locking), func(t *testing.T) {
				c := newPruneCommand(t, "[h]")
				RequireRemoteRsync(t, c.conn)
				c.writeGlobalConfig(14)
				require.NoError(t, os.WriteFile(filepath.Join(c.projectDir, ".rr.yaml"), []byte(fmt.Sprintf(
					"version: 1\nhosts: [h]\nlock:\n  enabled: %t\n  dir: %q\ntasks:\n  both:\n    parallel: [one]\n  one:\n    run: 'true'\n",
					locking, c.lockDir)), 0o644))
				c.addDir("orphan", deletedProject(t), 2*time.Hour, allowPrune)

				_, stderr, exitCode := runRRBinary(t, c.bin, c.projectDir, c.home,
					append([]string{"--no-strict-host-key-checking"}, args...)...)

				require.Zero(t, exitCode, stderr)
				if locking {
					assert.NotContains(t, c.names(), "orphan")
					c.waitForEmptyTrash()
				} else {
					assert.Contains(t, c.names(), "orphan")
				}
			})
		}
	}
}

// The whole command: hosts and the idle limit from the config, JSON out.
func TestPruneCommandSSH(t *testing.T) {
	c := newPruneCommand(t, "[h]")
	c.addDir("orphan", deletedProject(t), 2*time.Hour, olderRR)
	c.addDir("idle", c.projectDir, 4*24*time.Hour, olderRR)

	pruned := func(idleDays int, args ...string) map[string]sync.PruneReason {
		t.Helper()
		report, exitCode := c.run(idleDays, args...)
		require.Zero(t, exitCode, report.Error)
		require.Len(t, report.Data.Hosts, 1)
		return reasons(report.Data.Hosts[0].Removed)
	}

	both := map[string]sync.PruneReason{"orphan": sync.PruneSourceGone, "idle": sync.PruneIdle}
	assert.Equal(t, both, pruned(3, "--dry-run"))
	assert.Equal(t, map[string]sync.PruneReason{"orphan": sync.PruneSourceGone}, pruned(0))
	c.waitForEmptyTrash()
	assert.Equal(t, map[string]sync.PruneReason{"idle": sync.PruneIdle}, pruned(3))
	c.waitForEmptyTrash()
	assert.False(t, RemoteDirExists(t, c.conn, c.lockDir+"/rr.lock"), "the lock was given back")
}

// rr exec doesn't sync, so nothing else tells other projects' cleanup that the
// directory is in use.
func TestExecSSH_CountsAsUsingTheDirectory(t *testing.T) {
	c := newPruneCommand(t, "[h]")
	name := filepath.Base(c.projectDir)
	c.addDir(name, c.projectDir, 20*24*time.Hour, allowPrune)
	pruneFromElsewhere := func() map[string]sync.PruneReason {
		t.Helper()
		pruned, err := sync.Prune(c.conn, t.TempDir(), sync.PruneOptions{IdleAfter: idleLimit, DryRun: true})
		require.NoError(t, err)
		return reasons(pruned)
	}
	require.Equal(t, map[string]sync.PruneReason{name: sync.PruneIdle}, pruneFromElsewhere())
	c.run(3, "--dry-run") // writes the global config

	_, stderr, exitCode := runRRBinary(t, c.bin, c.projectDir, c.home, "exec", "--no-strict-host-key-checking", "true")
	require.Zero(t, exitCode, stderr)

	assert.Empty(t, pruneFromElsewhere())
}

func TestPruneCommandSSH_BusyHost(t *testing.T) {
	run := func(t *testing.T, hosts string) (outcomes []prunedHost, errorCode, message string) {
		t.Helper()
		c := newPruneCommand(t, hosts)
		c.addDir("orphan", deletedProject(t), 2*time.Hour, nil)
		held, err := lock.TryAcquire(c.conn, config.LockConfig{Enabled: true, Stale: time.Minute, Dir: c.lockDir}, "make test")
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, held.Release()) })

		report, exitCode := c.run(3)
		assert.Equal(t, 1, exitCode)
		assert.Contains(t, c.names(), "orphan")
		return report.Data.Hosts, report.Error.Code, report.Error.Message
	}

	t.Run("is reported with its holder", func(t *testing.T) {
		outcomes, code, message := run(t, "[h]")
		require.Len(t, outcomes, 1)
		assert.Equal(t, "busy", outcomes[0].Status)
		assert.Contains(t, outcomes[0].Reason, "'make test' held by ")
		assert.Equal(t, "LOCK_HELD", code)
		assert.Contains(t, message, "another run is using it: h")
	})

	t.Run("doesn't keep the other hosts from their turn", func(t *testing.T) {
		outcomes, code, message := run(t, "[h, down]")
		require.Len(t, outcomes, 2)
		assert.Equal(t, []string{"busy", "failed"}, []string{outcomes[0].Status, outcomes[1].Status})
		assert.Equal(t, "RSYNC_FAILED", code)
		assert.Contains(t, message, "down")
		assert.Contains(t, message, "using it: h")
	})
}

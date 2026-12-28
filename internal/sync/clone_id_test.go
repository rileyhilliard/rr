package sync

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noPlatformID is util.MachineID() in a container without /etc/machine-id.
const noPlatformID = ""

// isolateGit gives git a temp HOME and an identity, so the developer's config
// (signing, hooks) stays out of the clones a test creates.
func isolateGit(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	for key, value := range map[string]string{
		"HOME": home, "USERPROFILE": home, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "rr test", "GIT_AUTHOR_EMAIL": "rr@example.com",
		"GIT_COMMITTER_NAME": "rr test", "GIT_COMMITTER_EMAIL": "rr@example.com",
	} {
		t.Setenv(key, value)
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
}

// newClone creates a git repo named myapp with one commit. Call isolateGit first.
func newClone(t *testing.T) string {
	t.Helper()
	clone := filepath.Join(t.TempDir(), "myapp")
	require.NoError(t, os.Mkdir(clone, 0o755))
	runGit(t, clone, "init", "-q")
	runGit(t, clone, "commit", "-q", "--allow-empty", "-m", "init")
	return clone
}

func addWorktree(t *testing.T, clone, name string) string {
	t.Helper()
	worktree := filepath.Join(filepath.Dir(clone), name)
	runGit(t, clone, "worktree", "add", "-q", "-b", name, worktree)
	return worktree
}

// markerFrom is the marker a sync of localDir leaves on the remote, when it
// runs in a container with the given hostname and no platform ID.
func markerFrom(localDir, hostname string) SourceMarker {
	return buildSourceMarker(localDir, machineFor(hostname, noPlatformID, localDir))
}

// staleFrom lists what a prune of clone would remove, when it runs in a
// container with the given hostname and no platform ID. remote holds the
// marker of each directory beside the project's.
func staleFrom(t *testing.T, clone, hostname string, remote map[string]SourceMarker) []string {
	t.Helper()
	live, ok := config.ListWorktreeNames(clone)
	require.True(t, ok)
	var dirs []syncedDir
	for name := range remote {
		marker := remote[name]
		dirs = append(dirs, syncedDir{name: name, marker: &marker})
	}

	garbage := findGarbage("/root/rr", dirs, cleanupRules{
		currentDir:    "myapp",
		project:       "myapp",
		liveWorktrees: live,
		self:          machineFor(hostname, noPlatformID, clone),
		now:           time.Now().Add(24 * time.Hour),
		idleAfter:     time.Hour,
		local:         diskTree{},
	})
	var stale []string
	for _, dir := range garbage {
		assert.Equal(t, PruneWorktreeGone, dir.Reason)
		stale = append(stale, dir.Dir)
	}
	return stale
}

func TestPruneWithoutPlatformID_RestartedContainerPrunesItsRemovedWorktree(t *testing.T) {
	isolateGit(t)
	clone := newClone(t)
	live := addWorktree(t, clone, "live")
	gone := addWorktree(t, clone, "gone")
	remote := map[string]SourceMarker{
		"myapp@live": markerFrom(live, "pod-1"),
		"myapp@gone": markerFrom(gone, "pod-1"),
	}
	runGit(t, clone, "worktree", "remove", gone)

	assert.Equal(t, []string{"/root/rr/myapp@gone"}, staleFrom(t, clone, "pod-2", remote), "from the main checkout")
	assert.Equal(t, []string{"/root/rr/myapp@gone"}, staleFrom(t, live, "pod-2", remote), "from another worktree")
}

// Two containers with a clone each and one home directory. Neither clone lists
// the other's worktrees, so pruning them would delete live copies.
func TestPruneWithoutPlatformID_ClonesSharingAHomeKeepEachOthersDirs(t *testing.T) {
	isolateGit(t)
	cloneA, cloneB := newClone(t), newClone(t)
	remote := map[string]SourceMarker{
		"myapp@a": markerFrom(addWorktree(t, cloneA, "a"), "pod-a"),
		"myapp@b": markerFrom(addWorktree(t, cloneB, "b"), "pod-b"),
	}

	assert.Empty(t, staleFrom(t, cloneA, "pod-a", remote))
	assert.Empty(t, staleFrom(t, cloneB, "pod-b", remote))
}

func TestPruneWithoutPlatformID_SameHostnameStillPrunes(t *testing.T) {
	isolateGit(t)
	clone := newClone(t)
	gone := addWorktree(t, clone, "gone")
	remote := map[string]SourceMarker{"myapp@gone": markerFrom(gone, "devbox")}
	runGit(t, clone, "worktree", "remove", gone)

	t.Run("with a new home directory", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		assert.Equal(t, []string{"/root/rr/myapp@gone"}, staleFrom(t, clone, "devbox", remote))
	})
	t.Run("from a new clone", func(t *testing.T) {
		assert.Equal(t, []string{"/root/rr/myapp@gone"}, staleFrom(t, newClone(t), "devbox", remote))
	})
}

func TestSyncedBy(t *testing.T) {
	tests := []struct {
		name   string
		marker SourceMarker
		self   machine
		want   bool
	}{
		{
			name:   "different platform IDs win over a matching clone ID",
			marker: SourceMarker{Hostname: "h", MachineID: "m1", CloneID: "c1"},
			self:   machine{Hostname: "h", ID: "m2", CloneID: "c1"},
			want:   false,
		},
		{
			name:   "matching platform IDs win over different clone IDs",
			marker: SourceMarker{Hostname: "h1", MachineID: "m1", CloneID: "c1"},
			self:   machine{Hostname: "h2", ID: "m1", CloneID: "c2"},
			want:   true,
		},
		{
			name:   "different clone IDs fall back to the hostname",
			marker: SourceMarker{Hostname: "h", CloneID: "c1"},
			self:   machine{Hostname: "h", CloneID: "c2"},
			want:   true,
		},
		{
			name:   "an old marker from another hostname",
			marker: SourceMarker{Hostname: "h1"},
			self:   machine{Hostname: "h2", CloneID: "c1"},
			want:   false,
		},
		{
			name:   "an old marker from this hostname",
			marker: SourceMarker{Hostname: "h"},
			self:   machine{Hostname: "h", CloneID: "c1"},
			want:   true,
		},
		{
			name:   "no IDs on either side, different hostnames",
			marker: SourceMarker{Hostname: "h1"},
			self:   machine{Hostname: "h2"},
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.marker.syncedBy(tt.self))
		})
	}
}

func TestSourceMarker_CloneIDOnlyWithoutPlatformID(t *testing.T) {
	isolateGit(t)
	clone := newClone(t)
	tests := []struct {
		name       string
		localDir   string
		platformID string
		wantKey    bool
	}{
		{name: "a clone without a platform ID", localDir: clone, platformID: noPlatformID, wantKey: true},
		{name: "a clone with a platform ID", localDir: clone, platformID: "m1", wantKey: false},
		{name: "outside git", localDir: t.TempDir(), platformID: noPlatformID, wantKey: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(buildSourceMarker(tt.localDir, machineFor("h", tt.platformID, tt.localDir)))
			require.NoError(t, err)
			if tt.wantKey {
				assert.Regexp(t, `"clone_id":"[0-9a-f]{32}"`, string(data))
			} else {
				assert.NotContains(t, string(data), "clone_id")
			}
		})
	}
}

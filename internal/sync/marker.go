package sync

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
)

// sourceMarkerFile is written to the remote sync root after every sync,
// recording where the tree came from. rsync protects it via a filter rule
// in BuildArgs so --delete never removes it.
const sourceMarkerFile = ".rr-source"

// cloneIDFile holds the clone ID, inside the clone's git common dir.
const cloneIDFile = "rr-clone-id"

// SourceMarker records the provenance of a remote sync directory.
type SourceMarker struct {
	SourcePath string    `json:"source_path"`
	Hostname   string    `json:"hostname"`
	MachineID  string    `json:"machine_id,omitempty"`
	CloneID    string    `json:"clone_id,omitempty"`
	Branch     string    `json:"branch,omitempty"`
	Head       string    `json:"head,omitempty"`
	Worktree   string    `json:"worktree,omitempty"`
	SyncedAt   time.Time `json:"synced_at"`
}

// SyncWarning is a non-fatal condition surfaced during sync.
type SyncWarning struct {
	Code    string                 // e.g. "source_mismatch"
	Message string                 // human-readable
	Details map[string]interface{} // structured payload for phase events
}

// SyncOptions carries optional sync behavior.
type SyncOptions struct {
	// DryRun previews the sync without changing the remote tree: rsync runs
	// with --dry-run, stale directories are reported through Invalidated but
	// not deleted, and the provenance marker and worktree pruning are
	// skipped. The remote sync dir is still created if missing, since rsync
	// needs it to exist.
	DryRun bool
	// Invalidated is called for each stale remote directory removed by
	// lockfile invalidation before rsync runs (nil to ignore).
	Invalidated InvalidationNotifyFunc
	// Warn receives non-fatal warnings (nil to ignore).
	Warn func(SyncWarning)
	// Pruned receives each stale per-worktree remote directory removed after
	// a sync (nil to ignore). See PruneStaleWorktrees.
	Pruned func(remoteDir string)
}

// machine identifies the machine running rr, for comparing against markers.
type machine struct {
	Hostname string
	ID       string // util.MachineID(); "" when the platform has none
	CloneID  string // the synced clone's ID; only set when ID is ""
}

// localMachine describes the machine running rr, syncing localDir.
func localMachine(localDir string) machine {
	hostname, _ := os.Hostname()
	return machineFor(hostname, util.MachineID(), localDir)
}

// machineFor describes a machine syncing localDir. Without a platform ID,
// as in most slim containers, the clone gets one: a recreated container
// usually has a new hostname, while the clone's volume stays.
func machineFor(hostname, platformID, localDir string) machine {
	m := machine{Hostname: hostname, ID: platformID}
	if platformID == "" {
		m.CloneID = cloneID(localDir)
	}
	return m
}

// cloneID returns the random ID of the git clone holding localDir, creating it
// on first use, or "" outside git or when it can't be saved. It's in the common
// dir because pruning judges a directory by the clone's worktree list, which
// every worktree of the clone shares and no other clone does.
func cloneID(localDir string) string {
	commonDir := config.GitCommonDir(localDir)
	if commonDir == "" {
		return ""
	}
	return util.SavedID(filepath.Join(commonDir, cloneIDFile))
}

// syncedBy reports whether the marker was written from machine m. The
// machine ID decides when both sides have one, since macOS renames the
// hostname per network. Without that, a matching clone ID is proof enough, and
// anything else (markers from older rr versions, another clone) falls back to
// the hostname.
func (s SourceMarker) syncedBy(m machine) bool {
	if s.MachineID != "" && m.ID != "" {
		return s.MachineID == m.ID
	}
	if s.CloneID != "" && s.CloneID == m.CloneID {
		return true
	}
	return s.Hostname == m.Hostname
}

// markerRemotePath returns the remote path of the provenance marker.
func markerRemotePath(conn *host.Connection) string {
	remoteDir := strings.TrimSuffix(config.ExpandRemote(conn.Host.Dir), "/")
	return remoteDir + "/" + sourceMarkerFile
}

// checkSourceMarker warns when the remote dir was last synced from a
// different local tree or machine - the observable version of what used to
// be a silent clobber.
func checkSourceMarker(conn *host.Connection, localDir string, opts *SyncOptions) {
	if opts == nil || opts.Warn == nil || conn == nil || conn.Client == nil {
		return
	}

	catCmd := fmt.Sprintf("cat %s 2>/dev/null", util.ShellQuotePreserveTilde(markerRemotePath(conn)))
	stdout, _, exitCode, err := conn.Client.Exec(catCmd)
	if err != nil || exitCode != 0 {
		return // no marker (first sync or old rr) - nothing to compare
	}

	var prev SourceMarker
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(stdout))), &prev); err != nil {
		return
	}

	current := filepath.Clean(localDir)
	if filepath.Clean(prev.SourcePath) == current && prev.syncedBy(localMachine(localDir)) {
		return
	}

	prevDesc := prev.SourcePath
	if prev.Worktree != "" {
		prevDesc = fmt.Sprintf("worktree %s (%s)", prev.Worktree, prev.SourcePath)
	}
	if prev.Branch != "" {
		prevDesc += fmt.Sprintf(" on branch %s", prev.Branch)
	}

	remoteDir := config.ExpandRemote(conn.Host.Dir)
	opts.Warn(SyncWarning{
		Code: "source_mismatch",
		Message: fmt.Sprintf("remote %s was last synced from %s; now syncing from %s - the previous tree's changes there will be replaced",
			remoteDir, prevDesc, current),
		Details: map[string]interface{}{
			"code":              "source_mismatch",
			"remote_dir":        remoteDir,
			"previous_source":   prev.SourcePath,
			"previous_branch":   prev.Branch,
			"previous_worktree": prev.Worktree,
			"previous_hostname": prev.Hostname,
			"current_source":    current,
		},
	})
}

// writeSourceMarker records this sync's provenance on the remote.
// Best-effort: failures never fail the sync.
func writeSourceMarker(conn *host.Connection, localDir string) {
	if conn == nil || conn.Client == nil {
		return
	}

	marker := buildSourceMarker(localDir, localMachine(localDir))
	data, err := json.Marshal(marker)
	if err != nil {
		return
	}

	writeCmd := fmt.Sprintf("cat > %s << 'RRSOURCE'\n%s\nRRSOURCE",
		util.ShellQuotePreserveTilde(markerRemotePath(conn)), string(data))
	_, _, _, _ = conn.Client.Exec(writeCmd)
}

// buildSourceMarker gathers local provenance (path, machine, git state).
func buildSourceMarker(localDir string, self machine) SourceMarker {
	marker := SourceMarker{
		SourcePath: filepath.Clean(localDir),
		Hostname:   self.Hostname,
		MachineID:  self.ID,
		CloneID:    self.CloneID,
		SyncedAt:   time.Now(),
	}

	if wt := config.DetectWorktree(); wt.IsLinked {
		marker.Worktree = wt.Name
	}

	// Branch and HEAD are best-effort context
	if out, err := exec.Command("git", "-C", localDir, "rev-parse", "--abbrev-ref", "HEAD").Output(); err == nil {
		marker.Branch = strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("git", "-C", localDir, "rev-parse", "HEAD").Output(); err == nil {
		marker.Head = strings.TrimSpace(string(out))
	}

	return marker
}

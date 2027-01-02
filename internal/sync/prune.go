package sync

import (
	stderrors "errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

// Every project and every linked worktree ("<repo>@<worktree>") syncs to its
// own directory on a host, each with its own preserved node_modules and .venv.
// Nothing on the host notices when the local side goes away, so a machine that
// churns through worktrees fills the host's disk. A prune pass lists the
// directories beside the project's own, asks cleanup.go which ones nothing
// needs, and hands those to trash.go.

// PruneReason says why a remote directory is no longer needed.
type PruneReason string

const (
	// PruneWorktreeGone is a "<repo>@<worktree>" directory of this project
	// whose worktree git no longer lists.
	PruneWorktreeGone PruneReason = "worktree_gone"
	// PruneSourceGone is a directory synced from this machine, from a local
	// directory that no longer exists.
	PruneSourceGone PruneReason = "source_gone"
	// PruneIdle is a directory synced from this machine and not synced again
	// for longer than PruneOptions.IdleAfter.
	PruneIdle PruneReason = "idle"
)

// PrunedDir is a remote directory a prune pass removed, or would remove.
type PrunedDir struct {
	Dir      string      `json:"dir"`
	Reason   PruneReason `json:"reason"`
	Source   string      `json:"source,omitempty"`   // the local directory it was synced from
	SyncedAt time.Time   `json:"synced_at,omitzero"` // its last sync, from its marker
}

// RemovalGuard makes script, which moves the directory target away, do so only
// while no other run uses that directory. Otherwise it exits with inUse. It's
// lock.(*Lock).GuardRemoval, which says more.
type RemovalGuard func(target, script string, inUse int) string

// PruneOptions tunes a prune pass.
type PruneOptions struct {
	// DryRun lists what would be removed without removing it.
	DryRun bool
	// Requested means the user asked for this pass, rather than a sync running
	// it by itself. Only a requested pass goes by markers an older rr wrote,
	// which don't say whether the project allows pruning or which directory
	// they were written for.
	Requested bool
	// IdleAfter is how long a directory may go without a sync before it's
	// removed. 0 keeps idle directories.
	IdleAfter time.Duration
	// GuardRemoval keeps the directories of other runs on a host that several
	// share. Nil when this run has the host to itself.
	GuardRemoval RemovalGuard
	// Pruned is called with each remote directory removed (or, with DryRun,
	// each that would be). Nil means silent.
	Pruned func(PrunedDir)
}

// Prune removes the synced directories on the host that nothing needs any
// more, and returns them (or, in dry-run mode, the candidates). localDir is the
// project's local root. The directories are out of the way when it returns;
// their contents are deleted in the background on the host. The caller holds
// the host's lock, unless this is a dry run: a marker can't tell that a run is
// using its directory right now. On a host that several runs share, opts has to
// have GuardRemoval too. A directory that another run uses is left out of the
// result.
//
// It does nothing when the connection is nil or runs in place (see
// host.Connection.InPlace), or when the host dir doesn't end in ${PROJECT}:
// then the directories beside it aren't rr's.
//
// One directory that can't be removed doesn't stop the others. The ErrSync
// error covers the directories that failed, a host that couldn't be asked, and
// earlier removals the host still hasn't finished after a day.
func Prune(conn *host.Connection, localDir string, opts PruneOptions) ([]PrunedDir, error) {
	if conn == nil || conn.InPlace() || conn.Client == nil {
		return nil, nil
	}
	parent, currentDir := splitRemoteDir(config.ExpandRemote(conn.Host.Dir))
	if currentDir != config.ProjectName() || !holdsSyncedDirs(parent) {
		return nil, nil
	}

	dirs, trash, err := listRemoteDirs(conn, parent)
	if err != nil {
		return nil, err
	}

	// Without git's list there's no telling a deleted worktree from a live one,
	// and a nil list turns that rule off.
	liveWorktrees, _ := config.ListWorktreeNames(localDir)
	garbage := findGarbage(parent, dirs, cleanupRules{
		currentDir:    currentDir,
		project:       config.ProjectBaseName(),
		liveWorktrees: liveWorktrees,
		self:          localMachine(localDir),
		now:           time.Now(),
		idleAfter:     opts.IdleAfter,
		requested:     opts.Requested,
		local:         diskTree{},
	})

	pruned, err := pruneDirs(conn, parent, currentDir, garbage, opts)
	if !opts.DryRun && !lostHost(err) && (len(pruned) > 0 || len(trash) > 0) {
		err = stderrors.Join(err, emptyTrash(conn, parent))
	}
	return pruned, stderrors.Join(err, overdueTrashError(parent, trash))
}

// splitRemoteDir splits a remote directory into its parent and its name. It
// keeps the parent as written: resolving a ".." here could name a different
// directory than the host does.
func splitRemoteDir(remoteDir string) (parent, name string) {
	remoteDir = strings.TrimRight(remoteDir, "/")
	slash := strings.LastIndex(remoteDir, "/")
	return strings.TrimRight(remoteDir[:slash+1], "/"), remoteDir[slash+1:]
}

// holdsSyncedDirs reports whether parent can be a directory rr keeps synced
// directories in. The filesystem root (empty once split) and a bare relative
// name can't.
func holdsSyncedDirs(parent string) bool {
	return parent != "" && parent != "." && parent != "/"
}

// garbageDir is a directory the rules say can go.
type garbageDir struct {
	PrunedDir
	listed syncedDir // as it was when they said so
}

// findGarbage returns the directories the rules say can go.
func findGarbage(parent string, dirs []syncedDir, rules cleanupRules) []garbageDir {
	var garbage []garbageDir
	for _, dir := range dirs {
		reason, ok := rules.garbageReason(dir)
		if !ok {
			continue
		}
		found := PrunedDir{Dir: parent + "/" + dir.name, Reason: reason}
		if dir.marker != nil {
			found.Source = dir.marker.SourcePath
			found.SyncedAt = dir.marker.SyncedAt
		}
		garbage = append(garbage, garbageDir{PrunedDir: found, listed: dir})
	}
	return garbage
}

// pruneDirs removes the given directories and reports each one once it's out
// of the way, so a failed removal never shows up as pruned. One that another run
// uses, or has used or removed since it was listed, is passed over. In dry-run mode
// nothing is removed and every directory is reported.
func pruneDirs(conn *host.Connection, parent, currentDir string, garbage []garbageDir, opts PruneOptions) ([]PrunedDir, error) {
	var pruned []PrunedDir
	var failures []error
	for _, dir := range garbage {
		if !opts.DryRun {
			moved, err := moveToTrash(conn, parent, currentDir, dir.listed, opts.GuardRemoval)
			if err != nil {
				failures = append(failures, err)
				if lostHost(err) {
					break // the others would fail the same way
				}
				continue
			}
			if !moved {
				continue
			}
		}
		pruned = append(pruned, dir.PrunedDir)
		if opts.Pruned != nil {
			opts.Pruned(dir.PrunedDir)
		}
	}
	return pruned, stderrors.Join(failures...)
}

// diskTree is the localTree of the machine running rr.
type diskTree struct{}

func (diskTree) exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if stderrors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (diskTree) resolve(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}

func (diskTree) isEmptyDir(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	return len(entries) == 0, err
}

func (diskTree) allowsPrune(source string) bool {
	cfg, err := config.ReadSyncConfig(filepath.Join(source, config.ConfigFileName))
	if stderrors.Is(err, fs.ErrNotExist) {
		return true // no config, so the default
	}
	return err == nil && cfg.PruneWorktreesEnabled()
}

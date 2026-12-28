package sync

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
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

// PruneOptions tunes a prune pass.
type PruneOptions struct {
	// DryRun lists what would be removed without removing it.
	DryRun bool
	// Requested means the user asked for this pass, rather than a sync running
	// it by itself. Only a requested pass removes directories whose project
	// never said whether it allows pruning, which is the case when an older rr
	// synced them.
	Requested bool
	// IdleAfter is how long a directory may go without a sync before it's
	// removed. 0 keeps idle directories.
	IdleAfter time.Duration
	// Pruned is called with each remote directory removed (or, with DryRun,
	// each that would be). Nil means silent.
	Pruned func(PrunedDir)
}

// Prune removes the synced directories on the host that nothing needs any
// more, and returns them (or, in dry-run mode, the candidates). localDir is the
// project's local root. The directories are out of the way when it returns;
// their contents are deleted in the background on the host.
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
		self:          localMachine(),
		now:           time.Now(),
		idleAfter:     opts.IdleAfter,
		requested:     opts.Requested,
		local:         diskTree{},
	})

	pruned, err := pruneDirs(conn, parent, currentDir, garbage, opts)
	if !opts.DryRun && (len(pruned) > 0 || len(trash) > 0) {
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

// findGarbage returns the directories the rules say can go.
func findGarbage(parent string, dirs []syncedDir, rules cleanupRules) []PrunedDir {
	var garbage []PrunedDir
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
		garbage = append(garbage, found)
	}
	return garbage
}

// pruneDirs removes the given directories and reports each one once it's out
// of the way, so a failed removal never shows up as pruned. In dry-run mode
// nothing is removed and every directory is reported.
func pruneDirs(conn *host.Connection, parent, currentDir string, garbage []PrunedDir, opts PruneOptions) ([]PrunedDir, error) {
	var pruned []PrunedDir
	var failures []error
	for _, dir := range garbage {
		if !opts.DryRun {
			name := strings.TrimPrefix(dir.Dir, parent+"/")
			if err := moveToTrash(conn, parent, currentDir, name); err != nil {
				failures = append(failures, err)
				continue
			}
		}
		pruned = append(pruned, dir)
		if opts.Pruned != nil {
			opts.Pruned(dir)
		}
	}
	return pruned, stderrors.Join(failures...)
}

// What listScript says each record is.
const (
	recordUnmarked = "unmarked" // a directory without a marker
	recordMarked   = "marked"   // a directory, followed by its marker's text
	recordTrash    = "trash"    // a trash entry, followed by the host's clock
)

// listScript prints every directory in $1 with its marker, then what is in the
// trash, all in one round trip. A record is three fields: name, kind and text,
// each ended by a NUL, the one byte neither a file name nor a marker can hold.
// The NUL before the first record cuts off anything the login shell printed.
// Hidden directories don't match the glob, and symlinks are skipped: removing
// one frees nothing, and what it points at isn't in $1.
const listScript = `printf '\0'
[ -d "$1" ] || exit 0
CDPATH= cd "$1" || exit 1
for dir in *; do
  if [ ! -d "$dir" ] || [ -L "$dir" ]; then continue; fi
  marker="$dir/` + sourceMarkerFile + `"
  if [ -e "$marker" ] || [ -L "$marker" ]; then
    printf '%s\0` + recordMarked + `\0' "$dir"
    LC_ALL=C tr -d '\000' 2>/dev/null <"$marker"
    printf '\0'
  else
    printf '%s\0` + recordUnmarked + `\0\0' "$dir"
  fi
done
if [ ! -L ` + trashDirName + ` ]; then
  for entry in ` + trashDirName + `/*; do
    [ -e "$entry" ] || continue
    printf '%s\0` + recordTrash + `\0%s\0' "${entry##*/}" "$(date +%s)"
  done
fi
exit 0`

// listRemoteDirs lists the directories in parent and the entries left in its
// trash. A parent that doesn't exist yet has neither.
func listRemoteDirs(conn *host.Connection, parent string) ([]syncedDir, []trashEntry, error) {
	listing, err := runScript(conn, listScript, parent)
	if err != nil {
		return nil, nil, errors.WrapWithCode(err, errors.ErrSync,
			fmt.Sprintf("Couldn't list the synced directories in %s", parent),
			"Check the SSH connection and that the directory is readable.")
	}
	return parseListing(listing)
}

// parseListing reads listScript's output. Anything that isn't whole records is
// an error, because a misread listing could pair a marker with the wrong name.
func parseListing(listing string) ([]syncedDir, []trashEntry, error) {
	_, records, started := strings.Cut(listing, "\x00")
	fields := strings.Split(records, "\x00")
	const recordFields = 3
	if !started || len(fields)%recordFields != 1 || fields[len(fields)-1] != "" {
		return nil, nil, errors.New(errors.ErrSync,
			"The host's list of synced directories is incomplete",
			"Nothing was removed. Try again, and check the host's disk and connection if it keeps happening.")
	}

	var dirs []syncedDir
	var trash []trashEntry
	for i := 0; i+recordFields < len(fields); i += recordFields {
		name, kind, text := fields[i], fields[i+1], fields[i+2]
		switch kind {
		case recordUnmarked:
			dirs = append(dirs, syncedDir{name: name})
		case recordMarked:
			dirs = append(dirs, newMarkedDir(name, text))
		case recordTrash:
			hostNow, err := strconv.ParseInt(text, 10, 64)
			if err != nil {
				return nil, nil, errors.WrapWithCode(err, errors.ErrSync,
					fmt.Sprintf("The host's clock says %q instead of a time", text),
					"Check that date +%s works on the host.")
			}
			trash = append(trash, newTrashEntry(name, time.Unix(hostNow, 0)))
		default:
			return nil, nil, errors.New(errors.ErrSync,
				fmt.Sprintf("The host's list of synced directories has an unknown entry %q", kind),
				"Nothing was removed. Please report this as a bug.")
		}
	}
	return dirs, trash, nil
}

// newMarkedDir builds the entry for a directory with a marker in it.
func newMarkedDir(name, markerText string) syncedDir {
	var marker SourceMarker
	if err := json.Unmarshal([]byte(markerText), &marker); err != nil {
		return syncedDir{name: name, markerBroken: true}
	}
	return syncedDir{name: name, marker: &marker}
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

func (diskTree) pruneSetting(source string) pruneSetting {
	cfg, err := config.ReadSyncConfig(filepath.Join(source, config.ConfigFileName))
	switch {
	case stderrors.Is(err, fs.ErrNotExist):
		return pruneUnknown
	case err != nil || !cfg.PruneWorktreesEnabled():
		return pruneRejected
	default:
		return pruneAllowed
	}
}

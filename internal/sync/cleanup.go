package sync

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// This file decides which synced directories on a host are garbage. It works
// on what remote_dirs.go listed and reads the local disk only through localTree, so
// every rule can be tested without a host. When a rule can't tell, it keeps
// the directory: a kept directory costs disk space, a wrong removal costs
// somebody's installed dependencies in the middle of their work.

// sourceGoneGrace is how long after its last sync a directory is kept even
// though its source is gone. A run started from a short-lived checkout may
// still be using the remote copy.
const sourceGoneGrace = time.Hour

// worktreeSuffixRe matches what config.sanitizeWorktreeName can produce.
// Anything else after "<repo>@" is not ours to judge by its name.
var worktreeSuffixRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// localTree answers questions about this machine's disk.
type localTree interface {
	// exists reports whether path itself is there, not following a symlink.
	// The error is for every answer other than yes and no.
	exists(path string) (bool, error)
	// resolve returns path with every symlink followed.
	resolve(path string) (string, error)
	// isEmptyDir reports whether the directory has no entries.
	isEmptyDir(path string) (bool, error)
	// allowsPrune reports whether the project at source lets rr remove its
	// directories. A config that can't be read is a no.
	allowsPrune(source string) bool
}

// cleanupRules is what one prune pass knows when it judges directories.
type cleanupRules struct {
	currentDir    string          // the directory this project syncs to, never garbage
	project       string          // the repository's name, without a worktree suffix
	liveWorktrees map[string]bool // nil when git couldn't list them
	self          machine
	now           time.Time
	idleAfter     time.Duration // 0 = idle directories stay
	// requested means the user asked for this pass. A pass that runs by itself
	// leaves alone what an older rr synced.
	requested bool
	local     localTree
}

// garbageReason says why dir can go. ok is false when it has to stay.
func (r cleanupRules) garbageReason(dir syncedDir) (reason PruneReason, ok bool) {
	// On a case-insensitive disk "App" and "app" are the same directory.
	if strings.EqualFold(dir.name, r.currentDir) || strings.HasPrefix(dir.name, ".") || dir.markerBroken {
		return "", false
	}
	switch {
	case r.isWorktreeGone(dir):
		return PruneWorktreeGone, true
	case r.isSourceGone(dir):
		return PruneSourceGone, true
	case r.isIdle(dir):
		return PruneIdle, true
	}
	return "", false
}

// isWorktreeGone reports whether dir is this project's "<repo>@<worktree>" for
// a worktree git doesn't list any more. A marker from another machine protects
// it, since that machine's worktrees aren't in our list. So does a source that
// is still there: another clone of the repository has its own worktrees, and
// git doesn't list those here. A marker with a relative path, which an older
// rr could write, doesn't say where to look. A copy made on the host carries
// another directory's name in its marker, and stays. So does a directory other
// checkouts sync to, until it's idle. A directory without a marker was synced
// by an rr that predates them and counts as ours.
func (r cleanupRules) isWorktreeGone(dir syncedDir) bool {
	if r.liveWorktrees == nil || r.project == "" {
		return false
	}
	worktree, ok := strings.CutPrefix(dir.name, r.project+"@")
	if !ok || !worktreeSuffixRe.MatchString(worktree) || r.liveWorktrees[worktree] {
		return false
	}
	if dir.marker == nil {
		return true
	}
	// prune_worktrees: false means "until rr prune is run".
	if !r.requested && optedOut(*dir.marker) {
		return false
	}
	isCopy := dir.marker.RemoteDir != "" && dir.marker.RemoteDir != dir.name
	if isCopy || dir.marker.Shared || !dir.marker.syncedBy(r.self) {
		return false
	}
	return filepath.IsAbs(dir.marker.SourcePath) && r.isDeleted(dir.marker.SourcePath)
}

// isSourceGone reports whether dir was synced from a local directory that has
// been deleted.
func (r cleanupRules) isSourceGone(dir syncedDir) bool {
	if !r.canJudge(dir) {
		return false
	}
	age := r.now.Sub(dir.marker.lastUsed())
	if age <= sourceGoneGrace || !r.isDeleted(dir.marker.SourcePath) {
		return false
	}
	if mayBeShared(dir) || r.isParentEmpty(dir.marker.SourcePath) {
		return r.isPastIdleLimit(age)
	}
	return true
}

// mayBeShared reports whether checkouts other than the one the marker names
// may sync to dir. With worktree_isolation off, the main checkout and every
// worktree do, and only one of them may have done so yet.
func mayBeShared(dir syncedDir) bool {
	return dir.marker.Shared || (dir.marker.Worktree != "" && !strings.Contains(dir.name, "@"))
}

// isIdle reports whether dir's source is still here but dir hasn't been used
// for longer than the limit. The project's config today counts as well as the
// setting its last sync recorded.
func (r cleanupRules) isIdle(dir syncedDir) bool {
	if !r.canJudge(dir) || !r.isPastIdleLimit(r.now.Sub(dir.marker.lastUsed())) {
		return false
	}
	exists, err := r.local.exists(dir.marker.SourcePath)
	return err == nil && exists && r.local.allowsPrune(dir.marker.SourcePath)
}

// isPastIdleLimit reports whether a directory last used that long ago is
// idle. None is when the limit is off.
func (r cleanupRules) isPastIdleLimit(age time.Duration) bool {
	return r.idleAfter > 0 && age > r.idleAfter
}

// canJudge reports whether dir's marker is good enough to delete by: written by
// this machine for this very directory, with a full source path and a sync
// time, and by a project that allows it. A marker without a directory name
// comes from an older rr, which recorded neither that nor the project's choice,
// so only a pass the user asked for goes by one. A sync time in the future
// needs no check: its age is negative, which no limit lets through.
func (r cleanupRules) canJudge(dir syncedDir) bool {
	marker := dir.marker
	if marker == nil || optedOut(*marker) {
		return false
	}
	if marker.RemoteDir != dir.name && (marker.RemoteDir != "" || !r.requested) {
		return false
	}
	return marker.provablySyncedBy(r.self) &&
		filepath.IsAbs(marker.SourcePath) &&
		!marker.SyncedAt.IsZero()
}

// optedOut reports whether the project had pruning turned off when it synced.
func optedOut(marker SourceMarker) bool {
	return marker.AutoPrune != nil && !*marker.AutoPrune
}

// isDeleted reports whether the local path is gone for good. Not being able to
// tell counts as no.
func (r cleanupRules) isDeleted(path string) bool {
	exists, err := r.local.exists(path)
	return err == nil && !exists && !r.mayBeUnmounted(path)
}

// mayBeUnmounted reports whether a missing path could be on a disk that isn't
// attached right now rather than deleted. It looks at the nearest parent that
// exists: a place where disks get mounted, or a symlink that leads nowhere,
// says nothing about what the disk holds.
func (r cleanupRules) mayBeUnmounted(path string) bool {
	parent, err := r.nearestParent(path)
	if err != nil {
		return true
	}
	resolved, err := r.local.resolve(parent)
	if err != nil {
		return true
	}
	return r.isMountPlace(parent) || r.isMountPlace(resolved)
}

// isParentEmpty reports whether the nearest parent of a missing path that
// exists has nothing in it, or can't be listed. That's what the mount point of
// a detached disk looks like, and also a folder whose last project was deleted.
func (r cleanupRules) isParentEmpty(path string) bool {
	parent, err := r.nearestParent(path)
	if err != nil {
		return true
	}
	empty, err := r.local.isEmptyDir(parent)
	return err != nil || empty
}

// nearestParent returns the closest directory above path that exists.
func (r cleanupRules) nearestParent(path string) (string, error) {
	parent := filepath.Dir(path)
	for {
		exists, err := r.local.exists(parent)
		if err != nil {
			return "", err
		}
		if exists || parent == filepath.Dir(parent) {
			return parent, nil
		}
		parent = filepath.Dir(parent)
	}
}

// mountRoots are the directories systems mount extra disks under.
var mountRoots = []string{"/Volumes", "/mnt", "/media", "/run/media"}

// perUserMountRoots hold one directory per user, and that user's disks inside.
var perUserMountRoots = []string{"/media", "/run/media"}

// isMountPlace reports whether dir is where a disk would be mounted: a root, a
// user's directory under one, or an empty directory in one, which is what a
// mount point looks like without its disk.
func (r cleanupRules) isMountPlace(dir string) bool {
	parent := filepath.Dir(dir)
	if dir == parent || slices.Contains(mountRoots, dir) || slices.Contains(perUserMountRoots, parent) {
		return true
	}
	if !slices.Contains(mountRoots, parent) {
		return false
	}
	empty, err := r.local.isEmptyDir(dir)
	return err != nil || empty
}

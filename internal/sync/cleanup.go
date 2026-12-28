package sync

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// This file decides which synced directories on a host are garbage. It works
// on what prune.go listed and reads the local disk only through localTree, so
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

// syncedDir is one directory beside the project's own on the host.
type syncedDir struct {
	name string
	// marker is the provenance marker found inside, nil when there is none.
	marker *SourceMarker
	// markerBroken means there is a marker but it couldn't be read, so nobody
	// can say whose directory it is.
	markerBroken bool
}

// pruneSetting is what a project's own config says about pruning.
type pruneSetting int

const (
	pruneUnknown  pruneSetting = iota // the project has no config file
	pruneAllowed                      // prune_worktrees is true or not set
	pruneRejected                     // prune_worktrees is false, or the file can't be read
)

// localTree answers questions about this machine's disk.
type localTree interface {
	// exists reports whether path itself is there, not following a symlink.
	// The error is for every answer other than yes and no.
	exists(path string) (bool, error)
	// resolve returns path with every symlink followed.
	resolve(path string) (string, error)
	// isEmptyDir reports whether the directory has no entries.
	isEmptyDir(path string) (bool, error)
	// pruneSetting reads the config of the project at source.
	pruneSetting(source string) pruneSetting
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
	// also leaves alone what no project setting vouches for.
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
// it, since that machine's worktrees aren't in our list. A directory without a
// marker was synced by an rr that predates them and counts as ours.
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
	return dir.marker.syncedBy(r.self)
}

// isSourceGone reports whether dir was synced from a local directory that has
// been deleted. A marker without auto_prune comes from an older rr, so only a
// pass the user asked for removes that one.
func (r cleanupRules) isSourceGone(dir syncedDir) bool {
	if !r.isTrustworthy(dir.marker) || optedOut(*dir.marker) {
		return false
	}
	if dir.marker.AutoPrune == nil && !r.requested {
		return false
	}
	if r.now.Sub(dir.marker.SyncedAt) <= sourceGoneGrace {
		return false
	}
	source := filepath.Clean(dir.marker.SourcePath)
	exists, err := r.local.exists(source)
	return err == nil && !exists && !r.mayBeUnmounted(source)
}

// isIdle reports whether dir's source is still here but hasn't been synced for
// longer than the limit. The project's config today counts as well as the
// setting its last sync recorded.
func (r cleanupRules) isIdle(dir syncedDir) bool {
	if r.idleAfter <= 0 || !r.isTrustworthy(dir.marker) || optedOut(*dir.marker) {
		return false
	}
	if r.now.Sub(dir.marker.SyncedAt) <= r.idleAfter {
		return false
	}
	source := filepath.Clean(dir.marker.SourcePath)
	if exists, err := r.local.exists(source); err != nil || !exists {
		return false
	}
	switch r.local.pruneSetting(source) {
	case pruneAllowed:
		return true
	case pruneUnknown:
		return dir.marker.AutoPrune != nil || r.requested
	default:
		return false
	}
}

// isTrustworthy reports whether a marker is good enough to delete by: written
// by this machine, with a full source path and a sync time. A sync time in the
// future needs no check: its age is negative, which no limit lets through.
func (r cleanupRules) isTrustworthy(marker *SourceMarker) bool {
	return marker != nil &&
		marker.provablySyncedBy(r.self) &&
		filepath.IsAbs(marker.SourcePath) &&
		!marker.SyncedAt.IsZero()
}

// optedOut reports whether the project had pruning turned off when it synced.
func optedOut(marker SourceMarker) bool {
	return marker.AutoPrune != nil && !*marker.AutoPrune
}

// mayBeUnmounted reports whether a missing path could be on a disk that isn't
// attached right now rather than deleted. It looks at the nearest parent that
// exists: a place where disks get mounted, or a symlink that leads nowhere,
// says nothing about what the disk holds.
func (r cleanupRules) mayBeUnmounted(path string) bool {
	parent := filepath.Dir(path)
	for {
		exists, err := r.local.exists(parent)
		if err != nil {
			return true
		}
		if exists || parent == filepath.Dir(parent) {
			break
		}
		parent = filepath.Dir(parent)
	}
	resolved, err := r.local.resolve(parent)
	if err != nil {
		return true
	}
	return r.isMountPlace(parent) || r.isMountPlace(resolved)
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

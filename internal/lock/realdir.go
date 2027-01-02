package lock

// Which directory a run really works in. Two runs must not share one, and the
// same directory can be written in many ways: ~/app, a symlink to it, App on a
// disk that ignores case.

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
)

// claimedDir is what a run on conn claims of dir, the directory it works in as the
// host resolves it. Two runs with claims that overlap take turns (see
// dirsOverlap).
//
// A run that syncs claims dir and everything in it, because rsync deletes there.
// One that works in place, in a checkout on a local host, touches no other
// checkout, not even one inside its own, as worktrees in .claude/worktrees are. It
// claims only dir itself, written as dir/. so that the same comparison works for
// both. That's for comparing: what people see is LockInfo.Dir.
func claimedDir(conn *host.Connection, dir string) string {
	if dir == "" || !conn.InPlace() {
		return dir
	}
	return strings.TrimSuffix(dir, "/") + "/."
}

// dirKey is the name of a run's directory in rr.lock/runs/: a hash of the
// directory it claims (see claimedDir), however it is spelled. So no two runs of one
// directory fit in there.
func dirKey(dir string) string {
	sum := sha256.Sum256([]byte(util.FoldPath(dir)))
	return hex.EncodeToString(sum[:16])
}

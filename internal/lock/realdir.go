package lock

// Which directory a run really works in. Two runs must not share one, and the
// same directory can be written in many ways: ~/app, a symlink to it, App on a
// disk that ignores case.

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode"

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

// foldCase is dir for comparing it with another one, without regard to ASCII
// case. On a disk that ignores case, App and app are one directory, and as long
// as it doesn't exist, the host has only the spelling in the config to go by. On
// a disk that tells them apart, two runs in such directories take turns without
// need, which does no harm.
func foldCase(dir string) string {
	folded := []byte(dir)
	for i, c := range folded {
		if 'A' <= c && c <= 'Z' {
			folded[i] = c - 'A' + 'a'
		}
	}
	return string(folded)
}

// dirKey is the name of a run's directory in rr.lock/runs/: a hash of the
// directory it claims (see claimedDir), whatever its case. So no two runs of one
// directory fit in there.
func dirKey(dir string) string {
	sum := sha256.Sum256([]byte(foldCase(dir)))
	return hex.EncodeToString(sum[:16])
}

// realDir is shell, with realDirFunction defined before it, that prints dir,
// which may not exist yet, as an absolute path without symlinks. A dir that
// starts with ~ is in the home directory, and a relative one in the login
// directory, where commands start. It fails when the host can't tell.
func realDir(dir string) string {
	return "asked=" + util.ShellQuotePreserveTilde(dir) + `; real_dir "$asked"`
}

// makeIfAmbiguous is shell that creates dir if its name isn't plain ASCII, and
// nothing for other names. macOS takes é as one character and as an e with an
// accent for the same name, and once the directory exists the host says how it's
// spelled there. Until then two runs could claim one directory under two names. A
// host that can't create it can't sync to it either, and the sync says why.
func makeIfAmbiguous(dir string) string {
	isASCII := !strings.ContainsFunc(dir, func(r rune) bool { return r > unicode.MaxASCII })
	if isASCII {
		return ""
	}
	return "mkdir -p " + util.ShellQuotePreserveTilde(dir) + " 2>/dev/null; "
}

// realDirFunction goes through the path one part at a time. It enters each
// directory for as long as it can, and from there on, for a part that doesn't
// exist or can't be entered, goes by the text in $tail. So .. leads out of a
// symlink's target, as it does for the kernel, and not back to where the symlink
// is.
//
// The shell's own pwd -P can keep the case a name was typed in, where the disk
// ignores it, and zsh's prints a directory that was deleted. The command does
// neither.
const realDirFunction = `real_dir() (
	case "$1" in
	(/*) cd -P / ;;
	(*) cd -P . ;;
	esac || exit 1
	rest=$1/; tail=
	while [ "$rest" ]; do
		part=${rest%%/*}; rest=${rest#*/}
		case "$part" in
		(''|.) ;;
		(..) if [ "$tail" ]; then tail=${tail%/*}; else cd -P .. || exit 1; fi;;
		(*) [ -z "$tail" ] && cd -P "./$part" 2>/dev/null || tail="$tail/$part";;
		esac
	done
	here=$(env pwd -P) || exit 1
	case "$here" in
	(/) printf '%s\n' "${tail:-/}";;
	(/*) printf '%s\n' "$here$tail";;
	(*) exit 1;;
	esac
)`

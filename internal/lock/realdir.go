package lock

// Which directory a run really works in. Two runs must not share one, and the
// same directory can be written in many ways: ~/app, a symlink to it, App on a
// disk that ignores case.

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/rileyhilliard/rr/internal/util"
)

// dirKey is the name of a run's directory in rr.lock/runs/: a hash of the
// directory it works in, as the host resolves it. So no two runs of one
// directory fit in there.
func dirKey(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:16])
}

// realDir is shell, with realDirFunction defined before it, that prints dir,
// which may not exist yet, as an absolute path without symlinks. A dir that
// starts with ~ is in the home directory, and a relative one in the login
// directory, where commands start. It fails when the host can't tell.
func realDir(dir string) string {
	return "asked=" + util.ShellQuotePreserveTilde(dir) + `; real_dir "$asked"`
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

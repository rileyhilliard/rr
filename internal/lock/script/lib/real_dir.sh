# shellcheck shell=sh

# real_dir DIR prints DIR, which may not exist yet, as an absolute path without
# symlinks. A relative one is in the login directory, where commands start. It fails
# when the host can't tell.
#
# It goes through the path one part at a time. It enters each directory for as long
# as it can, and from there on, for a part that doesn't exist or can't be entered,
# goes by the text in $tail. So .. leads out of a symlink's target, as it does for
# the kernel, and not back to where the symlink is. A symlink to something that
# doesn't exist yet counts as what it points at, because that's where the directory
# will be.
#
# The shell's own pwd -P can keep the case a name was typed in, where the disk
# ignores it, and zsh's prints a directory that was deleted. The command does
# neither.
real_dir() (
	case "$1" in
	(/*) cd -P / ;;
	(*) cd -P . ;;
	esac || exit 1
	rest=$1/; tail=; links=0
	while [ "$rest" ]; do
		part=${rest%%/*}; rest=${rest#*/}
		case "$part" in
		(''|.) ;;
		(..) if [ "$tail" ]; then tail=${tail%/*}; else cd -P .. || exit 1; fi;;
		(*)
			if [ "$tail" ]; then tail="$tail/$part"; continue; fi
			cd -P "./$part" 2>/dev/null && continue
			if [ ! -L "./$part" ]; then tail=/$part; continue; fi
			links=$((links + 1)); [ "$links" -le 40 ] || exit 1
			link=$(readlink "./$part") || exit 1
			case "$link" in (/*) cd -P / || exit 1;; esac
			rest=$link/$rest;;
		esac
	done
	here=$(env pwd -P) || exit 1
	case "$here" in
	(/) printf '%s\n' "${tail:-/}";;
	(/*) printf '%s\n' "$here$tail";;
	(*) exit 1;;
	esac
)

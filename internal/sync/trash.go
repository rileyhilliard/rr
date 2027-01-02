package sync

import (
	stderrors "errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
)

// This file removes directories on a host. Deleting a big node_modules can
// take minutes, so a directory is first moved into a trash directory beside
// it, which is instant, and the trash is deleted in the background. Whatever a
// background delete didn't finish is still in the trash for the next pass.

// trashDir is the name of the trash directory in the parent of the synced
// directories, for use inside double quotes in a script. Each user has their
// own, because users who share a parent can't delete each other's files.
const trashDir = `.rr-trash-$(id -u)`

// trashOverdue is how long an entry may sit in the trash before it counts as
// one that can't be deleted.
const trashOverdue = 24 * time.Hour

// exitNotNeeded is how moving a directory to the trash exits when there's
// nothing to do: another run uses the directory, or has used or removed it since
// it was listed. It's a
// number that neither a shell nor a command on the lock exits with.
const exitNotNeeded = 90

// moveToTrashScript moves the directory named $2 in $1 into the trash. The
// entry's name ends in "-<unix time>.<pid>", which keeps it unique and says
// when it was moved. Moving a directory needs write permission on the
// directory itself. A symlinked trash would have rr delete what's behind it.
//
// It refuses the login user's home directory and its parents: a sync with such
// a 'dir' could have left a marker there before rr refused those.
//
// On a host that several runs share, another one can have removed the directory
// since it was listed, or synced to it. $3 is what the marker said then, without
// line breaks at the end, or empty when there was none. Every sync writes another
// one. A marker that can't be read now may be one of those.
var moveToTrashScript = `CDPATH= cd "$1" || exit 1
[ -e "./$2" ] || [ -L "./$2" ] || exit ` + strconv.Itoa(exitNotNeeded) + `
marker="./$2/` + sourceMarkerFile + `"
if [ "$3" ]; then
  [ "$(head -c ` + maxMarkerBytes + ` "$marker" 2>/dev/null | LC_ALL=C tr -d '\000')" = "$3" ] || exit ` + strconv.Itoa(exitNotNeeded) + `
elif [ ! -x "./$2" ] || [ -e "$marker" ] || [ -L "$marker" ]; then
  exit ` + strconv.Itoa(exitNotNeeded) + `
fi
home=$(cd 2>/dev/null && pwd -P)
while [ -n "$home" ]; do
  if [ "./$2" -ef "$home" ]; then
    echo "it is the login user's home directory, or contains it" >&2
    exit 1
  fi
  home=${home%/*}
done
trash="` + trashDir + `"
if [ -L "$trash" ]; then
  echo "$trash is a symlink" >&2
  exit 1
fi
mkdir -p "$trash" || exit 1
chmod u+rwx "./$2" 2>/dev/null
mv "./$2" "$trash/$2-$(date +%s).$$"`

// emptyTrashScript deletes everything in the trash of $1. It ignores the
// hangup at the end of the SSH session and holds none of its streams, so the
// session doesn't wait for it. Files inside a directory rr can't write to
// can't be deleted, so those directories are opened up first. File modes are
// left alone: rm doesn't need them, and package managers hard-link files from
// a shared store whose modes would change too.
const emptyTrashScript = `CDPATH= cd "$1" || exit 1
trash="` + trashDir + `"
[ -d "$trash" ] && [ ! -L "$trash" ] || exit 0
(
  trap '' HUP
  find "$trash" -type d ! -perm -700 -exec chmod u+rwx {} \;
  rm -rf "$trash"/*
) </dev/null >/dev/null 2>&1 &`

// moveToTrash moves dir, listed in parent, into the trash. When
// moved is true the directory is out of the way, though not deleted yet. It's
// false without an error when guard says that another run uses the directory, or
// when one has used or removed it since it was listed. guard is PruneOptions.GuardRemoval.
//
// The guard keeps every other run from joining or leaving the host meanwhile.
// That's fine for this script: moving the directory is only a rename.
//
// It returns an ErrSync error when checkRemovable refuses the name, the
// directory is or holds the login user's home, or the host couldn't move it.
func moveToTrash(conn *host.Connection, parent, currentDir string, dir syncedDir, guard RemovalGuard) (moved bool, err error) {
	name := dir.name
	if err := checkRemovable(parent, currentDir, name); err != nil {
		return false, err
	}
	script := moveToTrashScript
	if guard != nil {
		script = guard(`"$1/$2"`, script, exitNotNeeded)
	}
	_, err = runScript(conn, script, parent, name, strings.TrimRight(dir.markerText, "\n"))
	var failed *scriptFailure
	if stderrors.As(err, &failed) && failed.exitCode == exitNotNeeded {
		return false, nil
	}
	if err != nil {
		return false, scriptError(err,
			fmt.Sprintf("Couldn't remove %s/%s", parent, name),
			"Check who owns it on the host. Files a container wrote as root have to be deleted as root.")
	}
	return true, nil
}

// emptyTrash starts deleting everything in parent's trash and returns without
// waiting for it.
func emptyTrash(conn *host.Connection, parent string) error {
	if _, err := runScript(conn, emptyTrashScript, parent); err != nil {
		return scriptError(err,
			fmt.Sprintf("Couldn't start emptying the trash in %s", parent),
			"Check the SSH connection. The next sync to this host tries again.")
	}
	return nil
}

// checkRemovable is the last guard before a directory is removed: whatever the
// rules decided, only a plain direct child of parent that isn't the project's
// own directory may go.
func checkRemovable(parent, currentDir, name string) error {
	switch {
	case !holdsSyncedDirs(parent),
		name == "",
		strings.HasPrefix(name, "."),
		strings.Contains(name, "/"),
		strings.EqualFold(name, currentDir):
		return errors.New(errors.ErrSync,
			fmt.Sprintf("Refusing to remove %q in %q", name, parent),
			"rr only removes directories beside the project's remote dir. Please report this as a bug.")
	}
	return nil
}

// trashEntry is something in the trash that isn't deleted yet.
type trashEntry struct {
	path string        // relative to the parent, trash directory included
	age  time.Duration // by the host's clock; 0 when the name has no time in it
}

// newTrashEntry reads an entry's age from its name. hostNow is the host's
// clock, the one that wrote the name.
func newTrashEntry(path string, hostNow time.Time) trashEntry {
	stamp := path[strings.LastIndex(path, "-")+1:]
	seconds, _, _ := strings.Cut(stamp, ".")
	movedAt, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil {
		return trashEntry{path: path}
	}
	return trashEntry{path: path, age: hostNow.Sub(time.Unix(movedAt, 0))}
}

// overdueTrashError returns an ErrSync error naming the entries earlier passes
// should have deleted by now, or nil when there are none.
func overdueTrashError(parent string, trash []trashEntry) error {
	var overdue []string
	for _, entry := range trash {
		if entry.age > trashOverdue {
			overdue = append(overdue, parent+"/"+entry.path)
		}
	}
	if len(overdue) == 0 {
		return nil
	}
	return errors.New(errors.ErrSync,
		fmt.Sprintf("Still not deleted after more than a day: %s", strings.Join(overdue, ", ")),
		"Every sync to this host tries again. If this keeps coming back, check who owns the files and delete them on the host.")
}

// runScript runs a POSIX shell script on the host with parent as $1 and args
// after it, and returns its stdout. It goes through sh because the login shell
// may be zsh, which stops at a glob without matches, or fish. A script that
// fails is a *scriptFailure. Cleanup isn't worth
// losing a slow host for, so there's no limit while the connection answers.
func runScript(conn *host.Connection, script, parent string, args ...string) (string, error) {
	command := "sh -c " + util.ShellQuote(script) + " rr " + util.ShellQuotePreserveTilde(parent)
	for _, arg := range args {
		command += " " + util.ShellQuote(arg)
	}
	stdout, stderr, exitCode, err := execRecorded(conn, conn.AskWhileAlive, command)
	if err != nil {
		return "", err
	}
	if exitCode != 0 {
		return "", &scriptFailure{exitCode: exitCode, stderr: strings.TrimSpace(string(stderr))}
	}
	return string(stdout), nil
}

// scriptFailure is a script that ran on the host and failed there.
type scriptFailure struct {
	exitCode int
	stderr   string
}

func (f *scriptFailure) Error() string {
	return fmt.Sprintf("remote exit code %d: %s", f.exitCode, f.stderr)
}

// scriptError is runScript's err as an ErrSync error. One that says this run
// lost the host, or that the host doesn't answer, stays as it is, for callers to
// tell apart.
func scriptError(err error, message, suggestion string) error {
	if lostHost(err) {
		return err
	}
	return errors.WrapWithCode(err, errors.ErrSync, message, suggestion)
}

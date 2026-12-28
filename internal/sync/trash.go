package sync

import (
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

// trashDirName is the trash directory in the parent of the synced directories.
const trashDirName = ".rr-trash"

// trashOverdue is how long an entry may sit in the trash before it counts as
// one that can't be deleted.
const trashOverdue = 24 * time.Hour

// moveToTrashScript moves the directory named $2 in $1 into the trash. The
// entry's name ends in "-<unix time>.<pid>", which keeps it unique and says
// when it was moved. Moving a directory needs write permission on the
// directory itself. A symlinked trash would have rr delete what's behind it.
const moveToTrashScript = `CDPATH= cd "$1" || exit 1
if [ -L ` + trashDirName + ` ]; then
  echo "` + trashDirName + ` is a symlink" >&2
  exit 1
fi
mkdir -p ` + trashDirName + ` || exit 1
chmod u+rwx "./$2" 2>/dev/null
mv "./$2" "` + trashDirName + `/$2-$(date +%s).$$"`

// emptyTrashScript deletes everything in the trash of $1. It ignores the
// hangup at the end of the SSH session and holds none of its streams, so the
// session doesn't wait for it. Files inside a directory rr can't write to
// can't be deleted, so those directories are opened up first. File modes are
// left alone: rm doesn't need them, and package managers hard-link files from
// a shared store whose modes would change too.
const emptyTrashScript = `CDPATH= cd "$1" || exit 1
[ -d ` + trashDirName + ` ] && [ ! -L ` + trashDirName + ` ] || exit 0
(
  trap '' HUP
  find ` + trashDirName + ` -type d ! -perm -700 -exec chmod u+rwx {} \;
  rm -rf ` + trashDirName + `/*
) </dev/null >/dev/null 2>&1 &`

// moveToTrash moves the directory called name in parent into the trash. When
// it returns nil the directory is out of the way, though not deleted yet.
//
// It returns an ErrSync error when checkRemovable refuses the name or the host
// couldn't move the directory.
func moveToTrash(conn *host.Connection, parent, currentDir, name string) error {
	if err := checkRemovable(parent, currentDir, name); err != nil {
		return err
	}
	_, err := runScript(conn, moveToTrashScript, parent, name)
	if err != nil {
		return errors.WrapWithCode(err, errors.ErrSync,
			fmt.Sprintf("Couldn't remove %s/%s", parent, name),
			"Check who owns it on the host. Files a container wrote as root have to be deleted as root.")
	}
	return nil
}

// emptyTrash starts deleting everything in parent's trash and returns without
// waiting for it.
func emptyTrash(conn *host.Connection, parent string) error {
	if _, err := runScript(conn, emptyTrashScript, parent); err != nil {
		return errors.WrapWithCode(err, errors.ErrSync,
			fmt.Sprintf("Couldn't start deleting %s/%s", parent, trashDirName),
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
	name string
	age  time.Duration // by the host's clock; 0 when the name has no time in it
}

// newTrashEntry reads an entry's age from its name. hostNow is the host's
// clock, the one that wrote the name.
func newTrashEntry(name string, hostNow time.Time) trashEntry {
	stamp := name[strings.LastIndex(name, "-")+1:]
	seconds, _, _ := strings.Cut(stamp, ".")
	movedAt, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil {
		return trashEntry{name: name}
	}
	return trashEntry{name: name, age: hostNow.Sub(time.Unix(movedAt, 0))}
}

// overdueTrashError returns an ErrSync error naming the entries earlier passes
// should have deleted by now, or nil when there are none.
func overdueTrashError(parent string, trash []trashEntry) error {
	var overdue []string
	for _, entry := range trash {
		if entry.age > trashOverdue {
			overdue = append(overdue, parent+"/"+trashDirName+"/"+entry.name)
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
// fails is an error carrying what it printed on stderr.
func runScript(conn *host.Connection, script, parent string, args ...string) (string, error) {
	command := "sh -c " + util.ShellQuote(script) + " rr " + util.ShellQuotePreserveTilde(parent)
	for _, arg := range args {
		command += " " + util.ShellQuote(arg)
	}
	stdout, stderr, exitCode, err := conn.Client.Exec(command)
	if err != nil {
		return "", err
	}
	if exitCode != 0 {
		return "", fmt.Errorf("remote exit code %d: %s", exitCode, strings.TrimSpace(string(stderr)))
	}
	return string(stdout), nil
}

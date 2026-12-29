package lock

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// A removal that's cut short on the host leaves its guard file behind. One
// takes well under a second, so a guard this old belongs to nobody.
const removalGuardTTL = time.Minute

// removeLockHeldBy removes the lock if holder, the content of its info.json,
// is still what the file says, and reports whether it did. With staleAfter
// set, the last heartbeat also has to be older than that. Otherwise the lock
// changed hands or its holder came back, and it's left alone.
//
// The check and the removal are one command on the host, but two of those can
// overlap, and the slower one could then delete a lock taken in between. So
// only the run that creates the guard file inside this lock dir may remove it.
// The rename takes the dir away in one step, guard and all, so nobody can
// create a guard in a dir that's half gone.
//
// A guard that was left behind stays where it is, and the next run creates one
// with the next number. Deleting it would be a race: of two runs that found it,
// the slower one could delete the guard the other just created. Where stat
// doesn't work, no guard counts as left behind, and one that is needs rr unlock.
//
// It returns an ErrSSH error when the command can't run, and an ErrLockFailed
// error when the host can't remove the lock or another run is at it. The lock
// is then as it was. After the rename the lock is free, so files that can't be
// deleted then only show up in the debug log.
func removeLockHeldBy(conn *host.Connection, lockDir string, holder []byte, staleAfter time.Duration) (bool, error) {
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix) // never fails (see crypto/rand)
	cmd := fmt.Sprintf(`d=%[1]q; holder=%[2]s; f="$d/info.json"; gone="$d.removed-%[3]s"
[ -d "$d" ] || exit %[6]d
[ -w "$d" ] || { echo "$d is not writable" >&2; exit %[7]d; }
now=$(date +%%s)
mtime() { %[8]s; }
left_behind() { m=$(mtime "$1"); [ "$m" -gt 0 ] && [ $((now - m)) -gt %[5]d ]; }
tries=0
while :; do
  n=1
  while left_behind "$d/removing.$n"; do n=$((n + 1)); done
  guard="$d/removing.$n"
  ( set -C; true > "$guard" ) 2>/dev/null && break
  [ -d "$d" ] || exit %[6]d
  tries=$((tries + 1))
  if [ "$tries" -gt 3 ]; then
    if [ -e "$guard" ]; then echo "another run is removing it (if none is, use rr unlock)" >&2; else echo "cannot create $guard" >&2; fi
    exit %[7]d
  fi
  sleep 1
done
if [ ! -f "$f" ] || [ "$(cat "$f")" != "$holder" ] || [ $((now - $(mtime "$f"))) -le %[4]d ]; then rm -f "$guard"; exit %[6]d; fi
mv "$d" "$gone" || { rm -f "$guard"; exit %[7]d; }
rm -rf "$gone" || true`,
		lockDir, util.ShellQuote(strings.TrimRight(string(holder), "\n")), hex.EncodeToString(suffix),
		staleSeconds(staleAfter), int(removalGuardTTL.Seconds()), exitLockHeld, exitLockFailed, mtimeOf("$1"))
	_, stderr, exitCode, err := conn.Client.Exec(cmd)
	debugf("removing the lock at %s: exitCode=%d, stderr=%q, err=%v", lockDir, exitCode, string(stderr), err)
	if err != nil {
		return false, errors.WrapWithCode(err, errors.ErrSSH,
			fmt.Sprintf("Couldn't remove lock directory at %s", lockDir),
			"Check your SSH connection.")
	}
	switch exitCode {
	case 0:
		return true, nil
	case exitLockHeld:
		return false, nil
	}
	return false, errors.New(errors.ErrLockFailed,
		fmt.Sprintf("Couldn't remove lock directory at %s", lockDir),
		fmt.Sprintf("Remote error: %s", strings.TrimSpace(string(stderr))))
}

// staleSeconds is the age in seconds removeLockHeldBy needs a lock to be over.
// Without a threshold that's any age, even a negative one: a host clock that
// was set back must not keep a run from releasing its lock.
func staleSeconds(staleAfter time.Duration) int64 {
	if staleAfter <= 0 {
		return math.MinInt32
	}
	return int64(staleAfter.Seconds())
}

// removeOwnLock removes a lock dir this run just made but couldn't claim, so
// info.json may not say whose it is. A removal that fails can still have
// deleted info.json, and a lock that doesn't say whose it is never
// goes stale. So it puts infoJSON back, unless there's an info.json already.
func removeOwnLock(conn *host.Connection, lockDir, infoFile string, infoJSON []byte) error {
	removeErr := forceRemove(conn.Client, lockDir)
	if removeErr == nil {
		return nil
	}
	if _, err := claimLock(conn, infoFile, infoJSON, ""); err != nil {
		debugf("couldn't restore %s after a failed removal: %v", infoFile, err)
	}
	return removeErr
}

// forceRemove removes a directory and all its contents.
func forceRemove(client sshutil.SSHClient, dir string) error {
	rmCmd := fmt.Sprintf("rm -rf %q", dir)
	debugf("forceRemove: executing %s", rmCmd)
	_, stderr, exitCode, err := client.Exec(rmCmd)
	debugf("forceRemove: exitCode=%d, stderr=%q, err=%v", exitCode, string(stderr), err)
	if err != nil {
		return errors.WrapWithCode(err, errors.ErrSSH,
			fmt.Sprintf("Couldn't remove lock directory at %s", dir),
			"Check your SSH connection.")
	}
	if exitCode != 0 {
		return errors.New(errors.ErrLockFailed,
			fmt.Sprintf("Couldn't remove lock directory at %s", dir),
			fmt.Sprintf("Remote error: %s", string(stderr)))
	}
	return nil
}

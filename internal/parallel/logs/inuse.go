package logs

import (
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/filelock"
)

// inUseFile is in a log directory while its run writes there, and locked by
// that run. An rr that was killed leaves the file behind without the lock.
const inUseFile = ".in-use"

// A cleanup that looks at the directory right now holds the lock for a moment.
const (
	inUseAttempts  = 100
	inUseRetry     = 10 * time.Millisecond
	inUseMaxErrors = 5 // then the file system probably has no locks
)

// newDirGrace is how long a log directory without a log counts as in use. Its
// run may not have locked it yet.
const newDirGrace = 10 * time.Second

// markInUse keeps cleanup away from dir until release is called with what it
// returns. On a file system without locks, cleanup leaves dir alone for as long
// as the file is there.
func markInUse(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, inUseFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrConfig,
			"Can't write to log directory "+dir,
			"Check your permissions and that the disk isn't full.")
	}
	keepTrying(func() (bool, error) { return filelock.TryLock(f) })
	return f, nil
}

// keepTrying calls lock until it reports true. It gives up without an error,
// because a log that cleanup might delete is better than no log.
func keepTrying(lock func() (bool, error)) {
	failed := 0
	for range inUseAttempts {
		locked, err := lock()
		if err != nil {
			failed++
		}
		if locked || failed == inUseMaxErrors {
			return
		}
		time.Sleep(inUseRetry)
	}
}

// release lets cleanup have the directory again. Removing the file also makes
// the directory's modification time the end of the run, so a long run that just
// ended counts as the newest one.
func release(f *os.File) error {
	// Windows can only remove the file after the lock is gone, and a cleanup
	// may look in between.
	markRunEnd(filepath.Dir(f.Name())) // removing the file does it too

	err := os.Remove(f.Name())
	_ = f.Close() // nothing was written to it
	if err != nil {
		err = os.Remove(f.Name()) // Windows can't remove an open file
	}
	if err != nil && !os.IsNotExist(err) {
		return errors.WrapWithCode(err, errors.ErrExec,
			"Can't remove "+f.Name(),
			"Check your permissions.")
	}
	return nil
}

// markRunEnd makes now the directory's modification time, which cleanup goes by.
func markRunEnd(dir string) {
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
}

// isInUse reports whether a run is still writing to dir. Not being able to tell
// counts as yes.
func isInUse(dir string) bool {
	if isNew(dir) {
		return true
	}
	f, err := os.OpenFile(filepath.Join(dir, inUseFile), os.O_RDWR, 0)
	if err != nil {
		return !os.IsNotExist(err)
	}
	defer f.Close() // gives up our own lock
	free, err := filelock.TryLock(f)
	return err != nil || !free
}

// isNew reports whether dir was just made and has no log yet.
func isNew(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || time.Since(info.ModTime()) > newDirGrace {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	return !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() != inUseFile })
}

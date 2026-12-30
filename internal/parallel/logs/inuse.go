package logs

import (
	"os"
	"path/filepath"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/filelock"
)

// inUseFile is in a log directory while its run writes there, and locked by
// that run. An rr that was killed leaves the file behind without the lock.
const inUseFile = ".in-use"

// A cleanup that looks at the directory right now holds the lock for a moment.
const (
	inUseAttempts = 100
	inUseRetry    = 10 * time.Millisecond
)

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
	for range inUseAttempts {
		if locked, err := filelock.TryLock(f); locked || err != nil {
			break
		}
		time.Sleep(inUseRetry)
	}
	return f, nil
}

// release lets cleanup have the directory again. Removing the file also makes
// the directory's modification time the end of the run, so a long run that just
// ended counts as the newest one.
func release(f *os.File) error {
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

// isInUse reports whether a run is still writing to dir. Not being able to tell
// counts as yes.
func isInUse(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, inUseFile), os.O_RDWR, 0)
	if err != nil {
		return !os.IsNotExist(err)
	}
	defer f.Close() // gives up our own lock
	free, err := filelock.TryLock(f)
	return err != nil || !free
}

// Package filelock locks files between the rr processes of one machine. The
// system drops a lock when its process ends, however it ends, so a lock never
// has to be judged stale.
package filelock

import "os"

// TryLock takes the exclusive lock on f without waiting. It reports false when
// another descriptor has it, in this process or another one. Closing f gives
// the lock up.
func TryLock(f *os.File) (bool, error) {
	return tryLock(f)
}

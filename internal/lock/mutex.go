package lock

// The host mutex: shell that lets one process at a time change a shared lock.

import "github.com/rileyhilliard/rr/internal/config"

// exitMutexBusy is the exit code of a command that didn't get the host mutex in
// time.
const exitMutexBusy = 79

// withMutex is shell that runs script while holding the host's mutex, and exits
// with script's exit code, or with exitMutexBusy. It works in dash, bash, zsh
// and sh, with GNU and BSD tools.
//
// The mutex is a file rr.mutex.<n> next to rr.lock, hard-linked from a file
// with the shell's pid in it. A guard counts as left behind, and the next number
// is used, only when its process is gone or younger than the guard, the guard is
// more than a few seconds old, and it still names the same process when read
// again after that. Left-behind guards are never deleted while the mutex is in
// use by anyone.
func withMutex(cfg config.LockConfig, script string) string {
	panic("not implemented")
}

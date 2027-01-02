package script

import (
	"path/filepath"
	"time"
)

// Host is a host's lock directory (lock.dir), and the time limits that commands
// there go by. Its methods are the commands: each returns the text of one.
type Host struct {
	Dir string // where rr.lock and everything beside it is. It can have a $HOME in it

	MutexWait    time.Duration // how long a command waits for the mutex
	MutexGrace   time.Duration // how long a mutex guard is safe after its process is gone: the last command of a killed shell can still be running
	RemovalGuard time.Duration // a removal guard this old was left behind, since a removal takes a few seconds at most
	TicketTTL    time.Duration // how long a ticket keeps its place without being refreshed
}

// The names of the files that Go code has to know. The scripts have them too, and
// the package documentation has the whole layout.
const (
	lockName  = "rr.lock"
	queueName = "rr.queue"
	runsName  = "runs"
	infoName  = "info.json"
)

// LockDir is the lock itself. It's there while anyone has the host.
func (h Host) LockDir() string { return filepath.Join(h.Dir, lockName) }

// RunDir is the directory of a run that shares the host.
func (h Host) RunDir(key string) string { return filepath.Join(h.LockDir(), runsName, key) }

// QueueDir has a ticket for each run that waits for the host.
func (h Host) QueueDir() string { return filepath.Join(h.Dir, queueName) }

// InfoFile is the file in dir, a lock or a run's directory, that says whose it is.
func InfoFile(dir string) string { return filepath.Join(dir, infoName) }

const (
	// RemovalWait is how long a removal waits for another one to finish. One that
	// stops jobs first can take several seconds.
	RemovalWait = 10 * time.Second
	// closeWait is the same for closing a shared lock that an older rr is removing.
	// It's short, since it holds up everyone else.
	closeWait = 2 * time.Second
	// mutexTolerance is how much younger than its guard a process can look and still
	// be the one that made it. ps and stat both round to seconds.
	mutexTolerance = 5 * time.Second

	// maxInfoBytes and maxTicketBytes bound how much of a file is read, in case
	// something else wrote it. rr writes an info.json with a single command, and no
	// system takes a longer one than this.
	maxInfoBytes   = 1024 * 1024
	maxTicketBytes = 64 * 1024
)

// Exit codes of the commands. ExitHeld means that the lock or the run isn't what the
// command was for, so it changed nothing. Any other than these and 0 is a shell's, or
// says that the host killed the command.
const (
	ExitGaveBack       = 3  // claim: the lock went back to a run that's coming back
	ExitCannotGiveBack = 4  // claim: it should have, and couldn't
	ExitHeld           = 73 // someone else has it
	ExitFailed         = 74 // the host couldn't do it; stderr says why
	ExitClaimFailed    = 75 // claim: this run made the lock directory but couldn't write its files
	ExitSameDir        = 77 // join: a run in an overlapping directory has the host, or is coming back to it
	ExitNoSlot         = 78 // join: every slot is taken
	ExitBusy           = 79 // another command was in the way for too long, see ReadMutexHolder
	ExitLastSlot       = 80 // drop_slot: a run can't give back its only slot this way
	ExitUnknownDir     = 81 // read_state: the asking run's directory can't be resolved
)

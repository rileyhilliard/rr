// Package lock decides which runs have a host, and who waits. A host either has one
// run that has all of it, or runs that share it, each in a directory of its own with
// one or more of the host's slots.
//
// Nothing keeps a lock but files on the host. There is no server: each rr reads them,
// decides, and sends a command that changes them and looks again at what it was based
// on. Package script (internal/lock/script) has these commands and the layout of the
// files, and says what always has to hold for them. Read its documentation before you
// change what happens on a host.
//
// # Where things are
//
// The rules, which get what was read and do no I/O (golangci-lint checks their imports):
//
//	admission.go    may this run have the host now, and what is it waiting for if not
//	demand.go       what the runs in line need from a run that has the host
//
// What they go by:
//
//	hoststate.go    a host's lock and queue at one moment, read in one round trip
//	info.go         info.json: who a run is
//	group_info.go   info.json of a shared lock itself
//	queue.go, queue_info.go    a run's place in line
//	realdir.go      when two directories are the same one
//	occupants.go    when a run counts as gone
//
// How a run gets a host, keeps it and gives it up:
//
//	acquire.go      Acquire and TryAcquire, which attempt.go carries out for a bid (bid.go)
//	claim.go        takes a whole host; remove.go is the way back
//	shared.go       takes, changes and gives up a share of a host
//	abandoned.go    clears the way from runs that are gone; takeover.go does it on a shared host
//	lock.go         Lock, what a run has; heartbeat.go, update.go, slots.go, yield.go and
//	                guard_removal.go are what it does with that
//
// For others that ask: usage.go and read_usage.go (who has a host), held.go (short answers)
// and release_runs.go (rr unlock).
//
// Everything asks the host through an asker (answer.go), which limits how long that can
// take. errors.go, busy.go and wait_text.go have the words for what goes wrong.
//
// # A failed command says little
//
// A host can carry out a command and not get to answer, or be told to kill it halfway.
// So after any answer but an exit code that script lists, a run doesn't know what it
// has, and finds out or cleans up before it goes on. TestEveryStep does this to every
// operation at every step.
package lock

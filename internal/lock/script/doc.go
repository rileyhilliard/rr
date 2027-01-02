// Package script has everything of the lock that runs on a host: shell commands, as
// text, and the readers of what they print. Package lock decides which command to run
// and what the answer means. This package does no I/O and knows no rules about who may
// have a host.
//
// # Where things are
//
//	commands/*.sh   one file for each command, in the order of its steps
//	lib/*.sh        functions that several commands use
//	commands.go     a function for each command, with its parameters and exit codes
//	answers.go      readers of what commands print
//	layout.go       paths, limits and exit codes
//	build.go        puts a command together
//
// Comments are in the .sh files, next to the code. They're left out of what is sent.
//
// # What's on the host
//
// Everything is in lock.dir, /tmp/rr-locks by default:
//
//	rr.lock/                 someone has the host. mkdir or a rename makes it, a rename takes it away
//	  info.json              who, in JSON. Its time is the last heartbeat
//	  key.<k>, job.<pid>     the commands of a run with the whole host (see sshutil.JobDir)
//	  removing.<n>           guard: the command that made it may remove this directory
//	  shared                 only on a shared host: how many slots there are. Then info.json stands for
//	                         all runs together, for an rr that doesn't know shared locks
//	  runs/<key>/            only on a shared host: a run. The key is a hash of its directory
//	    info.json, key.<k>, job.<pid>, removing.<n>    as above, for this run
//	    dir, folded          where it works, and that in the form in which directories are compared
//	    slot.<n>             a slot that it has
//	    retired              another run is taking it over, so it has lost the host
//	rr.queue/<ticket>        a waiting run. The names sort in the order of the line
//	rr.mutex.<n>             who may change a shared lock right now
//	rr.mutex.new.*, rr.scratch.*    a command's own files while it runs
//
// internal/monitor reads rr.lock too, with a command of its own that also measures
// the host's load.
//
// # What always has to hold
//
// A host can stop a command between any two steps, and run one long after rr gave up
// on it. So:
//
//   - A shared lock, and a run in it, is complete or not there. It's written in scratch
//     and comes into place, or goes away, in one rename.
//   - The lock of a whole host is made in two steps, because every version of rr decides
//     by mkdir who has it: then comes info.json, which only the shell that creates it
//     writes. In between, nobody knows whose it is, and everyone waits.
//   - Whoever changes a shared lock holds the mutex, and looks again, once it has it,
//     at whose run it's about.
//   - Whoever removes the lock or a run on its own account has made removing.<n> in it
//     first. Older versions of rr go by that, and don't know the mutex. Only rr unlock
//     for everything at once does without, and so does a run that undoes its own claim.
//   - Nothing that a killed command leaves behind stays in the way: guards expire, and
//     scratch files are deleted by a later join.
//   - What a command can't tell counts as taken.
//
// # Changing a command
//
// TestScripts runs each one through shellcheck, and every shell here through its
// parser. TestEveryStep in package lock kills each operation after every change it
// makes on the host, lets another run act at each of these points, and checks that no
// slot has two runs and no run is lost. A new operation belongs in its list.
package script

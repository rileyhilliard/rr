package script

import (
	"crypto/rand"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// Commands about a whole host's lock, and about info.json.

// Claim takes the whole host for the run that info, its info.json, describes.
//
// makeJobKey is shell that puts the key for the run's jobs into the lock, "" for none
// (see sshutil.JobDir). comingBack is the hash of the run's directory: if another run
// of it has a ticket to take the host back, this one gives the lock up again. It's ""
// for a run that is itself coming back.
//
// It exits with ExitHeld, ExitFailed, ExitClaimFailed, ExitGaveBack or
// ExitCannotGiveBack when the run doesn't have the host.
func (h Host) Claim(info []byte, makeJobKey, comingBack string) string {
	return h.command("claim", []string{infoLib, ageLib, queueLib, comingBackLib}, path("info_file", InfoFile(h.LockDir())),
		text("info", string(info)), function("make_job_key", makeJobKey), text("coming_back", comingBack))
}

// RestoreInfo writes info.json into the lock directory if there is none. It exits with
// ExitHeld when there is, and with ExitClaimFailed when it can't.
func (h Host) RestoreInfo(info []byte) string {
	return h.command("restore_info", []string{infoLib}, path("info_file", InfoFile(h.LockDir())), text("info", string(info)))
}

// UpdateInfo replaces the info.json in dir, a lock or a run's directory, with info. It
// exits with ExitHeld when the file doesn't say was any more, and with ExitFailed,
// and the old file in place, when the host can't write it.
func (h Host) UpdateInfo(dir string, was, info []byte) string {
	return h.command("update_info", nil, path("dir", dir), holder(was), text("info", string(info)))
}

// ReadHolder prints the info.json in dir, a lock or a run's directory. It fails when
// there is none, and for a run that's being taken over.
func (h Host) ReadHolder(dir string) string {
	return h.command("read_holder", nil, path("dir", dir))
}

// Touch is a heartbeat of the run in dir whose info.json is was, a lock or, with shared, a run's
// directory. It does nothing when the run has lost the host.
func (h Host) Touch(dir string, was []byte, shared bool) string {
	return h.command("touch", nil, path("dir", dir), holder(was), flag("shared", shared))
}

// Jobs is what a removal does about the commands that a run has on record on the host
// (see sshutil.JobDir).
type Jobs int

const (
	IgnoreJobs Jobs = iota // the run itself lets go of the lock
	CheckJobs              // the run stays while one runs
	StopJobs               // they're stopped; the run stays if that fails
)

// do is the function do_jobs, which has the exit codes of sshutil.CheckJobs.
func (j Jobs) do() definition {
	var command string
	switch j {
	case IgnoreJobs:
	case CheckJobs:
		command = sshutil.CheckJobs(`"$1"`)
	case StopJobs:
		command = sshutil.StopJobs(`"$1"`)
	}
	return function("do_jobs", command)
}

// RemoveWhole removes the lock if its info.json says was, and the last heartbeat is
// more than stale ago if that's set. It prints "stopped" when it stopped jobs of that
// run. It exits with ExitHeld when it says something else, or a job is left, and with
// ExitFailed when the host can't remove it or another run is at it.
func (h Host) RemoveWhole(was []byte, stale time.Duration, jobs Jobs) string {
	return h.command("remove_whole", []string{ageLib, guardLib}, holder(was), staleAfter(stale), jobs.do(),
		path("gone", h.LockDir()+".removed-"+rand.Text()))
}

// ReleaseLock removes the lock, whoever has it, and prints what ParseState reads. It
// exits with ExitHeld when there is none.
func (h Host) ReleaseLock() string { return h.releaseLock(false, nil) }

// ReleaseWhole is ReleaseLock for a lock whose info.json says was, where one run has the whole host. It also exits
// with ExitHeld when that isn't so.
func (h Host) ReleaseWhole(was []byte) string { return h.releaseLock(true, was) }

func (h Host) releaseLock(onlyHolder bool, was []byte) string {
	return h.command("release_lock", []string{ageLib, guardLib, stateLib}, flag("only_holder", onlyHolder), holder(was),
		path("gone", h.scratch()))
}

// scratch is a path next to the lock that nothing else uses. What's left there is
// deleted by a run that joins later.
func (h Host) scratch() string { return filepath.Join(h.Dir, "rr.scratch."+rand.Text()) }

// Commands that read the host, and those about its queue.

// Ticket is a waiting run's file in the queue.
type Ticket struct{ Name, Content string }

// ReadState prints the lock, the queue, and dir as the host resolves it, all of which
// ParseState reads. dir can start with ~, and a relative one is in the login directory.
//
// It keeps the ticket own alive unless that's nil, and writes its content if it's
// missing or another one. Expired tickets are left out, and deleted unless readOnly is
// set. It exits with ExitUnknownDir when dir can't be resolved.
func (h Host) ReadState(dir string, own *Ticket, readOnly bool) string {
	onExpired := "remove_ticket"
	if readOnly {
		onExpired = "leave_ticket"
	}
	if own == nil {
		own = &Ticket{}
	}
	return h.command("read_state", []string{ageLib, realDirLib, stateLib, queueLib, ticketLib},
		definition("asked="+util.ShellQuotePreserveTilde(dir)), text("own", own.Name), text("content", own.Content), path("new", h.scratch()),
		text("on_expired", onExpired))
}

// JoinQueue writes a ticket with this content at the back of the line, and prints its
// name: the host's time and nameTail. It sorts behind a ticket from the epoch after
// even if both are from the same second.
func (h Host) JoinQueue(content string, after int64, nameTail string) string {
	return h.command("join_queue", []string{ticketLib}, text("content", content), path("new", h.scratch()),
		number("after", int(after)), text("name_tail", nameTail))
}

// Short commands, which need no file of their own.

// MakeDir makes the directory that the lock and everything beside it is in.
func (h Host) MakeDir() string { return h.line("make_dir", "mkdir -p %q", h.Dir) }

// DeleteLock deletes the lock directory, whoever has it.
func (h Host) DeleteLock() string { return h.line("delete_lock", "rm -rf %q", h.LockDir()) }

// CheckQueue fails when there is a queue that can't be read.
func (h Host) CheckQueue() string {
	return h.line("check_queue", `[ ! -e %[1]q ] || ls %[1]q/ >/dev/null`, h.QueueDir())
}

// DeleteTickets takes these tickets out of the queue.
func (h Host) DeleteTickets(names ...string) string {
	cmd := h.line("delete_tickets", "cd %q && rm -f", h.QueueDir())
	for _, name := range names {
		cmd += " " + util.ShellQuote("./"+name)
	}
	return cmd
}

// FindJobs prints for each of these directories, locks or runs', whether a job of it
// is running. ParseJobs reads that.
func (h Host) FindJobs(dirs []string) string {
	cmd := h.line("find_jobs", "")
	for _, dir := range dirs {
		cmd += sshutil.CheckJobs(fmt.Sprintf("%q", dir)) + "\necho " + jobsPrefix + "$?\n"
	}
	return cmd
}

func (h Host) line(name, format string, args ...any) string {
	return namePrefix + name + "\n" + fmt.Sprintf(format, args...)
}

// Commands that change a shared lock. They do that only while they hold the host's
// mutex. A host can run one long after rr gave up on it, when someone else has the
// host, so each checks again whose run it's about.
//
// Each exits with ExitHeld when the lock or the run isn't what the caller thought,
// with ExitBusy when another command was in the way for too long, and with ExitFailed
// when the host can't change the lock. In all three cases it changed nothing.

// Joining is a run that wants a slot.
type Joining struct {
	Key       string // the name of its directory in the lock
	Dir       string // where it works, as the host resolves it
	FoldedDir string // Dir in the form in which directories are compared

	Info  []byte // its info.json
	Group []byte // the info.json of the lock itself, for one that isn't there yet
	Slots int    // how many the host has

	MakeJobKey string // shell that puts the key for its jobs into the current directory, "" for none
	ComingBack string // as in Claim: a ticket with this hash goes first
}

// Join gives a run one slot, and prints which. It opens the host for sharing when it's
// free. It exits with ExitHeld when one run has the whole host, or it's shared at
// another number of slots, and with ExitSameDir or ExitNoSlot.
func (h Host) Join(run Joining) string {
	return h.underMutex("join", []string{queueLib, comingBackLib},
		text("key", run.Key), text("dir", run.Dir), text("folded", run.FoldedDir),
		text("info", string(run.Info)), text("group", string(run.Group)), number("slots", run.Slots),
		function("make_job_key", run.MakeJobKey), text("coming_back", run.ComingBack))
}

// Run is a run on a shared host as rr knows it. The commands leave it alone when the
// host knows otherwise.
type Run struct {
	Dir  string // its directory in the lock
	Info []byte // its info.json
}

// define is what a script about the run uses. The run's key is its directory's name.
func (r Run) define() []definition {
	return []definition{path("run", r.Dir), text("key", filepath.Base(r.Dir)), holder(r.Info)}
}

// AddSlot gives run another slot, and prints which. It exits with ExitHeld when none is
// free.
func (h Host) AddSlot(run Run) string {
	return h.underMutex("add_slot", []string{runLib}, run.define()...)
}

// DropSlot gives back a slot of run. It exits with ExitLastSlot when that's its only
// one.
func (h Host) DropSlot(run Run, slot int) string {
	return h.underMutex("drop_slot", []string{runLib}, append(run.define(), number("slot", slot))...)
}

// CloseEmpty removes a shared lock that has no runs in it.
func (h Host) CloseEmpty() string {
	return h.underMutex("close_empty", nil)
}

// Check is what a run has to be like for a command to touch it. The host checks that
// right before.
type Check struct {
	function string
	stale    time.Duration
	mark     string
	slot     int
}

// IsActive is for a run that still has the host.
func IsActive() Check { return Check{function: "is_active"} }

// HasSlot is for a run that has this slot.
func HasSlot(slot int) Check { return Check{function: "has_slot", slot: slot} }

// IsAbandoned is for a run whose last sign of life is more than stale ago, or for any
// if that isn't set.
func IsAbandoned(stale time.Duration) Check {
	return Check{function: "is_abandoned", stale: stale}
}

// IsMarked is for a run that Retire marked with mark.
func IsMarked(mark string) Check { return Check{function: "is_marked", mark: mark} }

// define is what a script that checks run like this uses.
func (c Check) define(run Run) []definition {
	return append(run.define(), text("check", c.function), staleAfter(c.stale), text("mark", c.mark), number("slot", c.slot))
}

// RemoveRun removes run and its slots, and the lock with it when it was the last one.
// onlyOurs leaves a lock alone that this login user can't write in.
func (h Host) RemoveRun(run Run, check Check, onlyOurs bool) string {
	return h.underMutex("remove_run", []string{runLib, checkLib}, append(check.define(run), flag("only_ours", onlyOurs))...)
}

// Retire marks a run that IsAbandoned, so that it has lost the host for good, and prints
// the mark.
func (h Host) Retire(run Run, stale time.Duration) string {
	return h.underMutex("retire", []string{runLib, checkLib}, IsAbandoned(stale).define(run)...)
}

// EndJobs checks or stops what a run left running. It prints "stopped" when it stopped
// something, and exits with ExitHeld when something is left. It can take seconds, so
// it's the one command here that doesn't hold the mutex.
func (h Host) EndJobs(run Run, check Check, jobs Jobs) string {
	return h.command("end_jobs", []string{ageLib, guardLib, runLib, checkLib}, append(check.define(run), jobs.do())...)
}

// GuardRemoval is script, which moves the directory target out of the way, for a host
// that run shares. It exits with inUse, and script doesn't run, if another run works in
// or around target, run itself works in it, or run has lost the host, and also when the
// mutex can't be had in time. target is an absolute path in shell syntax, quoted, so it
// can use script's parameters.
func (h Host) GuardRemoval(run Run, target, script string, inUse int) string {
	guard := h.underMutex("guard_removal", []string{runLib, realDirLib}, append(run.define(),
		definition("target="+target), number("in_use", inUse), number("mutex_busy", inUse))...)
	return strings.TrimSuffix(guard, lastLine) + "(\n" + script + "\n)\n" + lastLine
}

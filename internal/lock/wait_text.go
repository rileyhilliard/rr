package lock

// The words for why a run waits for a host.

import (
	"fmt"
	"strings"
)

// maxNamedHolders is how many runs Describe names. The rest are only counted, so
// the message fits on a line or two.
const maxNamedHolders = 2

// unknownHolder stands in for a run whose info file can't be read.
const unknownHolder = "holder unknown"

// Describe says what a run that can't have hostName yet is waiting for, why, and
// who has the host. It has no full stop, and reads on from "Waiting for".
func (w Wait) Describe(hostName string) string {
	holders := describeHolders(w.Holders)
	switch w.Reason {
	case WaitFull:
		return fmt.Sprintf("a free slot on %s, which has all %d in use: %s", hostName, w.Slots, holders)
	case WaitSameDir:
		return fmt.Sprintf("its directory on %s, because another run is using %s", hostName, w.describeConflict("it"))
	case WaitSlotsValue:
		return fmt.Sprintf("%s to be empty, because it's shared at slots: %d and this run has slots: %d: %s", hostName, w.Slots, w.Wants, holders)
	case WaitExclusive:
		return fmt.Sprintf("%s to be empty, because this run needs all of it and others share its %d slots: %s", hostName, w.Slots, holders)
	case WaitInLine:
		return fmt.Sprintf("its turn on %s, because %s", hostName, w.describeLine())
	case WaitLockBusy:
		if w.busy != nil {
			return fmt.Sprintf("the lock on %s, which couldn't be changed: %s", hostName, w.busy)
		}
		return fmt.Sprintf("the lock on %s, which %s there has been changing for too long%s", hostName, w.mutex.who(), w.mutex.where())
	}
	return fmt.Sprintf("the lock on %s: %s", hostName, holders)
}

// stillTrue says what was still in the way of the run when it gave up on hostName.
// It has no full stop, and is a sentence of its own, except for the lock that one
// run holds.
func (w Wait) stillTrue(hostName string) string {
	holders := describeHolders(w.Holders)
	switch w.Reason {
	case WaitFull:
		return fmt.Sprintf("no slot came free on %s, which has all %d in use: %s", hostName, w.Slots, holders)
	case WaitSameDir:
		return fmt.Sprintf("another run on %s is still using %s", hostName, w.describeConflict("this run's directory"))
	case WaitSlotsValue:
		return fmt.Sprintf("%s never got empty. It's shared at slots: %d and this run has slots: %d: %s", hostName, w.Slots, w.Wants, holders)
	case WaitExclusive:
		return fmt.Sprintf("%s never got empty. This run needs all of it and others share its %d slots: %s", hostName, w.Slots, holders)
	case WaitInLine:
		return fmt.Sprintf("it's still not this run's turn on %s, because %s", hostName, w.describeLine())
	case WaitLockBusy:
		if w.busy != nil {
			return fmt.Sprintf("the lock on %s couldn't be changed: %s", hostName, w.busy)
		}
		return fmt.Sprintf("%s on %s has been changing the lock for too long%s", w.mutex.who(), hostName, w.mutex.where())
	}
	return w.Describe(hostName)
}

// describeConflict names the directory that's taken, or calls it what unnamed says,
// and the run that has it. The runs in other directories aren't what this one waits
// for.
func (w Wait) describeConflict(unnamed string) string {
	if w.Conflict == nil {
		return unnamed + " or coming back to it"
	}
	dir := w.Conflict.Dir
	if dir == "" {
		dir = unnamed
	}
	return dir + ": " + w.Conflict.Describe()
}

// describeLine says who goes first, and who has the host meanwhile. A run ahead that
// needs the host empty is why this one can't have a slot that's free, so that one is
// named before any other.
func (w Wait) describeLine() string {
	who, inUse := "another run", " and the host is in use: "
	needs := ""
	if run := w.firstToEmpty(); run != nil {
		who, inUse = run.Describe(), ","+inUse
		needs = " and needs the host to itself"
		if run.Slots > 1 {
			needs = fmt.Sprintf(" and shares the host at slots: %d, so it needs it empty", run.Slots)
		}
	} else if len(w.Ahead) > 0 {
		who = w.Ahead[0].Describe()
	}
	line := who + " is ahead in line" + needs
	if len(w.Holders) == 0 {
		return line
	}
	return line + inUse + describeHolders(w.Holders)
}

// firstToEmpty is the first run ahead that can't be beside this one, nil when they
// all can. It's nil too for a run that needs all of the host: any run that's ahead
// keeps that one out.
func (w Wait) firstToEmpty() *QueuedRun {
	if w.Wants < 2 {
		return nil
	}
	for i := range w.Ahead {
		if (ticketState{run: w.Ahead[i]}).needsEmptyHost(w.Wants) {
			return &w.Ahead[i]
		}
	}
	return nil
}

// describeHolders names the first holders and counts the others.
func describeHolders(holders []Holding) string {
	if len(holders) == 0 {
		return unknownHolder
	}
	var names []string
	for _, h := range holders[:min(len(holders), maxNamedHolders)] {
		name := unknownHolder
		if h.Info != nil {
			name = h.Info.Describe()
		}
		names = append(names, name)
	}
	if more := len(holders) - len(names); more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(names, ", "), more)
	}
	return strings.Join(names, " and ")
}

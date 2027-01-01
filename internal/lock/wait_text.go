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
		return w.describeSameDir(hostName)
	case WaitSlotsValue:
		return fmt.Sprintf("%s to be empty, because it's shared at slots: %d and this run has slots: %d: %s", hostName, w.Slots, w.Wants, holders)
	case WaitExclusive:
		return fmt.Sprintf("%s to be empty, because this run needs all of it and others share its %d slots: %s", hostName, w.Slots, holders)
	case WaitInLine:
		turn := fmt.Sprintf("its turn on %s, because another run is ahead in line", hostName)
		if len(w.Holders) == 0 {
			return turn
		}
		return fmt.Sprintf("%s and the host is in use: %s", turn, holders)
	}
	return fmt.Sprintf("the lock on %s: %s", hostName, holders)
}

// describeSameDir names the directory that's taken and the run that has it. The
// runs in other directories aren't what this one waits for.
func (w Wait) describeSameDir(hostName string) string {
	if w.Conflict == nil {
		return fmt.Sprintf("its directory on %s, because another run is using it or coming back to it", hostName)
	}
	dir := w.Conflict.Dir
	if dir == "" {
		dir = "it"
	}
	return fmt.Sprintf("its directory on %s, because another run is using %s: %s", hostName, dir, w.Conflict.Describe())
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

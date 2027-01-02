package lock

// Whether a run may have a host now. These are only rules: they get what was
// read from the host (hostState) and do no I/O.

import (
	"slices"
	"strings"
)

// request is what a run wants from a host.
type request struct {
	slots    int    // share the host at this many slots; under 2 for the whole host
	dir      string // what it claims of its directory (see claimedDir); "" when unknown
	dirHash  string // the hash of the directory as its config names it (see dirHash)
	resuming bool   // it had the host before, and takes it back after a Yield
	ticket   string // its ticket's name; "" puts it behind everyone in line
	noPlace  bool   // the host didn't accept its ticket, so it has no turn to wait for
	idleOnly bool   // it wants the host only if nobody has it
}

// wantsWhole reports whether the run needs the host to itself.
func (r request) wantsWhole() bool { return r.slots < 2 }

// lastInLine stands in for the name of a ticket that isn't in the queue. It
// sorts behind every real one, because those start with a digit.
const lastInLine = "~"

// asTicket is the ticket that r has or would have, so that the rules for
// tickets go for it too.
func (r request) asTicket() ticketState {
	name := r.ticket
	if name == "" {
		name = lastInLine
	}
	return ticketState{
		ticketPlace: ticketPlace{name: name, resuming: r.resuming, dirHash: r.dirHash},
		run:         QueuedRun{RealDir: r.dir, Slots: r.slots},
	}
}

// admit decides whether a run that wants r may take it now, and if not, why. A
// run that wants an idle host gets WaitHeld for a shared one only if it could have
// joined it, so its caller knows where asking again for a slot makes sense.
func (s *hostState) admit(r request) (ok bool, why WaitReason) {
	shared := s.kind == lockShared
	switch {
	case s.kind == lockWhole:
		return false, WaitHeld
	case s.inUse(r.dir), s.heldBack(r.asTicket()):
		return false, WaitSameDir
	case shared && r.wantsWhole():
		return false, WaitExclusive
	case shared && r.slots != s.capacity:
		return false, WaitSlotsValue
	}
	ok, why = s.admitInTurn(r)
	if ok && shared && r.idleOnly {
		return false, WaitHeld
	}
	return ok, why
}

// admitInTurn is the part of admit that's about the line, for a run that could
// have the host if nobody else waited and a slot is free.
func (s *hostState) admitInTurn(r request) (ok bool, why WaitReason) {
	var ahead []ticketState
	behindOwnDir := false
	if !r.noPlace {
		own := r.asTicket()
		ahead = ticketsAhead(s.counted(), own)
		behindOwnDir = s.behindSameDir(own)
	}
	if r.wantsWhole() {
		if len(ahead) > 0 {
			return false, WaitInLine
		}
		return true, ""
	}

	free := s.freeSlots()
	if s.kind == lockFree {
		free = r.slots
	}
	sharesToo := func(t ticketState) bool { return !t.needsEmptyHost(r.slots) }
	switch {
	case free == 0:
		return false, WaitFull
	case behindOwnDir, !allTickets(ahead, sharesToo), free <= len(ahead):
		return false, WaitInLine
	}
	return true, ""
}

// waitFor is what a run that wants r, and was refused for why, waits for.
func (s *hostState) waitFor(r request, why WaitReason) Wait {
	wait := Wait{Reason: why, Holders: s.holdings(), Wants: max(r.slots, 1)}
	switch s.kind {
	case lockWhole:
		wait.Slots = 1
	case lockShared:
		wait.Slots = s.capacity
	}
	if why == WaitInLine {
		wait.Ahead = s.goFirst(r)
	}
	if why != WaitSameDir {
		return wait
	}
	for _, run := range s.oldestFirst() {
		if dirsOverlap(run.dir, r.dir) {
			wait.Conflict = run.info
			break
		}
	}
	return wait
}

// goFirst returns the runs in line that a run that wants r has to let go first,
// next first. When only runs of its directory are in its way, it's those.
func (s *hostState) goFirst(r request) []QueuedRun {
	if r.noPlace {
		return nil
	}
	own := r.asTicket()
	first := ticketsAhead(s.counted(), own)
	if len(first) == 0 {
		first = s.sameDirAhead(own)
	}
	var runs []QueuedRun
	for i := range first {
		runs = append(runs, first[i].run)
	}
	return runs
}

// freeSlots is how many slots of a shared host nobody has.
func (s *hostState) freeSlots() int {
	free := s.capacity
	for _, run := range s.runs {
		free -= len(run.slots)
	}
	return max(free, 0)
}

// inUse reports whether a run that shares the host works in dir, inside it or
// around it. One that's being taken over still counts: its command may run on.
func (s *hostState) inUse(dir string) bool {
	return slices.ContainsFunc(s.runs, func(run sharedRun) bool { return dirsOverlap(run.dir, dir) })
}

// dirsOverlap reports whether two directories are the same, or one is inside
// the other, whatever their case (see foldCase). Both are absolute and resolved.
// An empty one is unknown, and overlaps nothing.
func dirsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	// The slash at the end keeps /a/bc out of /a/b.
	a, b = strings.TrimSuffix(foldCase(a), "/")+"/", strings.TrimSuffix(foldCase(b), "/")+"/"
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

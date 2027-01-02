package lock

// Which runs in line count, and what they need from a run that has the host.
// Like admission.go, these are only rules.

import "slices"

// Demand is what the runs in line need from the run that has slots on a host.
type Demand int

const (
	DemandNone Demand = iota
	DemandSlot        // there are more runs in line for a slot than free slots
	DemandHost        // the next one needs the host empty
)

// demand is what the runs in line need, from the point of view of self, a run
// that has the host or a share of it. Runs of self's own directory don't count.
//
// It looks at the line as it will be once self has let the host go and waits to
// come back. Otherwise self could make way for a run that still can't go then,
// and get the host right back.
func (s *hostState) demand(self request) Demand {
	if s.kind == lockFree {
		return DemandNone
	}
	back := self.asTicket()
	back.name, back.resuming = lastInLine, true
	yielded := *s
	yielded.tickets = append(slices.Clone(s.tickets), back)

	waiting := slices.DeleteFunc(yielded.counted(), func(t ticketState) bool {
		return t.name == back.name || t.sameDir(back)
	})
	sharesToo := func(t ticketState) bool {
		return s.kind == lockShared && !t.needsEmptyHost(s.capacity)
	}
	switch {
	case !allTickets(waiting, sharesToo):
		return DemandHost
	case s.kind == lockShared && len(waiting) > s.freeSlots():
		return DemandSlot
	}
	return DemandNone
}

// counted returns the tickets that others have to wait for, in line order.
// These don't count, and keep their place:
//   - one that's set aside (see setAside)
//   - an older rr's behind one that's set aside, if the older rr waits for that
//     one. Waiting for it in turn could leave all of them stuck.
//   - one that counts on another host, while this one is shared
func (s *hostState) counted() []ticketState {
	resuming := s.resumingHashes()
	var counted, aside []ticketState
	for i := range s.tickets {
		t := s.tickets[i]
		stuck := func(ahead ticketState) bool { return t.olderWaitsFor(ahead, resuming) }
		switch {
		case s.setAside(t):
			aside = append(aside, t)
		case t.older() && slices.ContainsFunc(aside, stuck):
		case s.ignores(t):
		default:
			counted = append(counted, t)
		}
	}
	return counted
}

// setAside reports whether t's run can't go yet because of its directory: a run
// is using it, is coming back to it, or is ahead in line for it.
func (s *hostState) setAside(t ticketState) bool {
	return s.inUse(t.run.RealDir) || s.heldBack(t) || s.behindSameDir(t)
}

// heldBack reports whether t's run waits because another run of its directory is
// coming back to the host. That one should find its files as it left them.
func (s *hostState) heldBack(t ticketState) bool {
	return !t.resuming && slices.ContainsFunc(s.tickets, func(other ticketState) bool {
		return other.resuming && other.sameDir(t)
	})
}

// behindSameDir reports whether t's run has to let another one of its directory
// go first.
func (s *hostState) behindSameDir(t ticketState) bool { return len(s.sameDirAhead(t)) > 0 }

// sameDirAhead returns the tickets ahead of t whose runs wait for a directory that
// overlaps t's. Passing them could go on forever: a run in /a can't start as long
// as new ones in /a/b and /a/c keep taking turns.
//
// Two kinds don't stop t. One counts on another host, so it can be passed. The
// other is held back for an older rr, which can't tell that t is waiting: it
// would wait for t, and t for it.
func (s *hostState) sameDirAhead(t ticketState) []ticketState {
	resuming := s.resumingHashes()
	var sameDir []ticketState
	tickets := ticketsAhead(s.tickets, t)
	for i := range tickets {
		ahead := &tickets[i]
		if ahead.resuming == t.resuming &&
			dirsOverlap(ahead.run.RealDir, t.run.RealDir) &&
			!ahead.run.Elsewhere &&
			(ahead.resuming || !resuming[ahead.dirHash]) {
			sameDir = append(sameDir, *ahead)
		}
	}
	return sameDir
}

// ignores reports whether t's run only takes the host if it happens to get
// empty, so others may go on sharing it.
func (s *hostState) ignores(t ticketState) bool {
	return t.run.Elsewhere && s.kind == lockShared
}

// resumingHashes returns the directory hashes of the runs that are coming back,
// which is how an older rr tells who is held back.
func (s *hostState) resumingHashes() map[string]bool {
	hashes := make(map[string]bool)
	for i := range s.tickets {
		if t := &s.tickets[i]; t.resuming {
			hashes[t.dirHash] = true
		}
	}
	return hashes
}

// older reports whether the ticket is from an rr that doesn't know slots.
func (t ticketState) older() bool { return t.run.RealDir == "" }

// needsEmptyHost reports whether t's run can't join a host shared at slots.
func (t ticketState) needsEmptyHost(slots int) bool {
	return t.older() || needsEmptyHost(t.run.Slots, slots)
}

// needsEmptyHost reports whether a run that wants to share a host at wants slots,
// under 2 for all of it, can't join one that's shared at slots.
func needsEmptyHost(wants, slots int) bool { return wants < 2 || wants != slots }

// sameDir reports whether the two runs can't be on a host together because of
// their directories. An older rr's ticket only has the hash to go by.
func (t ticketState) sameDir(other ticketState) bool {
	return (t.dirHash != "" && t.dirHash == other.dirHash) || dirsOverlap(t.run.RealDir, other.run.RealDir)
}

// olderWaitsFor reports whether t's run, from an older rr, waits for the ticket
// ahead of it. rr 0.32 passes only a run whose exact directory is in resuming
// (see contenders in admission_test.go), and one without a hash in its name passes nobody.
func (t ticketState) olderWaitsFor(ahead ticketState, resuming map[string]bool) bool {
	return t.dirHash == "" || ahead.resuming || !resuming[ahead.dirHash]
}

// ticketsAhead returns those of tickets that are ahead of own in line.
func ticketsAhead(tickets []ticketState, own ticketState) []ticketState {
	ahead := slices.IndexFunc(tickets, func(t ticketState) bool { return t.name >= own.name })
	if ahead < 0 {
		return tickets
	}
	return tickets[:ahead]
}

// allTickets reports whether ok holds for every one of tickets.
func allTickets(tickets []ticketState, ok func(ticketState) bool) bool {
	return !slices.ContainsFunc(tickets, func(t ticketState) bool { return !ok(t) })
}

package lock

// Whether a run may have a host now. These are only rules: they get what was
// read from the host (hostState) and do no I/O.

// request is what a run wants from a host.
type request struct {
	slots    int    // share the host at this many slots; under 2 for the whole host
	dir      string // the directory it works in, as the host resolves it; "" when unknown
	dirHash  string // the hash of the directory as its config names it (see dirHash)
	resuming bool   // it had the host before, and takes it back after a Yield
	ticket   string // its ticket's name; "" puts it behind everyone in line
	noPlace  bool   // the host didn't accept its ticket, so it has no turn to wait for
	idleOnly bool   // it wants the host only if nobody has it
}

// wantsWhole reports whether the run needs the host to itself.
func (r request) wantsWhole() bool { return r.slots < 2 }

// Demand is what the runs in line need from the run that has slots on a host.
type Demand int

const (
	DemandNone Demand = iota
	DemandSlot        // there are more runs in line for a slot than free slots
	DemandHost        // the next one needs the host empty
)

// admit decides whether a run that wants r may take it now, and if not, why.
func (s *hostState) admit(r request) (ok bool, why WaitReason) {
	panic("not implemented")
}

// waitFor is what a run that wants r, and was refused for why, waits for.
func (s *hostState) waitFor(r request, why WaitReason) Wait {
	panic("not implemented")
}

// demand is what the runs in line need, from the point of view of self, a run
// that has the host or a share of it. Runs of self's own directory don't count.
func (s *hostState) demand(self request) Demand {
	panic("not implemented")
}

// freeSlots is how many slots of a shared host nobody has.
func (s *hostState) freeSlots() int {
	panic("not implemented")
}

// dirsOverlap reports whether two directories are the same, or one is inside
// the other. Both are absolute and resolved.
func dirsOverlap(a, b string) bool {
	panic("not implemented")
}

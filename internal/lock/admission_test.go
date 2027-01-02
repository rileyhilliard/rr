package lock

// Who may take a host: each rule by itself, whole queues, and a simulation of
// thousands of random ones.

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

// queuedAt is the ticket of a run that arrived n-th and works in dir. Its name
// is a real one, read the way rr reads it.
func queuedAt(n int, kind, dir string, run QueuedRun) ticketState {
	name := fmt.Sprintf("%d-7-aaaaaaaa-%s%s", 1000000000+n, kind, dirHash(dir))
	place, _ := parseTicketName(name)
	return ticketState{ticketPlace: place, run: run}
}

func sharer(n int, dir string, slots int) ticketState {
	return queuedAt(n, "w", dir, QueuedRun{RealDir: dir, Slots: slots})
}

func exclusive(n int, dir string) ticketState { return sharer(n, dir, 0) }

// olderRR is a ticket of rr 0.32, which says nothing about slots.
func olderRR(n int, dir string) ticketState { return queuedAt(n, "w", dir, QueuedRun{}) }

// oldestRR is a ticket of an rr that didn't put the directory in the name.
func oldestRR(n int) ticketState {
	place, _ := parseTicketName(fmt.Sprintf("%d-7-aaaaaaaa", 1000000000+n))
	return ticketState{ticketPlace: place}
}

func comingBack(t ticketState) ticketState {
	t.name = strings.Replace(t.name, "-w", "-r", 1)
	t.resuming = true
	return t
}

func elsewhere(t ticketState) ticketState {
	t.run.Elsewhere = true
	return t
}

// requestOf is what the run behind a ticket asks for.
func requestOf(t ticketState) request {
	return request{slots: t.run.Slots, dir: t.run.RealDir, dirHash: t.dirHash, resuming: t.resuming, ticket: t.name}
}

// newcomer is a run without a ticket.
func newcomer(dir string, slots int) request {
	return request{slots: slots, dir: dir, dirHash: dirHash(dir)}
}

func freeHost(line ...ticketState) hostState { return hostState{kind: lockFree, tickets: line} }

func wholeHost(line ...ticketState) hostState {
	return hostState{kind: lockWhole, holder: []byte(`{"user":"sam","command":"make"}`), tickets: line}
}

// sharedHost has 4 slots and one run with one slot in each of dirs.
func sharedHost(dirs []string, line ...ticketState) hostState {
	s := hostState{kind: lockShared, capacity: 4, tickets: line}
	for i, dir := range dirs {
		s.runs = append(s.runs, sharedRun{key: dir, dir: dir, slots: []int{i}})
	}
	return s
}

func TestDirsOverlap(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"same", "/a/b", "/a/b", true},
		{"inside", "/a/b/c", "/a/b", true},
		{"same in another case", "/a/Repo", "/A/repo", true},
		{"inside in another case", "/a/Repo/c", "/a/repo", true},
		{"siblings", "/a/b", "/a/c", false},
		{"sibling with the other's name in front", "/a/bc", "/a/b", false},
		{"root is around everything", "/", "/a", true},
		{"root twice", "/", "/", true},
		{"unknown", "", "/a", false},
		{"unknown next to root", "", "/", false},
		{"both unknown", "", "", false},
		{"in place, the same checkout", "/a/b/.", "/a/b/.", true},
		{"in place, a checkout inside the other", "/a/b/.", "/a/b/c/.", false},
		{"in place, in the root directory", "/.", "/a/.", false},
		{"one syncs to the other's checkout", "/a/b", "/a/b/.", true},
		{"one syncs around the other's checkout", "/a", "/a/b/.", true},
		{"one syncs inside the other's checkout", "/a/b/c", "/a/b/.", false},
		{"one syncs to the root directory", "/", "/.", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, dirsOverlap(tt.a, tt.b))
			assert.Equal(t, tt.want, dirsOverlap(tt.b, tt.a), "the other way round")
		})
	}
}

func TestAdmit(t *testing.T) {
	const mayGo WaitReason = ""
	x, y := "/rr/x", "/rr/y"
	full := []string{"/1", "/2", "/3", "/4"}
	retired := sharedHost([]string{x})
	retired.runs[0].retired = true
	twoSlotsEach := sharedHost([]string{"/1", "/2"})
	twoSlotsEach.runs[0].slots, twoSlotsEach.runs[1].slots = []int{0, 1}, []int{2, 3}
	with := func(r request, change func(*request)) request {
		change(&r)
		return r
	}
	idleOnly := func(r *request) { r.idleOnly = true }
	noPlace := func(r *request) { r.noPlace = true }
	resuming := func(r *request) { r.resuming = true }

	tests := []struct {
		name  string
		state hostState
		r     request
		want  WaitReason
	}{
		{"free, shares", freeHost(), newcomer(x, 4), mayGo},
		{"free, needs it whole", freeHost(), newcomer(x, 1), mayGo},
		{"free, wants it idle", freeHost(), with(newcomer(x, 4), idleOnly), mayGo},
		{"one run has it", wholeHost(), newcomer(x, 4), WaitHeld},
		{"shared, wants it idle", sharedHost([]string{y}), with(newcomer(x, 4), idleOnly), WaitHeld},
		{"shared and full, wants it idle", sharedHost(full), with(newcomer(x, 4), idleOnly), WaitFull},
		{"shared with its directory in use, wants it idle", sharedHost([]string{x}), with(newcomer(x, 4), idleOnly), WaitSameDir},

		{"shared with free slots", sharedHost([]string{y}), newcomer(x, 4), mayGo},
		{"shared, last slot", sharedHost(full[:3]), newcomer(x, 4), mayGo},
		{"shared, full", sharedHost(full), newcomer(x, 4), WaitFull},
		{"shared, full with two slots per run", twoSlotsEach, newcomer(x, 4), WaitFull},
		{"shared, needs it whole", sharedHost([]string{y}), newcomer(x, 0), WaitExclusive},
		{"shared at another value", sharedHost([]string{y}), newcomer(x, 3), WaitSlotsValue},

		{"directory in use", sharedHost([]string{x}), newcomer(x, 4), WaitSameDir},
		{"directory inside one in use", sharedHost([]string{x}), newcomer(x+"/sub", 4), WaitSameDir},
		{"directory of a run that's being taken over", retired, newcomer(x, 4), WaitSameDir},
		{"directory in use, needs it whole", sharedHost([]string{x}), newcomer(x, 0), WaitSameDir},
		{"directory in use, host full", sharedHost([]string{x, "/2", "/3", "/4"}), newcomer(x, 4), WaitSameDir},
		{"directory in use, and it comes back", sharedHost([]string{x}), with(newcomer(x, 4), resuming), WaitSameDir},
		{"another run comes back to the directory", freeHost(comingBack(sharer(1, x, 4))), newcomer(x, 4), WaitSameDir},
		{"another run comes back to a directory around it", freeHost(comingBack(sharer(1, "/rr", 4))), newcomer(x, 4), WaitSameDir},
		{"an older rr comes back to the directory", freeHost(comingBack(olderRR(1, x))), newcomer(x, 4), WaitSameDir},
		{"both come back, this one is later", freeHost(comingBack(sharer(1, x, 4))), with(newcomer(x, 4), resuming), WaitInLine},
		{"another run comes back to another directory", freeHost(comingBack(sharer(1, y, 4))), newcomer(x, 4), mayGo},
		{"directory unknown, same hash comes back", freeHost(comingBack(olderRR(1, x))), request{slots: 1, dirHash: dirHash(x)}, WaitSameDir},

		{"free, one ahead shares too", freeHost(sharer(1, y, 4)), newcomer(x, 4), mayGo},
		{"free, one ahead shares at another value", freeHost(sharer(1, y, 3)), newcomer(x, 4), WaitInLine},
		{"free, one ahead needs it whole", freeHost(exclusive(1, y)), newcomer(x, 4), WaitInLine},
		{"free, an older rr is ahead", freeHost(olderRR(1, y)), newcomer(x, 4), WaitInLine},
		{"free, as many ahead as there are slots", freeHost(sharer(1, "/1", 2), sharer(2, "/2", 2)), newcomer(x, 2), WaitInLine},
		{"free, needs it whole, someone is ahead", freeHost(sharer(1, y, 4)), newcomer(x, 0), WaitInLine},
		{"free, one ahead waits for the same directory", freeHost(sharer(1, x, 4)), newcomer(x, 4), WaitInLine},
		{"free, only later ones wait", freeHost(exclusive(6, y)), requestOf(sharer(5, x, 4)), mayGo},
		{"free, needs it whole, only later ones wait", freeHost(sharer(6, y, 4)), requestOf(exclusive(5, x)), mayGo},
		{"free, one ahead counts on another host", freeHost(elsewhere(exclusive(1, y))), newcomer(x, 4), WaitInLine},

		{"shared, one ahead and two slots", sharedHost(full[:2], sharer(1, y, 4)), newcomer(x, 4), mayGo},
		{"shared, one ahead and one slot", sharedHost(full[:3], sharer(1, y, 4)), newcomer(x, 4), WaitInLine},
		{"shared, one ahead and no slot", sharedHost(full, sharer(1, y, 4)), newcomer(x, 4), WaitFull},
		{"shared, one ahead needs it whole", sharedHost(full[:1], exclusive(1, y)), newcomer(x, 4), WaitInLine},
		{"shared, an older rr is ahead", sharedHost(full[:1], olderRR(1, y)), newcomer(x, 4), WaitInLine},
		{"shared, one ahead shares at another value", sharedHost(full[:1], sharer(1, y, 3)), newcomer(x, 4), WaitInLine},
		{"shared, one ahead counts on another host", sharedHost(full[:1], elsewhere(exclusive(1, y))), newcomer(x, 4), mayGo},
		{"shared, one ahead in the same directory counts on another host", sharedHost(full[:1], elsewhere(exclusive(1, x))), newcomer(x, 4), mayGo},

		{"no place, skips the line", freeHost(exclusive(1, y), sharer(2, x, 4)), with(newcomer(x, 4), noPlace), mayGo},
		{"no place, needs it whole, skips the line", freeHost(sharer(1, y, 4)), with(newcomer(x, 0), noPlace), mayGo},
		{"no place, host full", sharedHost(full), with(newcomer(x, 4), noPlace), WaitFull},
		{"no place, another run comes back to the directory", freeHost(comingBack(sharer(1, x, 4))), with(newcomer(x, 4), noPlace), WaitSameDir},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, why := tt.state.admit(tt.r)
			assert.Equal(t, tt.want, why)
			assert.Equal(t, tt.want == mayGo, ok)
		})
	}
}

// mayGo reports whether a waiting run takes the host at its next look. A run of
// an older rr goes by that version's rules.
func mayGo(s *hostState, t ticketState) bool {
	if t.run.RealDir != "" {
		ok, _ := s.admit(requestOf(t))
		return ok
	}
	if s.kind != lockFree {
		return false
	}
	if t.dirHash == "" {
		return s.tickets[0].name == t.name
	}
	places := placesOf(s.tickets)
	if !t.resuming && resumingDirs(places)[t.dirHash] {
		return false
	}
	first := contenders(places)
	return len(first) == 0 || first[0].name >= t.name
}

// contenders returns the tickets, in line order, whose runs would take the lock
// if it were free and nobody was ahead of them, by the rules of rr 0.32. The
// first one is next.
//
// A run waiting for its first turn is held back while another run of its exact
// directory is resuming. Nobody waits for a held-back run, or the queue would
// stop. The exception is a ticket without a directory, from an even older rr
// that waits for every ticket ahead of it: behind a held-back one it can't move,
// so it isn't waited for either.
func contenders(live []ticketPlace) []ticketPlace {
	resuming := resumingDirs(live)
	ready := make([]ticketPlace, 0, len(live))
	heldBackAhead := false
	for _, place := range live {
		switch {
		case !place.resuming && resuming[place.dirHash]:
			heldBackAhead = true
		case place.dirHash == "" && heldBackAhead:
		default:
			ready = append(ready, place)
		}
	}
	return ready
}

// resumingDirs returns the hashes of the directories that have a run waiting to
// take the host back.
func resumingDirs(live []ticketPlace) map[string]bool {
	dirs := make(map[string]bool)
	for _, place := range live {
		if place.resuming {
			dirs[place.dirHash] = true
		}
	}
	return dirs
}

func placesOf(tickets []ticketState) []ticketPlace {
	var places []ticketPlace
	for i := range tickets {
		places = append(places, tickets[i].ticketPlace)
	}
	return places
}

// Which runs of a whole queue may go, each asking for itself. Runs are named by
// their place in line, from 1.
func TestAdmit_WholeQueues(t *testing.T) {
	x, y, z := "/rr/x", "/rr/y", "/rr/z"
	tests := []struct {
		name  string
		state hostState
		want  []int
	}{
		{
			"an exclusive run behind three sharing ones isn't passed",
			freeHost(sharer(1, "/1", 4), sharer(2, "/2", 4), sharer(3, "/3", 4), exclusive(4, x), sharer(5, y, 4)),
			[]int{1, 2, 3},
		},
		{
			"a run whose directory is in use is passed",
			sharedHost([]string{x}, exclusive(1, x), sharer(2, y, 4), sharer(3, z, 4)),
			[]int{2, 3},
		},
		{
			"a run whose directory is coming back is passed",
			freeHost(exclusive(1, x), sharer(2, y, 4), comingBack(sharer(3, x, 4))),
			[]int{2, 3},
		},
		{
			// The older rr waits for 1, which waits for the run in x.
			"an older rr that's stuck is passed",
			sharedHost([]string{x}, sharer(1, x, 4), olderRR(2, y), sharer(3, z, 4)),
			[]int{3},
		},
		{
			"an older rr isn't passed once the run ahead of it can go",
			sharedHost([]string{z}, sharer(1, x, 4), olderRR(2, y), sharer(3, "/3", 4)),
			[]int{1},
		},
		{
			// The older rr sees that 1 is held back, and passes it.
			"an older rr that can tell isn't stuck",
			freeHost(sharer(1, x, 4), olderRR(2, y), comingBack(sharer(3, x, 4))),
			[]int{2},
		},
		{
			"one from before tickets had a directory can't tell",
			freeHost(sharer(1, x, 4), oldestRR(2), comingBack(sharer(3, x, 4))),
			[]int{3},
		},
		{
			// 2 can't tell that 1 is held back, because its directory isn't the
			// same but around the one that's coming back.
			"old, exclusive and resuming runs of overlapping directories",
			freeHost(exclusive(1, "/rr"), olderRR(2, "/rr"), comingBack(sharer(3, x, 4)), sharer(4, x+"/sub", 4)),
			[]int{3},
		},
		{
			// 3 waits for 2, and can't tell that 2 waits for 1.
			"an older rr comes back behind runs that wait for each other",
			freeHost(exclusive(1, "/rr"), sharer(2, x, 4), comingBack(olderRR(3, "/rr"))),
			[]int{2},
		},
		{
			// 1 is held back by 3, and it counts on another host anyway.
			"a run inside the directory of one that counts on another host passes it",
			freeHost(elsewhere(exclusive(1, "/rr")), exclusive(2, y), comingBack(sharer(3, x, 4))),
			[]int{2},
		},
		{
			"later runs inside a directory don't pass the one that waits for it",
			sharedHost([]string{x}, sharer(1, "/rr", 4), sharer(2, y, 4), sharer(3, "/3", 4)),
			[]int{3},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var going []int
			for i := range tt.state.tickets {
				if mayGo(&tt.state, tt.state.tickets[i]) {
					going = append(going, i+1)
				}
			}
			assert.Equal(t, tt.want, going)
		})
	}
}

func TestWaitFor(t *testing.T) {
	started := func(minute int) *LockInfo {
		return &LockInfo{Command: fmt.Sprintf("run %d", minute), Started: time.Date(2026, 1, 2, 3, minute, 0, 0, time.UTC)}
	}
	first, second := started(1), started(2)
	shared := hostState{kind: lockShared, capacity: 4, runs: []sharedRun{
		{key: "a", dir: "/rr/a", slots: []int{3}},
		{key: "b", dir: "/rr/b", info: second, slots: []int{0}},
		{key: "c", dir: "/rr/c", info: first, slots: []int{1, 2}},
	}}
	everyone := []Holding{{Info: first, Slots: []int{1, 2}}, {Info: second, Slots: []int{0}}, {Slots: []int{3}}}
	held := wholeHost()
	unreadable := hostState{kind: lockWhole}
	free := freeHost(exclusive(1, "/rr/x"))
	line := freeHost(sharer(1, "/rr/y", 4), exclusive(2, "/rr/x"))
	sameDir := shared
	sameDir.tickets = []ticketState{sharer(1, "/rr/b", 4)}

	tests := []struct {
		name  string
		state hostState
		r     request
		why   WaitReason
		want  Wait
	}{
		{"one run has it", held, newcomer("/x", 4), WaitHeld,
			Wait{Reason: WaitHeld, Holders: []Holding{{Info: &LockInfo{User: "sam", Command: "make"}}}, Slots: 1, Wants: 4}},
		{"holder can't be read", unreadable, newcomer("/x", 0), WaitHeld, Wait{Reason: WaitHeld, Slots: 1, Wants: 1}},
		{"nobody has it", free, newcomer("/x", 4), WaitInLine,
			Wait{Reason: WaitInLine, Wants: 4, Ahead: []QueuedRun{free.tickets[0].run}}},
		{"everyone ahead, next first", line, newcomer("/x", 4), WaitInLine,
			Wait{Reason: WaitInLine, Wants: 4, Ahead: []QueuedRun{line.tickets[0].run, line.tickets[1].run}}},
		{"only a run of its directory is ahead, and that one waits for it too", sameDir, newcomer("/rr/b/sub", 4), WaitInLine,
			Wait{Reason: WaitInLine, Holders: everyone, Slots: 4, Wants: 4, Ahead: []QueuedRun{sameDir.tickets[0].run}}},
		{"longest-running first, unreadable last", shared, newcomer("/x", 4), WaitFull,
			Wait{Reason: WaitFull, Holders: everyone, Slots: 4, Wants: 4}},
		{"the run in its directory", shared, newcomer("/rr/b/sub", 4), WaitSameDir,
			Wait{Reason: WaitSameDir, Holders: everyone, Slots: 4, Wants: 4, Conflict: second}},
		{"several runs inside its directory, the longest-running", shared, newcomer("/rr", 4), WaitSameDir,
			Wait{Reason: WaitSameDir, Holders: everyone, Slots: 4, Wants: 4, Conflict: first}},
		{"the run in its directory can't be read", shared, newcomer("/rr/a", 4), WaitSameDir,
			Wait{Reason: WaitSameDir, Holders: everyone, Slots: 4, Wants: 4}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.state.waitFor(tt.r, tt.why))
		})
	}
}

func TestUsage_FreeSlots(t *testing.T) {
	x, y := "/rr/x", "/rr/y"
	tests := []struct {
		name  string
		state hostState
		slots int
		want  int
	}{
		{"free", freeHost(), 4, 4},
		{"free, one slot", freeHost(), 1, 1},
		{"free, one slot, someone waits", freeHost(exclusive(1, y)), 1, 0},
		{"free, two wait for a slot", freeHost(sharer(1, "/1", 4), sharer(2, "/2", 4)), 4, 2},
		{"free, an exclusive run waits", freeHost(exclusive(1, y)), 4, 0},
		{"one run has it", wholeHost(), 4, 0},
		{"shared", sharedHost([]string{"/1"}), 4, 3},
		{"shared, one waits for a slot", sharedHost([]string{"/1"}, sharer(1, y, 4)), 4, 2},
		{"shared, one waits for a directory in use", sharedHost([]string{"/1"}, sharer(1, "/1", 4)), 4, 3},
		{"shared, every slot is promised", sharedHost([]string{"/1", "/2", "/3"}, sharer(1, y, 4)), 4, 0},
		{"shared at another value", sharedHost([]string{"/1"}), 3, 0},
		{"shared, its directory is in use", sharedHost([]string{x}), 4, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.state.dir = x
			usage := Usage{state: tt.state}
			conn := &host.Connection{Name: "box", Host: config.Host{Dir: x, Slots: &tt.slots}}
			assert.Equal(t, tt.want, usage.FreeSlots(conn))
		})
	}
}

// Random queues of every kind of run, old and new, on a host with up to 4 slots.
// New runs keep arriving until all the first ones had their turn, so a run that
// others could pass forever fails here as well as one that's stuck.
func TestLine_EverybodyGetsIn(t *testing.T) {
	const queues = 4000
	for seed := int64(1); seed <= queues; seed++ {
		sim := newLineSim(seed)
		if problem := sim.run(); problem != "" {
			require.Fail(t, problem, "seed %d\n%s", seed, strings.Join(sim.history, "\n"))
		}
	}
}

// firstRuns is how many runs wait when a simulation starts, and maxWaiting how
// long later arrivals can make the line.
const (
	firstRuns  = 5
	maxWaiting = 8
)

// maxSimSteps is several times what the longest simulation takes.
const maxSimSteps = 2000

// simRun is a run in the simulation. It's a parallel one while it has yields
// left: between two subtasks it makes way for others if they need it to.
type simRun struct {
	ticket ticketState
	yields int
	first  bool // it was there from the start, and counts on this host
}

// lineSim plays the runs of one random queue against the rules.
type lineSim struct {
	rng      *rand.Rand
	host     hostState
	waiting  map[string]*simRun // by ticket name
	running  []*simRun          // in the order they started
	arrivals int
	unlucky  bool // the latest arrival always goes first, and runs end only when nobody can go
	history  []string
}

func newLineSim(seed int64) *lineSim {
	sim := &lineSim{rng: rand.New(rand.NewSource(seed)), waiting: map[string]*simRun{}, unlucky: seed%2 == 0}
	for range firstRuns {
		sim.arrive().first = true
	}
	return sim
}

// run plays until everyone who waits had a turn, and returns what went wrong.
func (sim *lineSim) run() string {
	for range maxSimSteps {
		if sim.firstOnesWait() {
			for len(sim.waiting) < maxWaiting {
				sim.arrive()
			}
		}
		if len(sim.waiting) == 0 {
			return ""
		}
		var problem string
		next := sim.nextToGo()
		switch {
		case next != nil && (sim.unlucky || len(sim.running) == 0 || sim.rng.Intn(2) == 0):
			problem = sim.start(next)
		case len(sim.running) > 0:
			problem = sim.advance(sim.rng.Intn(len(sim.running)))
		default:
			return "nobody runs and nobody can go"
		}
		if problem != "" {
			return problem
		}
	}
	return "a run was passed over and over"
}

func (sim *lineSim) firstOnesWait() bool {
	for _, r := range sim.waiting {
		if r.first && !r.ticket.run.Elsewhere {
			return true
		}
	}
	return false
}

func (sim *lineSim) arrive() *simRun {
	sim.arrivals++
	dirs := []string{"/a", "/a/b", "/a/c", "/a/b/c", "/ab", "/d", "/e", "/f"}
	dir := dirs[sim.rng.Intn(len(dirs))]
	var ticket ticketState
	switch kind := sim.rng.Intn(10); {
	case kind < 5:
		ticket = sharer(sim.arrivals, dir, 4)
	case kind < 6:
		ticket = sharer(sim.arrivals, dir, 2)
	case kind < 7:
		ticket = exclusive(sim.arrivals, dir)
	case kind < 8:
		ticket = elsewhere(exclusive(sim.arrivals, dir))
	case kind < 9:
		ticket = olderRR(sim.arrivals, dir)
	default:
		ticket = oldestRR(sim.arrivals)
	}
	r := &simRun{ticket: ticket}
	if ticket.dirHash != "" {
		r.yields = sim.rng.Intn(3)
	}
	if r.yields > 0 && sim.rng.Intn(6) == 0 {
		r.ticket = comingBack(ticket) // it yielded before the simulation began
	}
	sim.enqueue(r)
	return r
}

func (sim *lineSim) enqueue(r *simRun) {
	sim.log("waits", r)
	sim.waiting[r.ticket.name] = r
	sim.host.tickets = append(sim.host.tickets, r.ticket)
}

// nextToGo picks one of the runs that can take the host, nil when none can.
func (sim *lineSim) nextToGo() *simRun {
	var ready []*simRun
	for i := range sim.host.tickets {
		ticket := sim.host.tickets[i]
		if mayGo(&sim.host, ticket) {
			ready = append(ready, sim.waiting[ticket.name])
		}
	}
	switch {
	case len(ready) == 0:
		return nil
	case sim.unlucky:
		return ready[len(ready)-1]
	}
	return ready[sim.rng.Intn(len(ready))]
}

// start gives r the host or a slot of it, and returns what's wrong with that.
func (sim *lineSim) start(r *simRun) string {
	sim.log("starts", r)
	if r.ticket.run.Slots > 1 {
		if passed := sim.passedExclusive(r); passed != "" {
			return "a sharing run passed the exclusive " + passed
		}
	}
	for _, other := range sim.running {
		switch {
		case r.ticket.run.Slots < 2 || other.ticket.run.Slots != r.ticket.run.Slots:
			return "two runs that can't share have the host"
		case strings.HasPrefix(other.ticket.run.RealDir+"/", r.ticket.run.RealDir+"/"),
			strings.HasPrefix(r.ticket.run.RealDir+"/", other.ticket.run.RealDir+"/"):
			return "two runs are in one directory"
		}
	}
	sim.running = append(sim.running, r)
	if slots := r.ticket.run.Slots; slots > 1 && len(sim.running) > slots {
		return "more runs than slots"
	}
	delete(sim.waiting, r.ticket.name)
	sim.host.tickets = slices.DeleteFunc(sim.host.tickets, func(t ticketState) bool { return t.name == r.ticket.name })
	sim.updateLock()
	return ""
}

// passedExclusive names an exclusive run ahead of r that nothing but its turn
// holds up: it counts on this host, and nobody else is in a directory near its
// own. It's "" when there's none.
func (sim *lineSim) passedExclusive(r *simRun) string {
	others := slices.Clone(sim.host.tickets)
	for _, running := range sim.running {
		others = append(others, running.ticket)
	}
	for i := range sim.host.tickets {
		t := sim.host.tickets[i]
		if t.name >= r.ticket.name || t.run.RealDir == "" || t.run.Slots != 0 || t.run.Elsewhere {
			continue
		}
		near := func(o ticketState) bool {
			return o.name != t.name && (o.dirHash == t.dirHash || dirsOverlap(o.run.RealDir, t.run.RealDir))
		}
		if !slices.ContainsFunc(others, near) {
			return t.name
		}
	}
	return ""
}

// advance brings the i-th running run to its end, or to the point between two
// subtasks where it makes way, and returns what's wrong with that.
func (sim *lineSim) advance(i int) string {
	r := sim.running[i]
	yields := r.yields > 0 && sim.othersNeed(r)
	sim.running = slices.Delete(sim.running, i, i+1)
	sim.updateLock()
	if !yields {
		sim.log("ends", r)
		return ""
	}

	r.yields--
	sim.arrivals++
	again := queuedAt(sim.arrivals, "r", "", r.ticket.run)
	again.name = strings.TrimSuffix(again.name, dirHash("")) + r.ticket.dirHash
	again.dirHash = r.ticket.dirHash
	r.ticket = again
	sim.enqueue(r)
	if mayGo(&sim.host, r.ticket) {
		return "a run made way for nobody: it can take the host right back"
	}
	return ""
}

// othersNeed reports whether r has to let go of the host for a run in line.
func (sim *lineSim) othersNeed(r *simRun) bool {
	if r.ticket.run.RealDir != "" {
		return sim.host.demand(requestOf(r.ticket)) == DemandHost
	}
	// What rr 0.32 does when it yields.
	places := append(placesOf(sim.host.tickets), ticketPlace{resuming: true, dirHash: r.ticket.dirHash})
	return slices.ContainsFunc(contenders(places), func(p ticketPlace) bool { return p.dirHash != r.ticket.dirHash })
}

// updateLock makes the host say what's running on it.
func (sim *lineSim) updateLock() {
	s := hostState{kind: lockFree, tickets: sim.host.tickets}
	for i, r := range sim.running {
		if r.ticket.run.Slots < 2 {
			s.kind = lockWhole
			continue
		}
		s.kind, s.capacity = lockShared, r.ticket.run.Slots
		s.runs = append(s.runs, sharedRun{key: r.ticket.name, dir: r.ticket.run.RealDir, slots: []int{i}})
	}
	sim.host = s
}

func (sim *lineSim) log(event string, r *simRun) {
	content, _ := json.Marshal(r.ticket.run)
	sim.history = append(sim.history, fmt.Sprintf("%-6s %s %s", event, r.ticket.name, content))
}

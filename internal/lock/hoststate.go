package lock

// What a host says about its lock and its queue, read in one round trip.

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/lock/script"
)

// lockKind is how a host is held.
type lockKind int

const (
	lockFree   lockKind = iota // there's no lock
	lockWhole                  // one run has the whole host, the only way an older rr takes it
	lockShared                 // runs share it (see sharedRun)
)

// hostState is a host's lock and queue at one moment.
type hostState struct {
	kind lockKind

	// For lockWhole.
	holder    []byte        // its info.json as it is; nil when unreadable
	heartbeat time.Duration // how long ago the holder was last alive; negative when unknown

	// For lockShared.
	capacity int         // how many slots there are
	runs     []sharedRun // in no particular order

	tickets []ticketState // the live ones, in line order
	dir     string        // what the asking run claims of its directory (see claimedDir)
}

// sharedRun is a run that has slots on a shared host: a directory in
// rr.lock/runs/ with the files an exclusive rr.lock has, and the run's own.
type sharedRun struct {
	key       string        // its directory's name (see dirKey)
	raw       []byte        // its info.json as it is; nil when unreadable
	info      *LockInfo     // nil when unreadable
	heartbeat time.Duration // how long ago it was last alive; negative when unknown
	dir       string        // what it claims of its directory
	slots     []int         // lowest first
	retired   bool          // another run is taking it over, so it has lost the host for good
}

// ticketState is a waiting run: what its ticket's name says, and its content.
// The content of an older rr's ticket can be empty.
type ticketState struct {
	ticketPlace
	run QueuedRun
}

// readHostState reads conn's lock and queue, and resolves dir on the host. With
// own set it refreshes that ticket first, and writes its content if that's
// missing or not what own says now. Expired tickets and those of killed runs on
// this machine are left out, and removed unless readOnly is set.
//
// A shared lock can come back without runs, after a removal that was cut short
// (see closeEmptyShared).
//
// It returns an ErrSSH error when the command can't run, and an ErrLockFailed
// error when dir can't be resolved or the lock can't be read.
func (a *asker) readHostState(cfg config.LockConfig, dir string, own *Ticket, readOnly bool) (*hostState, error) {
	answer, err := a.ask(on(cfg).ReadState(dir, own.file(), readOnly))
	if err != nil {
		return nil, lockCommandError(err)
	}
	switch answer.ExitCode {
	case 0:
	case script.ExitUnknownDir:
		return nil, errors.New(errors.ErrLockFailed,
			fmt.Sprintf("Couldn't tell which directory %s is on %s: %s", strconv.Quote(dir), a.conn.Name, strings.TrimSpace(string(answer.Stderr))),
			"rr needs to know, so that two runs don't share a directory. Check the host's dir, and that your login directory on it exists.")
	default:
		return nil, sharedError(a.conn.Name, "read the lock in "+LockDir(cfg), answer)
	}

	state := parseHostState(answer.Stdout)
	state.dir = claimedDir(a.conn, state.dir)
	ended := state.dropEndedTickets()
	if len(ended) > 0 && !readOnly {
		a.removeTickets(cfg, ended)
		if a.noAnswer != nil {
			return nil, a.noAnswer
		}
	}
	return state, nil
}

// parseHostState reads what script.Host.ReadState and ReleaseLock print.
func parseHostState(stdout []byte) *hostState {
	said := script.ParseState(stdout, func(line string) { debugf("skipping what the host printed: %q", line) })
	state := &hostState{dir: said.Dir}
	switch {
	case said.Whole != nil:
		state.kind, state.holder, state.heartbeat = lockWhole, said.Whole.Info, said.Whole.Age
	case said.Shared:
		state.kind, state.capacity = lockShared, said.Capacity
	}
	for _, run := range said.Runs {
		info, err := ParseLockInfo(run.Info)
		if err != nil {
			info = nil
		}
		state.runs = append(state.runs, sharedRun{
			key: run.Key, raw: run.Info, info: info, heartbeat: run.Age, dir: run.Dir, slots: run.Slots, retired: run.Retired,
		})
	}
	for _, ticket := range said.Tickets {
		if place, ok := parseTicketName(ticket.Name); ok {
			state.tickets = append(state.tickets, ticketState{ticketPlace: place, run: describeTicket(place, ticket.Content)})
		}
	}
	return state
}

// dropEndedTickets takes out the tickets of runs on this machine that were
// killed, and returns their names.
func (s *hostState) dropEndedTickets() (ended []string) {
	s.tickets = slices.DeleteFunc(s.tickets, func(t ticketState) bool {
		if t.ended {
			ended = append(ended, t.name)
		}
		return t.ended
	})
	return ended
}

// removeTickets removes tickets from the queue. One that stays is only looked at
// again the next time, until it expires.
func (a *asker) removeTickets(cfg config.LockConfig, names []string) {
	answer, err := a.ask(on(cfg).DeleteTickets(names...))
	if err != nil || answer.ExitCode != 0 {
		debugf("couldn't remove the tickets of dead runs on %s: exitCode=%d, stderr=%q, err=%v",
			a.conn.Name, answer.ExitCode, string(answer.Stderr), err)
	}
}
